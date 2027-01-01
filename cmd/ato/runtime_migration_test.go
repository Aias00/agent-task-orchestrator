package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type runtimeCLI struct {
	root, repo, bin string
	store           *sqlite.Local
}

func newRuntimeCLI(t *testing.T, script string) runtimeCLI {
	t.Helper()
	return runtimeFixture(t, script, false)
}

// Historical ledgers, direct policies and local workflow APIs require a
// pre-enrollment installation. Keep the default fixture on a fresh desktop.
func legacyRuntimeCLI(t *testing.T, script string) runtimeCLI {
	t.Helper()
	return runtimeFixture(t, script, true)
}

func runtimeFixture(t *testing.T, script string, legacy bool) runtimeCLI {
	t.Helper()
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("set ATO_INTEGRATION_GIT=1 to enable isolated Git fixtures")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	exe, err := os.Executable()
	requireNoError(t, err)
	repo := filepath.Join(root, "repo")
	provider := filepath.Join(root, "fixture-codex")
	bindDetachedFixtureOwner(t, root)
	for k, v := range map[string]string{"HOME": root, "CODEX_HOME": filepath.Join(root, "codex"),
		"ATO_SUBMISSION_KIND": "agy", "ATO_REPO_ROOT": repo, "ATO_REPO_ALIAS": "fixture", "ATO_REPO_KEY": "", "ATO_CODEX_BIN": provider,
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "ATO_FIXTURE_ROOT": root} {
		t.Setenv(k, v)
	}
	// Each CLI helper reexecutes this test binary. Skip the race runtime's
	// one-second exit delay in those processes while keeping race reporting.
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	// The subprocess helper receives this through the process environment,
	// and every provider path points to the synthetic command.
	const preflight = `#!/bin/sh
if [ "$1" = exec ] && [ "$2" = --help ]; then
    printf '%s\n' 'Usage: codex exec [OPTIONS] --sandbox --json --output-schema --output-last-message'
    exit 0
fi
`
	requireNoError(t, os.WriteFile(provider, []byte(preflight+script), 0700))
	archiveGit(t, root, "init", "--quiet", "--template=", "--object-format=sha1", repo)
	requireNoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("fixture\n"), 0600))
	archiveGit(t, repo, "add", "README.md")
	archiveGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "commit", "--quiet", "-m", "initial")
	f := runtimeCLI{root: root, repo: repo, bin: exe}
	if legacy {
		_, err = host.Maintenance(t.Context(), host.LayoutFromEnv(), "initialize", "local")
		requireNoError(t, err)
	}
	f.call(t, "system", "initialize", "--confirm")
	store, err := sqlite.OpenLocal(t.Context(), host.LayoutFromEnv().TasksDB, contract.Codec{}, "fixture", false)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, store.Close()) })
	f.store = store
	return f
}

func (f runtimeCLI) call(t *testing.T, args ...string) json.RawMessage {
	t.Helper()
	started := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.bin, append([]string{"--ato-cli-fixture"}, args...)...)
	cmd.Dir = f.root
	raw, err := cmd.Output()
	var reply envelope.Result
	if unmarshal := json.Unmarshal(raw, &reply); err != nil || unmarshal != nil || !reply.OK {
		if ctx.Err() != nil {
			f.logRuntimeState(t)
		}
		var stderr []byte
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			stderr = exit.Stderr
		}
		t.Fatalf("ato %q after %s: process=%v context=%v json=%v\nstdout: %s\nstderr: %s",
			args, time.Since(started).Round(time.Millisecond), err, ctx.Err(), unmarshal, raw, stderr)
	}
	return reply.Data
}

func (f runtimeCLI) callStatus(t *testing.T, ctx context.Context, code ports.ErrorCode, args ...string) json.RawMessage {
	t.Helper()
	cmd := exec.CommandContext(ctx, f.bin, append([]string{"--ato-cli-fixture"}, args...)...)
	cmd.Dir = f.root
	raw, err := cmd.Output()
	reply := value[envelope.Result](t, raw)
	if reply.OK != (code == "") || (err == nil) != reply.OK || (!reply.OK && (reply.Error == nil || reply.Error.Code != code)) {
		t.Fatalf("%q: got %s (%v), want %s", args, raw, err, code)
	}
	return reply.Data
}

func bootstrapServices(t *testing.T, ctx context.Context) *host.Services {
	t.Helper()
	services, err := host.Bootstrap(ctx)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, services.Close()) })
	return services
}

func stopParentOnCleanup(t *testing.T, services *host.Services, id ports.TaskID) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if services.ParentEngine.RequestStop(ctx, id) == nil {
			_ = services.ParentEngine.TickLocal(ctx, id)
		}
	})
}

func cleanupParentCLI(t *testing.T, f runtimeCLI, id ports.TaskID, confirm bool) ports.ParentCleanupReport {
	t.Helper()
	args := []string{"project", "cleanup", string(id)}
	if confirm {
		args = append(args, "--confirm")
	}
	return value[ports.ParentCleanupReport](t, f.call(t, args...))
}

