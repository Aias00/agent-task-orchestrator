package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/jackc/pgx/v5/pgxpool"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func openSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	return db
}

type mcpToolResult struct {
	StructuredContent envelope.Result
	IsError           bool
	Content           []struct{ Text string }
}

func mcpResult(t *testing.T, ctx context.Context, h http.Handler, token, version, method string, params any) json.RawMessage {
	t.Helper()
	body := jsonText(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	return rawMCPResult(t, ctx, h, token, version, body)
}

func rawMCPResult(t *testing.T, ctx context.Context, h http.Handler, token, version, body string) json.RawMessage {
	t.Helper()
	req := request(ctx, http.MethodPost, "/mcp", body, "")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if version != "" {
		req.Header.Set("MCP-Protocol-Version", version)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	reply := decode[struct{ Result, Error json.RawMessage }](t, w.Body.Bytes())
	if w.Code != http.StatusOK || len(reply.Result) == 0 || len(reply.Error) != 0 {
		t.Fatalf("MCP response: %d %s", w.Code, w.Body)
	}
	return reply.Result
}

func callMCP(t *testing.T, ctx context.Context, h http.Handler, token, version, tool string, args map[string]any) (envelope.Result, bool) {
	t.Helper()
	result := decode[mcpToolResult](t, mcpResult(t, ctx, h, token, version, "tools/call", map[string]any{
		"name": tool, "arguments": args,
	}))
	if len(result.Content) != 1 {
		t.Fatalf("missing MCP result for %s: %+v", tool, result)
	}
	reply := decode[envelope.Result](t, []byte(result.Content[0].Text))
	if reply.OK == result.IsError {
		t.Fatalf("inconsistent MCP result for %s: %+v", tool, result)
	}
	return reply, result.IsError
}

func cliReply(t *testing.T, ctx context.Context, options cli.Options, args ...string) envelope.Result {
	t.Helper()
	var out, stderr bytes.Buffer
	options.Out, options.Err = &out, &stderr
	code := cli.Run(ctx, options, args)
	reply := decode[envelope.Result](t, out.Bytes())
	want := 0
	if reply.Error != nil {
		want = envelope.ExitCode(reply.Error.Code)
	}
	if code != want || reply.OK != (code == 0) {
		t.Fatalf("command %v: exit %d, want %d, response %s, stderr %s", args, code, want, &out, &stderr)
	}
	return reply
}

func fixtureGit(t *testing.T, f *localFixture) func(string, ...string) []byte {
	t.Helper()
	return func(dir string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin", "HOME=" + f.root, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
			"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid", "GIT_TEMPLATE_DIR="}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %q: %v %s%s", args, err, out, stderr.String())
		}
		return bytes.TrimSpace(out)
	}
}

func initGitFixture(t *testing.T, f *localFixture) func(string, ...string) []byte {
	t.Helper()
	must(t, os.Mkdir(f.repo.Root, 0700))
	git := fixtureGit(t, f)
	git(f.repo.Root, "init", "--object-format=sha1")
	return git
}

func initProjects(t *testing.T, f *localFixture, control string) *sqlite.ProjectStore {
	t.Helper()
	must(t, sqlite.MigrateProjects(f.ctx, f.path, control))
	store, err := sqlite.OpenProjects(f.ctx, f.path, control, false)
	must(t, err)
	return store
}

func initPostgresController(t *testing.T, ctx context.Context, pool *pgxpool.Pool, cluster ports.ClusterID,
	nodes map[ports.NodeID]postgres.NodeConfig, policy ports.JSONDocument) *postgres.Store {
	t.Helper()
	store := &postgres.Store{Pool: pool, Cluster: cluster, Policy: policy, PolicySHA: contract.SHA256(policy),
		Nodes: nodes, Codec: contract.Codec{}}
	_, err := store.Initialize(ctx)
	must(t, err)
	return store
}

type localGitParentEnv struct {
	authority  *sqlite.Parents
	repository *gitops.Repository
	executor   *runtime.Executor
	engine     *parent.Engine
}

func newLocalGitParentEnv(t *testing.T, f *localFixture, codec contract.Codec,
	workers map[ports.ProviderKind]ports.WorkerAdapter, childRuntime parent.ChildRuntime,
	onLaunch func(ports.RunPreparation)) localGitParentEnv {
	t.Helper()
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	authority, err := sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, authority.Close()) })
	repository := &gitops.Repository{
		WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"),
		CanonicalJSON: codec.CanonicalJSON,
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := f.store.Task(ctx, b.ID)
			return row.Spec, err
		},
	}
	checks := verification.Checks{Tx: f.store, Tasks: f.store, Products: repository, Env: []string{},
		Exec: fixtureExec(func(ctx context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			cmd := exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...)
			cmd.Dir, cmd.Env = req.Directory, []string{"HOME=" + f.root, "PATH=/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			exit := 0
			if err != nil {
				var failure *exec.ExitError
				if !errors.As(err, &failure) {
					return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited, Stdout: out}, err
				}
				exit = failure.ExitCode()
			}
			return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(exit), Cleanup: ports.ProcessExited, Stdout: out}, nil
		}),
	}
	executor := &runtime.Executor{
		Rows: f.store, Runs: f.store, Material: f.store, Control: f.store,
		Verify: f.store, Worktrees: repository, Products: repository, Checks: checks,
		Inspector: f.process, Locks: platform.Locks{}, Codec: codec, ParentStopped: authority.ParentStopped,
		Workers: workers, Redact: func(s string) string { return s },
		StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"),
	}
	launcher := launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		onLaunch(p)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	engine := parent.NewLocalEngine(authority, parent.LocalBackend{
		Store: f.store, Git: repository, Launcher: launcher, Runtime: childRuntime,
	}, repository, f.store)
	return localGitParentEnv{authority: authority, repository: repository, executor: executor, engine: engine}
}
