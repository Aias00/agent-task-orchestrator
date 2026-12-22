package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func localSpec(ctx context.Context, opts Options, argv []string, submit bool) int {
	caller := auth.LocalCaller()
	var attempt *ports.IngressAttempt
	var store ports.IngressStore
	if submit {
		store = opts.Gateway.Backend.Ingress
		ctx, attempt = ingress.Start(ctx, store, caller, ingress.CLI, ports.OpSubmit)
	}
	finish := func(res envelope.Result) int {
		return emit(opts, ingress.Finish(ctx, store, attempt, res))
	}
	fs := flag.NewFlagSet("spec", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	repo := fs.String("repo", "", "")
	spec := fs.String("spec", "", "")
	request := fs.String("request-id", "", "")
	foreground := fs.Bool("foreground", false, "")
	retryTask := fs.String("retry-from-task", "", "predecessor standalone task ID")
	retryRun := fs.String("retry-from-run", "", "settled predecessor run ID")
	retryCommit := fs.String("retry-from-commit", "", "optional run-witnessed handoff commit")
	var after string
	if submit {
		fs.Func("after", "queue after an existing standalone task in this repository", func(value string) error {
			if after != "" || !contract.ValidID(value, "task") {
				return fmt.Errorf("expected one predecessor task ID")
			}
			after = value
			return nil
		})
	}
	if fs.Parse(argv) != nil || fs.NArg() != 0 || *repo == "@" || *spec == "" || !submit && (*foreground || *request != "") {
		return finish(envelope.Fail(ports.ErrUsage, "", nil))
	}
	if opts.Host == nil || opts.Host.App == nil {
		return finish(envelope.Fail(ports.ErrLocalSchemaMismatch, "", nil))
	}
	var src ports.SpecSource
	if strings.HasPrefix(*repo, "@") {
		src.RepoAlias = ports.RepoAlias(strings.TrimPrefix(*repo, "@"))
	} else {
		src.LocalRepoPath = *repo
	}
	// Read a bounded document and preserve the spec's source directory for
	// canonical resolution of repository-relative references.
	path, err := filepath.Abs(*spec)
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
	if _, err = validate.StrictObject(raw); err != nil {
		return finish(envelope.FromError(err))
	}
	src.SpecDirectory, src.RawSpec = filepath.Dir(path), raw
	if *retryTask != "" || *retryRun != "" || *retryCommit != "" {
		src.RetryFrom = &ports.RetrySource{Task: ports.TaskID(*retryTask), Run: ports.RunID(*retryRun), Commit: ports.GitOID(*retryCommit)}
	}
	if !submit {
		result, err := opts.Host.Queries.Validate(ctx, caller, src)
		if err == nil && len(result.Preview) > 0 {
			return finish(envelope.OKBytes(result.Preview))
		}
		return emitValue(opts, result, err)
	}
	req := ports.SubmitRequest{SpecSource: src, Foreground: *foreground, After: ports.TaskID(after)}
	if *request != "" {
		key := ports.RequestKey(*request)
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