func (f runtimeCLI) logRuntimeState(t *testing.T) {
	t.Helper()
	if f.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	tasks, err := f.store.Tasks(ctx, nil)
	if err != nil || len(tasks) == 0 {
		t.Logf("fixture ledger has %d tasks: %v", len(tasks), err)
		return
	}
	for _, task := range tasks {
		id := task.Summary.Task.ID
		run, runErr := f.store.ActiveRunID(ctx, id)
		t.Logf("fixture task %s: state=%s run_lookup_error=%v", id, task.Summary.State, runErr)
		if run == nil {
			continue
		}
		record, err := f.store.Run(ctx, *run)
		if err != nil {
			t.Logf("fixture run %s lookup: %v", *run, err)
		} else if record.Executor != nil {
			process, err := (platform.Inspector{}).Inspect(ctx, *record.Executor)
			t.Logf("fixture run %s: state=%s executor=%s inspection_error=%v", *run, record.State, process.Disposition, err)
		}
		events, eventErr := f.store.Events(ctx, id, nil, 20)
		var stages []string
		for _, event := range events {
			stages = append(stages, event.Kind+"@"+event.OccurredAt.Format(time.RFC3339Nano))
		}
		logPath := filepath.Join(host.LayoutFromEnv().RuntimeRoot, string(id), string(*run), "runner.log")
		log, logErr := os.Open(logPath)
		var diagnostic []byte
		if logErr == nil {
			diagnostic, logErr = io.ReadAll(io.LimitReader(log, 4096))
			log.Close()
		}
		t.Logf("fixture run %s events=%v (err=%v) runner.log=%q (err=%v)", *run, stages, eventErr, diagnostic, logErr)
	}
}

func (f runtimeCLI) spec(t *testing.T, worker, reviewer string) []string {
	t.Helper()
	name := filepath.Join(f.root, "spec.json")
	doc := fmt.Sprintf(`{"schema_version":1,"repo":%q,"base_ref":"HEAD","worker_contract":%s%s}`, f.repo, worker, reviewer)
	requireNoError(t, os.WriteFile(name, []byte(doc), 0600))
	return []string{"--repo", f.repo, "--spec", name}
}

const fixtureWorkerOK = `printf '%s\n' '{"version":2,"type":"worker.result","payload":{"self_checks":[],"status":"completed","summary":"fixture","acceptance_suggestions":[]}}' > "$destination"`
const fixtureWorkerBlocked = `printf '%s\n' '{"version":2,"type":"worker.result","payload":{"self_checks":[],"status":"blocked","summary":"fixture blocked","gaps":[{"id":"test","category":"missing_evidence","reason":"check_receipt_missing","subject":{"kind":"criterion","ref":"check"},"evidence":[],"suggested_action":"verify"}],"acceptance_suggestions":[]}}' > "$destination"`
const fixtureFindOutput = `while [ "$#" -gt 0 ]; do
 if [ "$1" = "-o" ]; then destination="$2"; shift; fi
 shift
done
`

func value[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var v T
	requireNoError(t, json.Unmarshal(raw, &v))
	return v
}

func runtimeTaskID(t *testing.T, raw json.RawMessage) ports.TaskID {
	t.Helper()
	id := value[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, raw).ID
	if !contract.ValidID(string(id), "task") {
		t.Fatalf("missing task ID: %s", raw)
	}
	return id
}

func requireRuntimeState(t *testing.T, f runtimeCLI, id ports.TaskID, state ports.TaskState, reason ports.ErrorCode) ports.TaskRecord {
	t.Helper()
	row, err := f.store.Task(t.Context(), id)
	requireNoError(t, err)
	var blocker ports.ErrorCode
	if row.Summary.Blocker != nil {
		blocker = *row.Summary.Blocker
	}
	if row.Summary.State != state || blocker != reason {
		t.Fatalf("state=%s/%s, want %s/%s", row.Summary.State, blocker, state, reason)
	}
	return row
}

