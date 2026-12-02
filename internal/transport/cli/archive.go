package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"golang.org/x/sys/unix"
)

func runWorktreeArchive(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("archive", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	fs.Usage = func() {
		_, _ = io.WriteString(opts.Err, "Usage: ato project archive TASK_ID [--child LOGICAL_TASK_ID] --confirm [--restore | --execution-ended FILE]\n")
		fs.PrintDefaults()
	}
	var req ports.WorktreeArchiveRequest
	child := fs.String("child", "", "Logical task ID of a completed local parent member")
	proof := fs.String("execution-ended", "", "JSON evidence of a terminal external execution")
	fs.BoolVar(&req.Confirm, "confirm", false, "Confirm the local worktree move")
	fs.BoolVar(&req.Restore, "restore", false, "Restore an archived checkout to its original path")
	if len(argv) == 1 && (argv[0] == "--help" || argv[0] == "-h") {
		fs.Usage()
		return 0
	}
	if len(argv) == 0 || !contract.ValidID(argv[0], "task") {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if err := fs.Parse(argv[1:]); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 || !req.Confirm || req.Restore && *proof != "" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	req.TaskID = ports.TaskID(argv[0])
	if *child != "" {
		if !contract.ValidID(*child, "task") {
			return emit(opts, envelope.Fail(ports.ErrInvalidID, "", nil))
		}
		id := ports.TaskID(*child)
		req.Child = &id
	}
	if *proof != "" {
		var err error
		req.ExecutionEnded, err = readArchiveEvidence(*proof)
		if err != nil {
			return emitValue(opts, nil, err)
		}
	}
	receipt, err := host.ArchiveWorktree(ctx, host.LayoutFromEnv(), auth.LocalCaller(), req)
	return emitValue(opts, receipt, err)
}

func readArchiveEvidence(path string) (*ports.ArchiveExecutionEnd, error) {
	bad := contract.Error(ports.ErrInvalidEvidence, nil)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, bad
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	if st, err := file.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, bad
	}
	const max = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil || len(raw) > max {
		return nil, bad
	}
	canonical, err := contract.CanonicalJSON(raw)
	if err != nil {
		return nil, bad
	}
	var proof ports.ArchiveExecutionEnd
	dec := json.NewDecoder(bytes.NewReader(canonical))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&proof); err != nil {
		return nil, bad
	}
	proof.Digest = contract.SHA256(raw)
	return &proof, nil
}
