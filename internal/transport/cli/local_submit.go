package cli

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

type localSpecFlags struct {
	repo, spec, request, after, node, source string
	retryTask, retryRun, retryCommit         string
	foreground                               bool
}

func (f *localSpecFlags) flagSet(out io.Writer, submit bool) *flag.FlagSet {
	fs := flag.NewFlagSet("spec", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&f.repo, "repo", "", "repository path or @alias")
	fs.StringVar(&f.spec, "spec", "", "task specification file")
	fs.StringVar(&f.request, "request-id", "", "idempotency key for this submission")
	fs.BoolVar(&f.foreground, "foreground", false, "run a standalone task in the foreground")
	fs.StringVar(&f.retryTask, "retry-from-task", "", "predecessor standalone task ID")
	fs.StringVar(&f.retryRun, "retry-from-run", "", "settled predecessor run ID")
	fs.StringVar(&f.retryCommit, "retry-from-commit", "", "optional run-witnessed handoff commit")
	controlSelector(fs, "source", "configured controller for a placed workflow", &f.source)
	controlSelector(fs, "node", "execution node or source:node", &f.node)
	if submit {
		fs.Usage = func() {
			_, _ = fmt.Fprintln(out, "Usage: ato run --repo PATH --spec FILE [options]")
			fs.PrintDefaults()
		}
		fs.Func("after", "queue after an existing standalone task in this repository", func(value string) error {
			if f.after != "" || !contract.ValidID(value, "task") {
				return fmt.Errorf("expected one predecessor task ID")
			}
			f.after = value
			return nil
		})
	}
	return fs
}

// Only the parser can distinguish help from a value such as --spec --help.
// Leave diagnostics for real submissions to the normal, journaled path.
func runHelp(out io.Writer, argv []string) bool {
	if !slices.ContainsFunc(argv, func(arg string) bool {
		return strings.HasPrefix(arg, "-h") || strings.HasPrefix(arg, "--h")
	}) {
		return false
	}
	var flags localSpecFlags
	var buf bytes.Buffer
	if flags.flagSet(&buf, true).Parse(argv) != flag.ErrHelp {
		return false
	}
	_, _ = buf.WriteTo(out)
	return true
}

func localSpec(ctx context.Context, opts Options, argv []string, submit bool) int {
	caller := auth.LocalCaller()
	var attempt *ports.IngressAttempt
	var store ports.IngressStore
	if submit && !selectsRemoteSpec(argv, true) {
		store = opts.Gateway.Backend.Ingress
		ctx, attempt = ingress.Start(ctx, store, caller, ingress.CLI, ports.OpSubmit)
	}
	finish := func(res envelope.Result) int {
		return emit(opts, ingress.Finish(ctx, store, attempt, res))
	}
	var flags localSpecFlags
	fs := flags.flagSet(opts.Err, submit)
	if fs.Parse(argv) != nil || fs.NArg() != 0 || flags.repo == "@" || flags.spec == "" || !submit && (flags.foreground || flags.request != "") {
		return finish(envelope.Fail(ports.ErrUsage, "", nil))
	}
	remote := visitedFlag(fs, "node") || visitedFlag(fs, "source")
	if remote && (visitedFlag(fs, "node") && flags.node == "" || visitedFlag(fs, "source") && flags.source == "" || flags.repo == "" || flags.foreground || flags.after != "" ||
		flags.retryTask != "" || flags.retryRun != "" || flags.retryCommit != "") {
		return finish(envelope.Fail(ports.ErrUsage, "", nil))
	}
	if !remote && (opts.Host == nil || opts.Host.App == nil) {
		return finish(envelope.Fail(ports.ErrLocalSchemaMismatch, "", nil))
	}
	var src ports.SpecSource
	if strings.HasPrefix(flags.repo, "@") {
		src.RepoAlias = ports.RepoAlias(strings.TrimPrefix(flags.repo, "@"))
	} else {
		src.LocalRepoPath = flags.repo
	}
	// Read a bounded document and preserve the spec's source directory for
	// canonical resolution of repository-relative references.
	path, err := filepath.Abs(flags.spec)
	if err != nil {
		return finish(envelope.Fail(ports.ErrInvalidSpec, "", nil))
	}
	// A user-supplied spec may be a symlink to a regular file.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return finish(envelope.Fail(ports.ErrInvalidSpec, "", nil))
	}
	defer f.Close()
	const maxSpec = contract.MaxSpecBytes
	raw, err := platform.ReadRegular(f, maxSpec)
	if err != nil || len(raw) > maxSpec {
		return finish(envelope.Fail(ports.ErrInvalidSpec, "", nil))
	}
	spec, err := validate.StrictObject(raw)
	if err != nil {
		return finish(envelope.FromError(err))
	}
	if remote {
		args := map[string]any{"repo": strings.TrimPrefix(flags.repo, "@"), "spec": spec}
		if flags.node != "" {
			args["node"] = flags.node
		}
		if flags.source != "" {
			args["source"] = flags.source
		}
		op := ports.OpValidate
		if submit {
			op = ports.OpSubmit
			key := flags.request
			if key == "" && !visitedFlag(fs, "request-id") {
				key, err = contract.NewID("request")
				if err != nil {
					return finish(envelope.FromError(err))
				}
			}
			args["request_id"] = key
		}
		origin, _ := host.SubmissionOrigin(ctx, caller)
		return callSourceControl(gateway.WithSubmissionWarning(ctx, origin), opts, op, args)
	}
	src.SpecDirectory, src.RawSpec = filepath.Dir(path), raw
	if flags.retryTask != "" || flags.retryRun != "" || flags.retryCommit != "" {
		src.RetryFrom = &ports.RetrySource{Task: ports.TaskID(flags.retryTask), Run: ports.RunID(flags.retryRun), Commit: ports.GitOID(flags.retryCommit)}
	}
	if !submit {
		result, err := opts.Host.Queries.Validate(ctx, caller, src)
		if err == nil && len(result.Preview) > 0 {
			return finish(envelope.OKBytes(opts.Gateway.PresentValidation(ctx, caller, result)))
		}
		return emitValue(opts, result, err)
	}
	req := ports.SubmitRequest{SpecSource: src, Foreground: flags.foreground, After: ports.TaskID(flags.after)}
	if flags.request != "" {
		key := ports.RequestKey(flags.request)
		req.Key = &key
	}
	if ingress.Unavailable(ctx) {
		return finish(envelope.Fail(ports.ErrBusy, "", nil))
	}
	result, err := opts.Host.App.Submit(ctx, caller, req)
	ports.BindIngress(ctx, result.Task, result.RunID, result.Command)
	if err != nil {
		return finish(envelope.FromError(err))
	}
	return finish(envelope.OK(opts.Gateway.PresentSubmission(ctx, result)))
}