func TestRuntimeCLILifecycle(t *testing.T) {
	f := legacyRuntimeCLI(t, fixtureFindOutput+`printf 'hi\n' > hello.txt
`+fixtureWorkerOK)
	args := f.spec(t, `{"objective":"Produce hello.txt","scope":"hello.txt","authorization":"local fixture",
	"acceptance":[{"id":"hello","kind":"command","description":"hello exists","checks":[["/bin/sh","-c","test \"$(cat hello.txt)\" = hi"]]},
	{"id":"user-ok","kind":"manual","description":"User sign-off"}]}`, "")
	preview := f.call(t, append([]string{"project", "validate"}, args...)...)
	task := runtimeTaskID(t, f.call(t, append([]string{"run", "--foreground"}, args...)...))
	row := requireRuntimeState(t, f, task, "completed", "")
	if !strings.Contains(string(preview), string(row.Spec.Digest)) {
		t.Fatalf("validate digest differed: %s", preview)
	}
	run, err := f.store.ActiveRunID(t.Context(), task)
	requireNoError(t, err)
	checks, err := f.store.CurrentChecks(t.Context(), task, run)
	requireNoError(t, err)
	if len(checks) != 1 || checks[0].State != "passed" {
		t.Fatalf("check receipts: %+v", checks)
	}
	status := f.call(t, "status", string(task))
	if !strings.Contains(string(status), `"origin":"agy"`) || !strings.Contains(string(status), `"state":"unsupported"`) {
		t.Fatalf("AGY notice: %s", status)
	}
	if listed := f.call(t, "list", "--repo", f.repo); !strings.Contains(string(listed), string(task)) {
		t.Fatalf("list missed task: %s", listed)
	}
	diff := f.call(t, "project", "diff", string(task), "--stat")
	if !strings.Contains(string(diff), "hello.txt") || strings.Contains(string(diff), "+hi") {
		t.Fatalf("stat diff: %s", diff)
	}
	trace := f.call(t, "project", "trace", string(task))
	if !strings.Contains(string(trace), "checks_finished") {
		t.Fatalf("missing check settlement: %s", trace)
	}
	f.call(t, "project", "recheck", string(task), "--checks-only")
	requireRuntimeState(t, f, task, "completed", "")
	f.call(t, "accept", string(task))
	row = requireRuntimeState(t, f, task, "completed", "")
	if row.Acceptance == nil || !strings.Contains(string(row.Acceptance.Detail), `"disposition":"accepted"`) {
		t.Fatalf("acceptance missing: %+v", row.Acceptance)
	}
	path := row.Worktree.Path
	f.call(t, "project", "cleanup", string(task), "--confirm")
	row = requireRuntimeState(t, f, task, "completed", "")
	if _, err := os.Stat(path); row.WorktreeState != "removed" || !os.IsNotExist(err) {
		t.Fatalf("cleanup state=%s, stat=%v", row.WorktreeState, err)
	}
}

func TestStandaloneSchema7UpgradeRehearsal(t *testing.T) {
	f := legacyRuntimeCLI(t, fixtureFindOutput+fixtureWorkerOK)
	args := f.spec(t, `{"objective":"Retain task history","scope":"fixture","authorization":"local fixture",`+
		`"acceptance":[{"id":"done","kind":"command","description":"fixture check","checks":[["/usr/bin/true"]]}]}`, "")
	id := runtimeTaskID(t, f.call(t, append([]string{"run", "--foreground"}, args...)...))
	row := requireRuntimeState(t, f, id, "completed", "")
	before := f.call(t, "project", "trace", string(id))
	requireNoError(t, f.store.Close())
	f.store = nil
	path := host.LayoutFromEnv().TasksDB
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite", dsn.String())
	requireNoError(t, err)
	// Schema 7 has the same data tables, without the three handoff indexes.
	_, err = db.Exec(`DROP INDEX idx_host_check_open_key; DROP INDEX idx_host_check_claim_key;
		DROP INDEX idx_host_check_settlement; PRAGMA user_version=7`)
	requireNoError(t, err)
	requireNoError(t, db.Close())
	status := func(schema int, draining bool) {
		t.Helper()
		type sourceStatus struct {
			Schema   int  `json:"schema"`
			Draining bool `json:"draining"`
		}
		if got := value[sourceStatus](t, f.call(t, "system", "upgrade-snapshot", "--source-status")); got.Schema != schema || got.Draining != draining {
			t.Fatalf("source status = %+v, want schema %d, draining %t", got, schema, draining)
		}
	}
	status(7, false)
	cmd := exec.CommandContext(t.Context(), f.bin, "--ato-cli-fixture", "system", "migrate", "--target", "local", "--confirm")
	cmd.Dir = f.root
	raw, err := cmd.Output()
	if err == nil || value[envelope.Result](t, raw).Error.Code != ports.ErrBusy {
		t.Fatalf("migration without drain: %s, %v", raw, err)
	}
	status(7, false)
	source := filepath.Join(f.root, "source")
	f.call(t, "system", "upgrade-snapshot", source)
	trial := filepath.Join(f.root, "trial")
	if out, err := exec.CommandContext(t.Context(), "cp", "-R", source, trial).CombinedOutput(); err != nil {
		t.Fatalf("copy installer rehearsal ledger: %s, %v", out, err)
	}
	migrate := func() {
		t.Helper()
		f.call(t, "system", "drain-legacy", "--target", "local", "--confirm")
		status(7, true)
		for range 2 {
			if got := value[map[string]int](t, f.call(t, "system", "migrate", "--target", "local", "--confirm"))["local"]; got != ports.LocalSchemaVersion {
				t.Fatalf("migration returned schema %d", got)
			}
		}
		status(ports.LocalSchemaVersion, true)
		if got := value[ports.RuntimeReport](t, f.call(t, "system", "upgrade-preflight")); !got.Draining || len(got.ActiveRuns) != 0 {
			t.Fatalf("migrated ledger not ready for handover: %+v", got)
		}
		after := f.call(t, "project", "trace", string(id))
		if string(after) != string(before) {
			t.Fatalf("task history changed after migration:\nbefore: %s\nafter: %s", before, after)
		}
		store, err := sqlite.OpenLocal(t.Context(), host.LayoutFromEnv().TasksDB, contract.Codec{}, "fixture", true)
		requireNoError(t, err)
		defer store.Close()
		task, err := store.Task(t.Context(), id)
		requireNoError(t, err)
		if task.Spec.Digest != row.Spec.Digest || task.Product == nil || task.Product.ID != row.Product.ID {
			t.Fatal("migration changed the historical task spec or settled product")
		}
	}
	originalHome := os.Getenv("ATO_HOME")
	t.Setenv("ATO_HOME", trial)
	migrate()
	t.Setenv("ATO_HOME", originalHome)
	status(7, false)
	migrate()
	t.Setenv("ATO_HOME", source)
	status(7, false)
}

