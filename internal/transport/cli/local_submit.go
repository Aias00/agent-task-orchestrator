package cli

import (
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func localSpec(ctx context.Context, opts Options, argv []string, submit bool) int {
	fs := flag.NewFlagSet("spec", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	repo := fs.String("repo", "", "")
	spec := fs.String("spec", "", "")
	request := fs.String("request-id", "", "")
	foreground := fs.Bool("foreground", false, "")
	if fs.Parse(argv) != nil || fs.NArg() != 0 || *repo == "" || *spec == "" || !submit && (*foreground || *request != "") {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if opts.Host == nil || opts.Host.App == nil {
		return emit(opts, envelope.Fail(ports.ErrLocalSchemaMismatch, "", nil))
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
		return emit(opts, envelope.Fail(ports.ErrInvalidSpec, "", nil))
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return emit(opts, envelope.Fail(ports.ErrInvalidSpec, "", nil))
	}
	f, err := os.Open(path)
	if err != nil {
		return emit(opts, envelope.Fail(ports.ErrInvalidSpec, "", nil))
	}
	defer f.Close()
	const maxSpec = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(f, maxSpec+1))
	if err != nil || len(raw) > maxSpec {
		return emit(opts, envelope.Fail(ports.ErrInvalidSpec, "", nil))
	}
	if _, err = validate.StrictObject(raw); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	src.SpecDirectory, src.RawSpec = filepath.Dir(path), raw
	caller := auth.LocalCaller()
	if !submit {
		result, err := opts.Host.Queries.Validate(ctx, caller, src)
		if err == nil && len(result.Preview) > 0 {
			return emit(opts, envelope.OKBytes(result.Preview))
		}
		return emitValue(opts, result, err)
	}
	req := ports.SubmitRequest{SpecSource: src, Foreground: *foreground}
	if *request != "" {
		key := ports.RequestKey(*request)
		req.Key = &key
	}
	result, err := opts.Host.App.Submit(ctx, caller, req)
	return emitValue(opts, presentation.Submission(result), err)
}
