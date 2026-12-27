package application

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

type stubAuthorizer struct {
	repo ports.Repository
}

func (s stubAuthorizer) Authorize(_ context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	r := s.repo
	return ports.AuthorizedScope{
		Principal: req.Caller.Principal,
		Scope:     ports.ScopeControl,
		Repo:      &r,
	}, nil
}

type stubCodec struct {
	ports.ContractCodec
	spec ports.FrozenSpec
}

func (s stubCodec) NormalizeTask(_ context.Context, _ ports.SpecNormalization) (ports.FrozenSpec, error) {
	return s.spec, nil
}

type stubVerifyingWorktrees struct {
	ports.Worktrees
	verifyErr   error
	createCalls int
}

func (s *stubVerifyingWorktrees) VerifyRepository(_ context.Context, _ ports.Repository) error {
	return s.verifyErr
}

func (s *stubVerifyingWorktrees) Create(_ context.Context, _ ports.TaskBinding, _ ports.FrozenSpec) (ports.Worktree, error) {
	s.createCalls++
	return ports.Worktree{}, errors.New("Create must not run when repository verification fails")
}

func TestKeyedSubmitRejectsRepositoryBindingBeforeJournaling(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	journalPath := filepath.Join(root, "requests.db")
	if err := sqlite.InitializeRequests(ctx, journalPath); err != nil {
		t.Fatal(err)
	}
	journal, err := sqlite.OpenRequests(ctx, journalPath, contract.Codec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { journal.Close() })

	repo := ports.Repository{Alias: "demo", Root: root, Key: ports.RepoKey(filepath.Join(root, ".git"))}
	worktrees := &stubVerifyingWorktrees{
		verifyErr: &ports.APIError{Code: ports.ErrBindingChanged, Message: "Git top-level differs from the worktree"},
	}
	app := &Local{
		Authorization: stubAuthorizer{repo: repo},
		ResolveRepository: func(context.Context, string) (ports.Repository, error) {
			return repo, nil
		},
		Codec: stubCodec{
			spec: ports.FrozenSpec{
				Repo: repo,
				Base: ports.GitOID("0123456789abcdef0123456789abcdef01234567"),
				Contract: ports.WorkerContract{
					Agent: ports.AgentSelection{Kind: ports.ProviderCodex},
				},
			},
		},
		Journal:   journal,
		Worktrees: worktrees,
	}

	key := ports.RequestKey("submit-preflight-binding-check")
	caller := ports.Caller{
		Origin:    ports.OriginMCP,
		Authority: ports.LocalAuthority,
		Principal: "coordinator",
	}
	req := ports.SubmitRequest{
		SpecSource: ports.SpecSource{
			RepoAlias: "demo",
			RawSpec:   ports.JSONDocument(`{"schema_version":1,"repo":"demo"}`),
		},
		Key: &key,
	}

	_, err = app.Submit(ctx, caller, req)
	var apiErr *ports.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != ports.ErrBindingChanged {
		t.Fatalf("expected ErrBindingChanged without journaling, got %v", err)
	}
	if worktrees.createCalls != 0 {
		t.Fatalf("expected Create not to be called, got %d", worktrees.createCalls)
	}
	db, err := sql.Open("sqlite", journalPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM requests").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected 0 journal rows after preflight rejection, got %d", count)
	}
}