func TestRuntimeCLIWorkspace(t *testing.T) {
	f := newRuntimeCLI(t, fixtureFindOutput+`/bin/cat > "$ATO_FIXTURE_ROOT/prompt"
printf 'workspace report\n' > report.md
`+fixtureWorkerOK)
	t.Setenv("ATO_REPO_ROOT", "")
	t.Setenv("ATO_REPO_ALIAS", "")
	spec := filepath.Join(f.root, "report.json")
	requireNoError(t, os.WriteFile(spec, []byte(`{
		"schema_version":1,
		"worker_contract":{
			"objective":"Produce report.md",
			"scope":"task workspace",
			"authorization":"synthetic fixture",
			"acceptance":[{"id":"report","kind":"command","description":"Check the report",
				"checks":[["/bin/sh","-c","test \"$(cat report.md)\" = 'workspace report'"]]}]
		},
		"materials":["Synthetic report source"]
	}`), 0600))
	id := runtimeTaskID(t, f.call(t, "run", "--foreground", "--spec", spec))
	record := requireRuntimeState(t, f, id, "completed", "")
	if !contract.IsWorkspace(filepath.Join(host.LayoutFromEnv().StateRoot, "task-workspaces"), record.Spec.Repo) ||
		record.Spec.Base != contract.WorkspaceBase {
		t.Fatalf("unexpected placement: %+v at %s", record.Spec.Repo, record.Spec.Base)
	}
	prompt, err := os.ReadFile(filepath.Join(f.root, "prompt"))
	requireNoError(t, err)
	if !strings.Contains(string(prompt), "Synthetic report source") {
		t.Fatalf("worker prompt is missing the supplied material: %s", prompt)
	}
	view := f.call(t, "task-surface", string(id))
	if !strings.Contains(string(view), string(id)) {
		t.Fatalf("task surface is missing the workspace task: %s", view)
	}
	manifest := value[ports.ArtifactManifest](t, f.call(t, "artifact", string(id)))
	chunk := value[ports.ArtifactChunk](t, f.call(t, "artifact-read", string(id), "--artifact-id", string(manifest.ID), "--offset", "0"))
	if manifest.Task != id || manifest.Bytes == 0 || !strings.Contains(string(chunk.Data), "+workspace report") ||
		chunk.ChunkSHA != contract.SHA256(chunk.Data) {
		t.Fatalf("workspace artifact: manifest=%+v chunk=%+v", manifest, chunk)
	}
}

