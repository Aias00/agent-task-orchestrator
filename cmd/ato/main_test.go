package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestParentCleanupArchive(t *testing.T) {
	testParentCleanupArchive(t)
}

func TestParentStopOwnedDescendants(t *testing.T) {
	testParentStopOwnedDescendants(t)
}

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "--ato-fixture-go-session" {
		if _, err := syscall.Setsid(); err == nil {
			_ = syscall.Exec(os.Args[2], os.Args[2:], os.Environ())
		}
		os.Exit(1)
	}
	// Reenter the real command in a subprocess with an isolated working directory.
	if len(os.Args) > 1 && os.Args[1] == "--ato-cli-fixture" {
		os.Args = append(os.Args[:1], os.Args[2:]...)
		main()
	}
	// The real observer-start command reexecutes the binary without the fixture flag.
	if len(os.Args) == 3 && os.Args[1] == "system" && os.Args[2] == "observer-serve" && usesDetachedFixtureHome() {
		os.Exit(runDetachedFixture())
	}
	if len(os.Args) > 1 && (os.Args[1] == runtime.ExecutorArgument || os.Args[1] == host.EmbeddedSchedulerArgument) {
		if usesDetachedFixtureHome() {
			os.Exit(runDetachedFixture())
		}
		main()
	}
	os.Exit(m.Run())
}

func TestRunHelpSkipsSubmission(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	exe, err := os.Executable()
	requireNoError(t, err)
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), exe, append([]string{"--ato-cli-fixture", "run"}, args...)...)
		cmd.Dir = root
		return cmd
	}
	checkHelp := func(args ...string) {
		t.Helper()
		cmd := command(args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || len(out) != 0 || !strings.Contains(stderr.String(), "Usage: ato run") || !strings.Contains(stderr.String(), "-after") {
			t.Errorf("run %q: %v, stdout %q, stderr %q", args, err, out, stderr.String())
		}
	}
	checkHelp("--help")
	layout := host.LayoutFromEnv()
	if _, err := os.Stat(layout.Home); !os.IsNotExist(err) {
		t.Fatalf("help touched ATO_HOME: %v", err)
	}

	f := runtimeCLI{root: root, bin: exe}
	f.call(t, "system", "initialize", "--confirm")
	checkHelp("-h")
	checkHelp("--repo", ".", "--help")
	db := archiveDB(t, layout.RequestsDB)
	var count int
	requireNoError(t, db.QueryRow("SELECT count(*) FROM lifecycle_ingress").Scan(&count))
	if count != 0 {
		t.Errorf("help recorded %d ingress attempts", count)
	}

	// A flag value or a positional argument named --help is still a submission.
	for _, tc := range []struct {
		args []string
		want ports.ErrorCode
	}{
		{[]string{"--spec", "--help"}, ports.ErrInvalidSpec},
		{[]string{"--", "--help"}, ports.ErrUsage},
		{[]string{"--after", "bad-id", "--help"}, ports.ErrUsage},
		{[]string{"--spec"}, ports.ErrUsage},
	} {
		out, err := command(tc.args...).Output()
		var reply envelope.Result
		requireNoError(t, json.Unmarshal(out, &reply))
		if err == nil || reply.OK || reply.IngressID == "" || reply.Error == nil || reply.Error.Code != tc.want {
			t.Errorf("run %q: expected a journaled %s error, got %v, %s", tc.args, tc.want, err, out)
		}
	}
}