func TestRuntimeCLIGuardrailStopResume(t *testing.T) {
	f := legacyRuntimeCLI(t, fixtureFindOutput+`if [ -e "$ATO_FIXTURE_ROOT/repair" ]; then
 printf 'fixture\n' > README.md
 printf 'repair\n' > app.py
else
 printf 'protected edit\n' > README.md
fi
`+fixtureWorkerOK)
	args := f.spec(t, `{"objective":"Edit app.py without touching README","scope":"app.py","authorization":"local fixture","max_attempts":1,
		"acceptance":[{"id":"check","kind":"command","description":"pass","checks":[["/usr/bin/true"]]}]}`, `,"guardrails":{"protected_paths":["README.md"]}`)
	custom := filepath.Join(f.root, "custom-storage")
	f.call(t, "system", "worktree-storage", "set", custom)
	task := runtimeTaskID(t, f.call(t, append([]string{"run", "--foreground"}, args...)...))
	blocked := requireRuntimeState(t, f, task, "blocked", ports.ErrGuardrailViolation)
	checkCheckout := func(want string) {
		t.Helper()
		doc := value[map[string]any](t, f.call(t, "status", string(task)))
		if doc["worktree_state"] != "present" || doc["worktree_observation"] != want {
			t.Fatalf("ledger %v observation %v, want present/%s", doc["worktree_state"], doc["worktree_observation"], want)
		}
	}
	checkCheckout("linked")
	status := value[struct {
		History []map[string]any `json:"run_history"`
	}](t, f.call(t, "status", string(task)))
	if len(status.History) != 1 || status.History[0]["run_elapsed_seconds"] == nil ||
		status.History[0]["time_to_owner_seconds"] == nil || status.History[0]["time_to_first_worker_seconds"] == nil {
		t.Fatalf("missing run milestones: %+v", status.History)
	}
	path := blocked.Worktree.Path
	requireNoError(t, os.Rename(path, path+".saved"))
	checkCheckout("missing")
	issues := value[host.RuntimeIssues](t, f.call(t, "system", "runtime-status", "--issues"))
	if issues.Observed != 1 || issues.Discrepancies != 1 || len(issues.Tasks) != 1 || issues.Tasks[0].Task != task || issues.Tasks[0].Observed != "missing" {
		t.Fatalf("missing checkout inventory: %+v", issues)
	}
	f.callStatus(t, t.Context(), ports.ErrBindingChanged, "resume", string(task), "--foreground")
	requireNoError(t, os.Mkdir(path, 0700))
	checkCheckout("binding_changed")
	requireNoError(t, os.Remove(path))
	requireNoError(t, os.Rename(path+".saved", path))
	checkCheckout("linked")
	f.call(t, "stop", string(task))
	requireRuntimeState(t, f, task, "stopped", ports.ErrStopped)
	requireNoError(t, os.WriteFile(filepath.Join(f.root, "repair"), nil, 0600))
	f.call(t, "system", "worktree-storage", "reset")
	f.call(t, "resume", string(task), "--foreground")
	done := requireRuntimeState(t, f, task, "completed", "")
	if blocked.Spec.Digest != done.Spec.Digest || blocked.Worktree.Path != done.Worktree.Path ||
		filepath.Dir(done.Worktree.Path) != filepath.Join(custom, "worktrees") {
		t.Fatal("resume changed frozen binding")
	}
}

func TestRuntimeCLICodexLargeEventBeforeResult(t *testing.T) {
	f := newRuntimeCLI(t, fixtureFindOutput+`
/usr/bin/awk 'BEGIN {for (i = 0; i < 16384; i++) printf "%0128d", 0; print ""}'
`+fixtureWorkerOK)
	args := f.spec(t, `{"objective":"Settle after a large worker event","scope":"synthetic worktree","authorization":"local fixture",
		"acceptance":[{"id":"check","kind":"command","description":"independent fixture check","checks":[["/usr/bin/true"]]}]}`, "")
	task := runtimeTaskID(t, f.call(t, append([]string{"run", "--foreground"}, args...)...))
	row := requireRuntimeState(t, f, task, "completed", "")
	if row.Product == nil {
		t.Fatal("worker output prevented the verified product from settling")
	}
	run, err := f.store.ActiveRunID(t.Context(), task)
	requireNoError(t, err)
	if run == nil {
		t.Fatal("settled task has no run")
	}
	logs, err := filepath.Glob(filepath.Join(host.LayoutFromEnv().RuntimeRoot, string(task), string(*run), "attempt-1", "worker-*", "stdout.jsonl"))
	requireNoError(t, err)
	if len(logs) != 1 {
		t.Fatalf("expected one captured output file, found %v", logs)
	}
	raw, err := os.ReadFile(logs[0])
	requireNoError(t, err)
	if len(raw) != (2<<20)+1 || raw[len(raw)-1] != '\n' {
		t.Fatalf("worker output did not retain the full 2 MiB line and newline, got %d bytes", len(raw))
	}
}

func TestRuntimeCLIIncompleteCodexPackageLeavesNoTask(t *testing.T) {
	f := newRuntimeCLI(t, fixtureFindOutput+fixtureWorkerOK)
	root := filepath.Join(f.root, "codex-package")
	for _, dir := range []string{"bin", "codex-resources", "codex-path"} {
		requireNoError(t, os.MkdirAll(filepath.Join(root, dir), 0700))
	}
	executable := filepath.Join(root, "bin", "codex")
	requireNoError(t, os.Rename(os.Getenv("ATO_CODEX_BIN"), executable))
	t.Setenv("ATO_CODEX_BIN", executable)
	requireNoError(t, os.WriteFile(filepath.Join(root, "codex-package.json"), []byte(`{
		"layoutVersion":1,"variant":"codex","entrypoint":"bin/codex","execServer":"bin/codex-exec-server",
		"resourcesDir":"codex-resources","pathDir":"codex-path"}`), 0600))
	const missing = "codex-code-mode-host"
	if report := f.call(t, "agent", "doctor"); !strings.Contains(string(report), missing) {
		t.Fatalf("doctor did not diagnose missing package component: %s", report)
	}
	args := f.spec(t, `{"objective":"Run a synthetic check","scope":"synthetic checkout","authorization":"local fixture",
		"acceptance":[{"id":"check","kind":"command","description":"independent fixture check","checks":[["/usr/bin/true"]]}]}`, "")
	command := exec.CommandContext(t.Context(), f.bin, append([]string{"--ato-cli-fixture", "run"}, args...)...)
	command.Dir = f.root
	raw, err := command.Output()
	reply := value[envelope.Result](t, raw)
	if err == nil || reply.OK || reply.Error == nil || reply.Error.Code != ports.ErrUnsupportedCapability ||
		!strings.Contains(reply.Error.Message, missing) {
		t.Fatalf("run did not reject the missing helper: %s, %v", raw, err)
	}
	rows, err := f.store.Tasks(t.Context(), nil)
	requireNoError(t, err)
	if len(rows) != 0 {
		t.Fatalf("failed worker preflight created %d task rows", len(rows))
	}
}

func TestRuntimeBackgroundGroups(t *testing.T) {
	for _, kind := range []string{"worker", "reviewer", "check", "sigterm", "fast"} {
		t.Run(kind, func(t *testing.T) {
			// Both the leader and a descendant ignore TERM so group escalation
			// is observable. The real CLI owns the executor in its own session.
			const linger = `trap '' TERM
/bin/sleep 60 &
descendant=$!
printf '%s %s\n' "$$" "$descendant" > "$ATO_FIXTURE_ROOT/pids"
wait "$descendant"
`
			script := fixtureFindOutput + fixtureWorkerOK
			switch kind {
			case "worker", "sigterm":
				// Ignore capability probes and block only an actual worker invocation.
				script = fixtureFindOutput + `[ -n "$destination" ] || exit 0
` + linger
			case "reviewer":
				script = `if [ "$2" = "--sandbox" ] && [ "$3" = "read-only" ]; then
` + linger + `else
` + script + `
fi`
			}
			f := newRuntimeCLI(t, script)
			base := `{"objective":"Fixture","scope":"local","authorization":"synthetic only","max_attempts":1,
				"acceptance":[{"id":"check","kind":"command","description":"fixture","checks":%s}]}`
			checks := "[[\"/usr/bin/true\"]]"
			reviewer := ""
			if kind == "reviewer" {
				reviewer = `,"reviewer":{"agent":{"kind":"codex"}}`
			}
			if kind == "check" {
				check := filepath.Join(f.root, "fixture-check")
				requireNoError(t, os.WriteFile(check, []byte("#!/bin/sh\n"+linger), 0700))
				checks = fmt.Sprintf("[[%q]]", check)
			}
			if kind == "worker" {
				system := f.call(t, "system", "status")
				policy := f.call(t, "system", "notification-policy", "--repo", f.repo)
				doctor := f.call(t, "agent", "doctor")
				if !strings.Contains(string(system), `"schema_version":2`) || !strings.Contains(string(policy), `"repo_muted":false`) ||
					!strings.Contains(string(policy), `"notifications_enabled":true`) || !strings.Contains(string(doctor), `"codex"`) {
					t.Fatalf("unexpected system, policy or doctor output: %s %s %s", system, policy, doctor)
				}
			}
			args := f.spec(t, fmt.Sprintf(base, checks), reviewer)
			id := runtimeTaskID(t, f.call(t, append([]string{"run"}, args...)...))
			active, err := f.store.ActiveRunID(t.Context(), id)
			requireNoError(t, err)
			if active == nil {
				t.Fatal("no active run")
			}
			var run ports.RunRecord
			var pids [2]int
			inspector := platform.Inspector{}
			deadline := time.Now().Add(8 * time.Second)
			for {
				raw, _ := os.ReadFile(filepath.Join(f.root, "pids"))
				if len(strings.Fields(string(raw))) == 2 {
					for i, field := range strings.Fields(string(raw)) {
						pids[i], err = strconv.Atoi(field)
						requireNoError(t, err)
					}
				}
				run, err = f.store.Run(t.Context(), *active)
				requireNoError(t, err)
				if kind == "fast" && run.State == ports.RunSettled || run.Child != nil && run.Child.PID == pids[0] && pids[1] > 0 {
					break
				}
				if time.Now().After(deadline) {
					raw, _ := os.ReadFile(filepath.Join(host.LayoutFromEnv().RuntimeRoot, string(id), string(*active), "runner.log"))
					t.Fatalf("fixture did not start: %+v; %q", run, raw)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if kind == "fast" {
				// Parent can retry the original registration after a rapid
				// settlement. It must not put the run back into running.
				err = f.store.MarkRunStarted(t.Context(), ports.RunClaim{TaskID: id, RunID: *active, Identity: *run.Executor, LaunchToken: run.Launch.Intent.Token})
				if err == nil {
					t.Fatal("late startup was accepted")
				}
				requireRuntimeState(t, f, id, "completed", "")
				// A settled executor can still access the node journal on exit.
				// Keep TempDir alive until its process has finished.
				exit, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				waitFixtureExits(t, exit, *run.Executor)
				return
			}
			identities := []ports.ProcessIdentity{*run.Child}
			descendant, err := inspector.Identify(t.Context(), pids[1])
			requireNoError(t, err)
			identities = append(identities, descendant)
			group := ports.ProcessGroup{Leader: *run.Child, PGID: run.Child.PID, Witnesses: identities}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, _ = inspector.StopOwnedGroup(ctx, group, time.Millisecond)
			})
			childGroup, err := syscall.Getpgid(run.Child.PID)
			requireNoError(t, err)
			executorGroup, err := syscall.Getpgid(run.Executor.PID)
			requireNoError(t, err)
			if childGroup != run.Child.PID || childGroup == executorGroup {
				t.Fatal("child is not in a separate group")
			}
			report := value[ports.RuntimeReport](t, f.call(t, "system", "upgrade-preflight"))
			if len(report.ActiveRuns) != 1 || report.ActiveRuns[0].Binding.RunID != *active ||
				len(report.RunOwners) != 1 || !report.RunOwners[0].Runtime.Current ||
				report.RunOwners[0].Runtime.Process == nil || *report.RunOwners[0].Runtime.Process != *run.Executor {
				t.Fatal("preflight did not retain the live executor")
			}
			if kind == "worker" {
				if err := f.store.VerifyUpgradeRuns(t.Context(), ports.RuntimeReport{}); err == nil {
					t.Fatal("preflight missed an unsettled run outside the inventory")
				}
				report.RunOwners[0].Runtime.Declaration.Handover++
				if err := f.store.VerifyUpgradeRuns(t.Context(), report); err == nil {
					t.Fatal("preflight accepted an incompatible handover protocol")
				}
				q := f.call(t, "agent", "ask", string(id), "--kind", "clarification", "--question", "Confirm?", "--reason", "fixture")
				receipt := value[struct {
					Command ports.CommandID `json:"command_id"`
					Request ports.RequestID `json:"request_id"`
					Task    ports.TaskID    `json:"task_id"`
				}](t, q)
				request, err := contract.CommandQuestionID(receipt.Command)
				requireNoError(t, err)
				if receipt.Request != request || receipt.Task != id {
					t.Fatalf("question receipt mismatch: %s", q)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
				defer cancel()
				waitFixtureCondition(t, ctx, "open question for live worker", func() bool {
					open := "open"
					rows, err := f.store.Questions(ctx, &id, &open)
					requireNoError(t, err)
					for _, row := range rows {
						if row.ID == request && row.TaskID == id && row.RunID != nil && *row.RunID == *active &&
							row.State == open && row.Text == "Confirm?" {
							return true
						}
					}
					return false
				})
			}
			if kind == "sigterm" {
				requireNoError(t, syscall.Kill(run.Executor.PID, syscall.SIGTERM))
			} else {
				f.call(t, "stop", string(id))
			}
			deadline = time.Now().Add(9 * time.Second)
			for {
				run, err = f.store.Run(t.Context(), *active)
				requireNoError(t, err)
				if run.State == ports.RunSettled {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("run did not settle: %+v", run)
				}
				time.Sleep(25 * time.Millisecond)
			}
			want, reason := ports.TaskState("stopped"), ports.ErrStopped
			if kind == "worker" || kind == "sigterm" {
				want, reason = "blocked", ports.ErrExecutionUnknown
			}
			row := requireRuntimeState(t, f, id, want, reason)
			recovery, err := f.store.RecoveryEvidence(t.Context(), id, *active)
			requireNoError(t, err)
			if !row.Stop || run.Child != nil || (len(recovery) > 0) != (want == "blocked") {
				t.Fatalf("stop evidence: %+v run=%+v recovery=%s", row.Summary, run, recovery)
			}
			for _, identity := range identities {
				observed, err := inspector.Inspect(t.Context(), identity)
				requireNoError(t, err)
				if observed.Disposition == ports.ProcessLive || observed.Disposition == ports.ProcessUnknown {
					t.Fatalf("unreaped fixture: %+v", observed)
				}
			}
		})
	}
}

func TestRuntimeCLISpecGuardrailAndReviewerNormalization(t *testing.T) {
	f := newRuntimeCLI(t, fixtureFindOutput+fixtureWorkerOK)
	worker := `{"objective":"Fixture","scope":"local","authorization":"fixture","acceptance":[{"id":"check","kind":"command","description":"check","checks":[["/usr/bin/true"]]}]}`
	args := f.spec(t, worker, `,"guardrails":{"protected_paths":["README.md"],"forbid_delete_paths":["app.py"]},"reviewer":{"agent":{"kind":"codex"},"design_docs":["README.md"],"checklist":["Check tests"]}`)
	raw := f.call(t, append([]string{"project", "validate"}, args...)...)
	preview := value[map[string]any](t, raw)
	if !contract.ValidSHA(ports.SHA256(fmt.Sprint(preview["spec_sha256"]))) || preview["repo"] != f.repo {
		t.Fatalf("invalid preview: %s", raw)
	}
	data, err := os.ReadFile(args[3])
	requireNoError(t, err)
	codec := contract.Codec{Exec: platform.Executor{}}
	spec, err := codec.NormalizeTask(t.Context(), ports.SpecNormalization{Source: ports.SpecSource{LocalRepoPath: f.repo, SpecDirectory: f.root, RawSpec: data}})
	requireNoError(t, err)
	if preview["spec_sha256"] != string(spec.Digest) || !slices.Equal(spec.Guardrails.ProtectedPaths, []string{"README.md"}) ||
		!slices.Equal(spec.Guardrails.ForbidDeletePaths, []string{"app.py"}) || spec.Reviewer == nil ||
		!strings.Contains(string(spec.Reviewer.Document), `"path":"README.md"`) {
		t.Fatalf("CLI preview differs from normalized guardrails or reviewer: %s / %s", raw, spec.Document)
	}
	for _, tc := range []struct {
		replace, with string
		code          ports.ErrorCode
	}{
		{`"schema_version":1`, `"schema_version":99`, ports.ErrUnsupportedVersion},
		{`"protected_paths":["README.md"]`, `"protected_paths":["../escape"]`, ports.ErrInvalidSpec},
	} {
		requireNoError(t, os.WriteFile(args[3], []byte(strings.Replace(string(data), tc.replace, tc.with, 1)), 0600))
		cmd := exec.CommandContext(t.Context(), f.bin, append([]string{"--ato-cli-fixture", "project", "validate"}, args...)...)
		cmd.Dir = f.root
		raw, err := cmd.Output()
		repl := value[envelope.Result](t, raw)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || repl.Error == nil || repl.Error.Code != tc.code {
			t.Fatalf("invalid spec: exit=%v output=%s", err, raw)
		}
	}
}

func TestRuntimeCLIDeprecatedTimeoutIsIgnored(t *testing.T) {
	f := legacyRuntimeCLI(t, fixtureFindOutput+`/bin/cat > "$ATO_FIXTURE_ROOT/prompt"
`+fixtureWorkerBlocked)
	const checks = `["fixture"," two words ","世界"],["fixture","--order","β"]`
	args := f.spec(t, `{"objective":"Fixture","scope":"local","authorization":"fixture","max_attempts":1,
		"timeout_seconds":600,"acceptance":[{"id":"check","kind":"command","description":"check sequence","checks":[`+checks+`]}]}`,
		`,"guardrails":{"protected_paths":["README.md"]}`)
	preview := f.call(t, append([]string{"project", "validate"}, args...)...)
	id := runtimeTaskID(t, f.call(t, append([]string{"run", "--foreground"}, args...)...))
	frozen := requireRuntimeState(t, f, id, "blocked", "WORKER_BLOCKED")
	if !strings.Contains(string(preview), string(frozen.Spec.Digest)) {
		t.Fatalf("preview digest mismatch: %s", preview)
	}
	requireNoError(t, os.WriteFile(args[3], []byte("{}"), 0600))
	f.call(t, "resume", string(id), "--timeout-seconds=0")
	deadline := time.Now().Add(10 * time.Second)
	for {
		current, err := f.store.Task(t.Context(), id)
		requireNoError(t, err)
		if current.Summary.State == "blocked" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background resume did not settle: %+v", current.Summary)
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw := f.call(t, "status", string(id))
	status := value[struct {
		Execution struct {
			Policy   string   `json:"execution_policy"`
			Deadline *float64 `json:"execution_deadline"`
			Seconds  *int64   `json:"timeout_seconds"`
			Source   *string  `json:"timeout_source"`
		}
		History []struct {
			RunID ports.RunID `json:"run_id"`
		} `json:"run_history"`
	}](t, raw)
	if status.Execution.Policy != ports.ObserverOnly || status.Execution.Deadline != nil ||
		status.Execution.Seconds != nil || status.Execution.Source != nil || len(status.History) != 2 {
		t.Fatalf("wrong execution receipt: %s", raw)
	}
	prompt, err := os.ReadFile(filepath.Join(f.root, "prompt"))
	requireNoError(t, err)
	dispatch := value[struct {
		Version int
		Type    string
		Payload struct {
			Contract json.RawMessage
			Handoff  struct {
				Facts struct {
					Reason ports.ErrorCode `json:"previous_run_reason"`
				}
			} `json:"worker_handoff"`
		}
	}](t, prompt)
	if dispatch.Version != ports.AgentProtocolV2 || dispatch.Type != "worker.dispatch" || dispatch.Payload.Handoff.Facts.Reason != "WORKER_BLOCKED" {
		t.Fatalf("missing blocked run handoff: %s", prompt)
	}
	for _, part := range []string{checks, `"protected_paths":["README.md"]`, `"check_execution_authority":"execution_host"`} {
		if !strings.Contains(string(dispatch.Payload.Contract), part) {
			t.Fatalf("frozen contract lost %q: %s", part, dispatch.Payload.Contract)
		}
	}
	current := requireRuntimeState(t, f, id, "blocked", "WORKER_BLOCKED")
	if !slices.Equal(current.Spec.Document, frozen.Spec.Document) || current.Spec.Digest != frozen.Spec.Digest ||
		current.Worktree.Path != frozen.Worktree.Path || current.Worktree.Ref != frozen.Worktree.Ref || current.Spec.Base != frozen.Spec.Base {
		t.Fatal("deprecated timeout changed frozen task")
	}
}