func TestLocalListRepositoryPaths(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("set ATO_INTEGRATION_GIT=1 to enable isolated Git fixtures")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("ATO_REPO_ROOT", filepath.Join(root, "other"))
	t.Setenv("ATO_REPO_ALIAS", "registered")
	t.Setenv("ATO_REPO_KEY", "")

	ctx := t.Context()
	layout := host.LayoutFromEnv()
	requireNoError(t, sqlite.InitializeLocal(ctx, layout.TasksDB))
	requireNoError(t, sqlite.InitializeRequests(ctx, layout.RequestsDB))
	store, err := sqlite.OpenLocal(ctx, layout.TasksDB, contract.Codec{}, "fixture", false)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, store.Close()) })
	const pathTask ports.TaskID = "task-00000000000000000000000000000001"
	const aliasTask ports.TaskID = "task-00000000000000000000000000000002"
	for _, row := range []struct {
		name string
		id   ports.TaskID
	}{{"project", pathTask}, {"other", aliasTask}} {
		path := filepath.Join(root, row.name)
		git := exec.CommandContext(ctx, "git", "init", "--quiet", "--template=", path)
		git.Env = []string{"HOME=" + root, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("initialize fixture %s: %v\n%s", path, err, out)
		}
		repo := ports.Repository{Root: path, Key: ports.RepoKey(filepath.Join(path, ".git"))}
		task := ports.TaskBinding{ID: row.id, Kind: ports.StandaloneTask, Repository: repo}
		doc := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
		spec := ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc), Base: "0000000000000000000000000000000000000001"}
		_, err = store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: task}, Spec: spec}})
		requireNoError(t, err)
	}

	exe, err := os.Executable()
	requireNoError(t, err)
	project := filepath.Join(root, "project")
	for _, tc := range []struct {
		name, cwd, repo, wantRepo string
		wantTask                  ports.TaskID
		wantError                 ports.ErrorCode
	}{
		{name: "absolute", cwd: root, repo: project, wantRepo: project, wantTask: pathTask},
		{name: "relative", cwd: root, repo: "project", wantRepo: project, wantTask: pathTask},
		{name: "current directory", cwd: project, repo: ".", wantRepo: project, wantTask: pathTask},
		{name: "alias", cwd: root, repo: "@registered", wantRepo: "registered", wantTask: aliasTask},
		{name: "unknown alias", cwd: root, repo: "@missing", wantError: ports.ErrNotFound},
		{name: "offline path without history", cwd: root, repo: "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), exe, "--ato-cli-fixture", "list", "--repo", tc.repo, "--limit", "10")
			cmd.Dir = tc.cwd
			out, err := cmd.Output()
			var reply envelope.Result
			if decodeErr := json.Unmarshal(out, &reply); decodeErr != nil {
				t.Fatalf("list: exit %v, invalid JSON %q: %v", err, out, decodeErr)
			}
			if tc.wantError != "" {
				if err == nil || reply.OK || reply.Error == nil || reply.Error.Code != tc.wantError {
					t.Fatalf("list: exit %v, reply %s, want %s", err, out, tc.wantError)
				}
				return
			}
			requireNoError(t, err)
			var data struct {
				Tasks []struct {
					ID   ports.TaskID `json:"task_id"`
					Repo string       `json:"repo"`
				} `json:"tasks"`
			}
			requireNoError(t, json.Unmarshal(reply.Data, &data))
			if tc.wantTask == "" {
				if !reply.OK || data.Tasks == nil || len(data.Tasks) != 0 {
					t.Fatalf("list: got %s, want an empty task list", out)
				}
				return
			}
			if !reply.OK || len(data.Tasks) != 1 || data.Tasks[0].ID != tc.wantTask || data.Tasks[0].Repo != tc.wantRepo {
				t.Fatalf("list: got %s, want task %s with repo %s", out, tc.wantTask, tc.wantRepo)
			}
		})
	}

	services, err := host.Bootstrap(ctx)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, services.Close()) })
	principal := auth.Principal{Name: "fixture", Authority: ports.LocalAuthority,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repos: map[ports.RepoAlias]bool{"registered": true}}
	ctx = auth.WithPrincipal(ctx, principal)
	for _, origin := range []ports.Origin{ports.OriginREST, ports.OriginMCP} {
		caller := auth.NetworkCaller(principal, origin, ports.LocalAuthority)
		if reply := services.Gateway.Call(ctx, caller, ports.OpList, map[string]any{"repo": "registered"}); !reply.OK {
			t.Fatalf("%s rejected the authorized alias: %+v", origin, reply.Error)
		}
		for field, want := range map[string]ports.ErrorCode{"repo": ports.ErrNotFound, "local_repo_path": ports.ErrUsage} {
			reply := services.Gateway.Call(ctx, caller, ports.OpList, map[string]any{field: os.Getenv("ATO_REPO_ROOT")})
			if reply.OK || reply.Error == nil || reply.Error.Code != want {
				t.Fatalf("%s %s: got %+v, want %s", origin, field, reply, want)
			}
		}
	}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
