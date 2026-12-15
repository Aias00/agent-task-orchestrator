package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type taskHistoryFixture struct {
	t        *testing.T
	root     string
	services *host.Services
	db       *sql.DB
	codec    contract.Codec
	repo     ports.Repository
	base     ports.GitOID
}

func newTaskHistoryFixture(t *testing.T) *taskHistoryFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	historyMust(t, err)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	f := &taskHistoryFixture{t: t, root: root, codec: contract.Codec{Exec: platform.Executor{}, ATOHome: host.LayoutFromEnv().Home}}
	f.repo, f.base = f.newRepo("repo")
	_, err = host.Maintenance(t.Context(), host.LayoutFromEnv(), "initialize", "local")
	historyMust(t, err)
	f.services, err = host.Bootstrap(t.Context())
	historyMust(t, err)
	t.Cleanup(func() { historyMust(t, f.services.Close()) })
	f.db, err = sql.Open("sqlite", host.LayoutFromEnv().TasksDB)
	historyMust(t, err)
	t.Cleanup(func() { historyMust(t, f.db.Close()) })
	return f
}

func historyMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *taskHistoryFixture) git(repo string, args ...string) string {
	f.t.Helper()
	cmd := exec.CommandContext(f.t.Context(), "git", append([]string{"-C", repo, "-c", "user.name=Fixture",
		"-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = []string{"HOME=" + f.root, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		f.t.Fatalf("git %v: %v: %s", args, err, &stderr)
	}
	return strings.TrimSpace(string(data))
}

func (f *taskHistoryFixture) newRepo(name string) (ports.Repository, ports.GitOID) {
	f.t.Helper()
	root := filepath.Join(f.root, name)
	historyMust(f.t, os.Mkdir(root, 0700))
	f.git(root, "init", "-b", "main")
	historyMust(f.t, os.WriteFile(filepath.Join(root, "base.txt"), []byte("base\n"), 0600))
	f.git(root, "add", "base.txt")
	f.git(root, "commit", "-m", "base")
	r, err := f.codec.ResolveRepository(f.t.Context(), root)
	historyMust(f.t, err)
	return r, ports.GitOID(f.git(root, "rev-parse", "HEAD"))
}

func (f *taskHistoryFixture) add(n int, r ports.Repository, base ports.GitOID, withCheckout bool) (ports.TaskID, string) {
	f.t.Helper()
	id := ports.TaskID(fmt.Sprintf("task-%032x", n))
	b := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: r}
	spec := ports.FrozenSpec{Base: base, Repo: r, Document: json.RawMessage(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)}
	spec.Digest = contract.SHA256(spec.Document)
	row := ports.TaskRecord{Summary: ports.TaskSummary{Task: b}, Spec: spec}
	var path string
	if withCheckout {
		checkout, err := f.services.Queries.Git.Create(f.t.Context(), b, spec)
		historyMust(f.t, err)
		row.Worktree, path = &checkout, checkout.Path
	}
	_, err := f.services.Local.CreateTask(f.t.Context(), ports.TaskCreation{Task: row})
	historyMust(f.t, err)
	return id, path
}

func (f *taskHistoryFixture) run(want ports.ErrorCode, args ...string) json.RawMessage {
	f.t.Helper()
	reply, exit, diagnostic := f.call(args...)
	code := 0
	if want != "" {
		code = envelope.ExitCode(want)
	}
	if exit != code || (want == "" && !reply.OK) || (want != "" && (reply.Error == nil || reply.Error.Code != want)) {
		f.t.Fatalf("%v exit=%d, reply=%+v, stderr=%s", args, exit, reply, diagnostic)
	}
	return reply.Data
}

func (f *taskHistoryFixture) call(args ...string) (envelope.Result, int, string) {
	var out, errOut bytes.Buffer
	opts := Options{Gateway: f.services.Gateway, Host: f.services, Out: &out, Err: &errOut}
	code, handled := RunStandalone(f.t.Context(), opts, args)
	if !handled {
		code = Run(f.t.Context(), opts, args)
	}
	var result envelope.Result
	err := json.Unmarshal(out.Bytes(), &result)
	return result, code, out.String() + errOut.String() + fmt.Sprint(err)
}

func historyDecode[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var result T
	historyMust(t, json.Unmarshal(raw, &result))
	return result
}

func (f *taskHistoryFixture) list(args ...string) []ports.TaskID {
	f.t.Helper()
	rows := historyDecode[struct {
		Tasks []struct {
			ID ports.TaskID `json:"task_id"`
		}
	}](f.t, f.run("", append([]string{"list"}, args...)...))
	var ids []ports.TaskID
	for _, row := range rows.Tasks {
		ids = append(ids, row.ID)
	}
	return ids
}

func (f *taskHistoryFixture) exec(query string, args ...any) {
	f.t.Helper()
	_, err := f.db.ExecContext(f.t.Context(), query, args...)
	historyMust(f.t, err)
}

func (f *taskHistoryFixture) settle(id ports.TaskID, state, outcome string, blocker any) ports.RunID {
	f.t.Helper()
	run := ports.RunID("run-" + strings.TrimPrefix(string(id), "task-"))
	f.exec("INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at) VALUES(?,?,'initial','settled',?,1,2)", run, id, outcome)
	f.exec("UPDATE tasks SET status=?,reason=?,stop_requested=?,active_run_id=?,revision=revision+1 WHERE id=?", state, blocker, state == "stopped", run, id)
	return run
}

func TestTaskHistoryLifecycle(t *testing.T) {
	f := newTaskHistoryFixture(t)
	a, _ := f.add(1, f.repo, f.base, false)
	b, _ := f.add(2, f.repo, f.base, false)
	c, _ := f.add(3, f.repo, f.base, false)
	other, base := f.newRepo("other")
	d, _ := f.add(4, other, base, false)
	f.settle(a, "blocked", "failed", ports.ErrExecutionUnknown)
	before, err := f.services.Local.Task(t.Context(), a)
	historyMust(t, err)
	if len(f.list("--history")) != 0 || len(f.list()) != 4 {
		t.Fatal("old ledger did not read as visible")
	}

	withdraw := []string{"withdraw", string(a), "--reason", "Withdraw stale intent", "--request-id", "withdraw-a"}
	first := f.run("", withdraw...)
	if again := f.run("", withdraw...); !bytes.Equal(first, again) {
		t.Fatal("keyed replay changed its receipt")
	}
	f.run(ports.ErrRequestConflict, "withdraw", string(a), "--reason", "Different reason", "--request-id", "withdraw-a")
	f.run(ports.ErrUsage, "supersede", string(a), "--by", string(a), "--reason", "self link")
	f.run(ports.ErrBindingChanged, "supersede", string(a), "--by", string(d), "--reason", "cross-repository link")

	// Opposite concurrent links cannot both commit.
	var replies [2]envelope.Result
	var wg sync.WaitGroup
	for i, pair := range [][2]ports.TaskID{{b, c}, {c, b}} {
		wg.Go(func() {
			replies[i], _, _ = f.call("supersede", string(pair[0]), "--by", string(pair[1]), "--reason", "Concurrent change")
		})
	}
	wg.Wait()
	if replies[0].OK == replies[1].OK {
		t.Fatalf("concurrent cycle admitted or both failed: %+v", replies)
	}
	loser := replies[0]
	if replies[0].OK {
		loser = replies[1]
	}
	if loser.Error == nil || loser.Error.Code != ports.ErrBindingChanged {
		t.Fatalf("concurrent loser: %+v", loser)
	}
	f.run("", "supersede", string(a), "--by", string(b), "--reason", "Replaced original task")

	f.run("", "archive", string(a), "--reason", "Retain investigation history", "--request-id", "archive-a")
	if got := f.list("--archived", "--limit", "1"); !slices.Equal(got, []ports.TaskID{a}) || slices.Contains(f.list(), a) {
		t.Fatalf("archive did not filter visibility: %v", got)
	}
	status := historyDecode[struct {
		State   ports.TaskState          `json:"status"`
		Reason  ports.ErrorCode          `json:"reason"`
		History ports.TaskHistorySummary `json:"history"`
	}](t, f.run("", "status", string(a)))
	if status.State != "blocked" || status.Reason != ports.ErrExecutionUnknown || !status.History.Archived ||
		status.History.Intent == nil || status.History.Intent.By != b {
		t.Fatalf("archiving changed execution status or lost history: %+v", status)
	}
	f.run("", "trace", string(a))
	page := historyDecode[ports.TaskHistoryPage](t, f.run("", "history", string(a), "--limit", "2"))
	if len(page.Receipts) != 2 || page.NextCursor == nil || page.Receipts[0].Actor != "@local" || page.Receipts[0].Reason != "Retain investigation history" {
		t.Fatalf("bad history page: %+v", page)
	}
	tail := historyDecode[ports.TaskHistoryPage](t, f.run("", "history", string(a), "--cursor", fmt.Sprint(*page.NextCursor)))
	if len(tail.Receipts) != 1 || tail.Receipts[0].Action != ports.HistoryWithdraw {
		t.Fatalf("history page skipped or repeated receipts: %+v", tail)
	}
	f.run("", "archive", string(a), "--restore", "--reason", "Return to active list")
	f.run("", "archive", string(a), "--reason", "Retain investigation history", "--request-id", "archive-a")
	after, err := f.services.Local.Task(t.Context(), a)
	historyMust(t, err)
	if !slices.Contains(f.list(), a) || after.Revision != before.Revision || after.Stop != before.Stop || after.Acceptance != nil {
		t.Fatalf("restore or receipt replay changed execution: before=%+v after=%+v", before.Summary, after.Summary)
	}

	run := f.settle(d, "completed", "completed", nil)
	product := fmt.Sprintf(`{"product_id":"product-%064d","base":%q,"run_id":%q}`, 1, base, run)
	manualSpec := `{"schema_version":1,"worker_contract":{"acceptance":[{"id":"human","kind":"manual","description":"Review the fixture"}]}}`
	f.exec("UPDATE tasks SET product_json=?,spec_json=?,spec_sha256=? WHERE id=?", product, manualSpec, contract.SHA256([]byte(manualSpec)), d)
	f.run("", "archive", string(d), "--reason", "Keep available for review")
	if got := f.list("--pending-acceptance"); !slices.Equal(got, []ports.TaskID{d}) {
		t.Fatalf("archive hid pending acceptance: %v", got)
	}

	f.testParentHistory()
	f.testAuthorizedHistory(a, d)

	// A pre-history schema can record and replay visibility without a
	// migration of the task ledger.
	f.exec("PRAGMA user_version=7")
	f.run("", "archive", string(b), "--reason", "Legacy visibility receipt")
	legacy := historyDecode[ports.TaskHistoryPage](t, f.run("", "history", string(b)))
	if len(legacy.Receipts) == 0 || legacy.Receipts[0].Action != ports.HistoryArchive {
		t.Fatalf("history missing after legacy write: %+v", legacy)
	}
	var version int
	historyMust(t, f.db.QueryRow("PRAGMA user_version").Scan(&version))
	if version != 7 {
		t.Fatalf("history migrated the legacy ledger to %d", version)
	}
}

func (f *taskHistoryFixture) addParent() ports.ParentSnapshot {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "examples", "parent-task.json"))
	historyMust(f.t, err)
	doc := historyDecode[map[string]any](f.t, raw)
	doc["repo"] = f.repo.Root
	raw, err = json.Marshal(doc)
	historyMust(f.t, err)
	def, err := f.codec.NormalizeParent(f.t.Context(), ports.SpecNormalization{
		Source: ports.SpecSource{RawSpec: raw, LocalRepoPath: f.repo.Root}, Repository: f.repo,
	})
	historyMust(f.t, err)
	parent, err := f.services.Parents.CreateParent(f.t.Context(), ports.ParentAdmission{Definition: def, Request: ports.RequestIntent{
		Caller: auth.LocalCaller(), Key: "parent-history-fixture", Digest: contract.SHA256(raw),
	}})
	historyMust(f.t, err)
	return parent
}

func (f *taskHistoryFixture) testParentHistory() {
	f.t.Helper()
	parent := f.addParent()
	child := parent.Children[0].Task.ID
	f.run("", "archive", string(parent.Task.ID), "--reason", "Archive workflow")
	if defaultRows := f.list(); slices.Contains(defaultRows, child) || slices.Contains(defaultRows, parent.Task.ID) {
		f.t.Fatalf("workflow archive visibility: %v", defaultRows)
	}
	if members := f.list("--parent-task-id", string(parent.Task.ID), "--all"); !slices.Contains(members, child) {
		f.t.Fatal("archived workflow member disappeared")
	}
	f.run("", "status", string(child))
	f.run("", "withdraw", string(child), "--reason", "Child intent withdrawn")
	f.run("", "restore", string(parent.Task.ID), "--reason", "Restore group")
	if !slices.Contains(f.list(), child) {
		f.t.Fatal("restoring the parent did not restore inherited visibility")
	}
	f.run("", "retire", string(child))
}

func (f *taskHistoryFixture) testAuthorizedHistory(allowed, denied ports.TaskID) {
	f.t.Helper()
	principal := auth.Principal{Name: "reader", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true},
		Repos: map[ports.RepoAlias]bool{"demo": true}}
	ctx := auth.WithPrincipal(f.t.Context(), principal)
	f.services.Queries.Auth = host.LocalTrust{Rows: f.services.Local, Parents: f.services.Parents, Repos: map[ports.RepoAlias]ports.Repository{"demo": f.repo}}
	caller := auth.NetworkCaller(principal, ports.OriginREST, ports.LocalAuthority)
	if _, err := f.services.Queries.TaskHistory(ctx, caller, denied, ports.InputPage{}); contract.PublicError(err).Code != ports.ErrNotFound {
		f.t.Fatalf("unauthorized history read: %v", err)
	}
	page, err := f.services.Queries.TaskHistory(ctx, caller, allowed, ports.InputPage{})
	historyMust(f.t, err)
	if len(page.Receipts) == 0 || page.Receipts[0].Reason != "" {
		f.t.Fatalf("public history leaked reason or no visible receipt: %+v", page)
	}
	if _, err := host.OpenTaskHistory(ctx, host.LayoutFromEnv(), caller, false); contract.PublicError(err).Code != ports.ErrForbidden {
		f.t.Fatalf("network caller opened history write entry point: %v", err)
	}
}

func TestTaskHistorySafeRetirement(t *testing.T) {
	f := newTaskHistoryFixture(t)
	id, checkout := f.add(1, f.repo, f.base, true)
	unknown, unknownPath := f.add(2, f.repo, f.base, true)
	live, livePath := f.add(3, f.repo, f.base, true)
	f.settle(id, "stopped", "stopped", nil)
	f.settle(unknown, "stopped", "unknown", nil)
	f.exec("UPDATE tasks SET status='running' WHERE id=?", live)
	preview := func(task ports.TaskID) ports.TaskRetirementItem {
		t.Helper()
		res := historyDecode[ports.TaskRetirementPage](t, f.run("", "retire", string(task)))
		if len(res.Items) != 1 {
			t.Fatalf("unexpected preview: %+v", res)
		}
		return res.Items[0]
	}
	assertKept := func(task ports.TaskID, path string) {
		t.Helper()
		if p := preview(task); p.Action != "keep" || p.Token != "" || p.Reason == "" {
			t.Fatalf("unsafe checkout got an authorization: %+v", p)
		}
		_, err := os.Stat(path)
		historyMust(t, err)
	}
	assertKept(unknown, unknownPath)
	assertKept(live, livePath)

	p := preview(id)
	if p.Action != "remove" || !contract.ValidSHA(p.Token) {
		t.Fatalf("clean merged checkout did not preview removal: %+v", p)
	}
	f.run(ports.ErrUsage, "prune", "--dry-run", "--confirm", string(p.Token))
	prune := historyDecode[ports.TaskRetirementPage](t, f.run("", "prune", "--dry-run"))
	if len(prune.Items) != 3 || slices.ContainsFunc(prune.Items, func(item ports.TaskRetirementItem) bool { return item.Token != "" }) {
		t.Fatalf("prune was not a bounded preview: %+v", prune)
	}
	_, err := os.Stat(checkout)
	historyMust(t, err)
	var count int
	historyMust(t, f.db.QueryRow("SELECT count(*) FROM events WHERE kind LIKE 'worktree_removal_%'").Scan(&count))
	if count != 0 {
		t.Fatalf("preview wrote %d removal events", count)
	}
	dirty := filepath.Join(checkout, "untracked.txt")
	historyMust(t, os.WriteFile(dirty, []byte("unique bytes"), 0600))
	assertKept(id, checkout)
	f.run(ports.ErrCleanupBlocked, "retire", string(id), "--confirm", string(p.Token))
	historyMust(t, os.Remove(dirty))
	f.git(checkout, "commit", "--allow-empty", "-m", "unique commit")
	assertKept(id, checkout)
	f.git(f.repo.Root, "merge", "--ff-only", "ato/"+string(id))
	f.run(ports.ErrBindingChanged, "retire", string(id), "--confirm", string(p.Token))

	// A live user of a clean checkout is detected by the actual platform probe.
	proc := exec.Command("/bin/sleep", "30")
	proc.Dir = checkout
	historyMust(t, proc.Start())
	t.Cleanup(func() {
		if proc.ProcessState == nil {
			_ = proc.Process.Kill()
			_ = proc.Wait()
		}
	})
	if preview(id).Reason != "checkout_has_live_users" {
		t.Fatal("retire preview failed to detect a checkout user")
	}
	historyMust(t, proc.Process.Kill())
	_ = proc.Wait()

	p = preview(id)
	if p.Token == "" {
		t.Fatalf("fresh preview: %+v", p)
	}
	f.run(ports.ErrBindingChanged, "retire", string(id), "--confirm", string(p.Token), "--reason", "different operator reason")
	f.exec(`CREATE TRIGGER fail_retirement_prepare BEFORE INSERT ON events WHEN NEW.kind='worktree_removal_prepared'
		BEGIN SELECT RAISE(ABORT,'synthetic prepare fault'); END`)
	f.run(ports.ErrStateCorrupt, "retire", string(id), "--confirm", string(p.Token))
	_, err = os.Stat(checkout)
	historyMust(t, err)
	f.exec("DROP TRIGGER fail_retirement_prepare")
	f.git(f.repo.Root, "commit", "--allow-empty", "-m", "advance integration head")
	f.run(ports.ErrBindingChanged, "retire", string(id), "--confirm", string(p.Token))
	p = preview(id)
	if p.Token == "" {
		t.Fatalf("an interrupted retirement prevented a fresh review: %+v", p)
	}

	f.exec(`CREATE TRIGGER fail_retirement_receipt BEFORE INSERT ON events WHEN NEW.kind='worktree_removed'
		BEGIN SELECT RAISE(ABORT,'synthetic receipt fault'); END`)
	f.run(ports.ErrStateCorrupt, "retire", string(id), "--confirm", string(p.Token))
	if _, err := os.Stat(checkout); !os.IsNotExist(err) {
		t.Fatalf("fixture failed after filesystem removal: %v", err)
	}
	f.exec("DROP TRIGGER fail_retirement_receipt")
	if pending := preview(id); pending.Action != "finish_removal_receipt" || pending.Token != p.Token {
		t.Fatalf("lost receipt could not be recovered: %+v", pending)
	}
	output := f.run("", "retire", string(id), "--confirm", string(p.Token))
	retired := historyDecode[ports.TaskRetirementPage](t, output).Items[0]
	if retired.Action != "removed" || retired.Audit == nil || retired.Audit.Actor != "@local" || retired.Audit.Action != ports.HistoryRetire {
		t.Fatalf("retirement lost audit receipt: %+v", retired)
	}
	if _, err = os.Stat(checkout); !os.IsNotExist(err) {
		t.Fatalf("checkout remains after retirement: %v", err)
	}
	replayed := historyDecode[ports.TaskRetirementPage](t, f.run("", "retire", string(id), "--confirm", string(p.Token))).Items[0]
	if replayed.Action != "already_removed" || replayed.Audit == nil || replayed.Audit.ID != retired.Audit.ID {
		t.Fatalf("confirmation did not replay: %+v", replayed)
	}
	f.run("", "status", string(id))
	f.run("", "trace", string(id))
	trace := f.services.Gateway.Call(t.Context(), auth.LocalCaller(), ports.OpTrace, map[string]any{"task_id": string(id)})
	if !trace.OK || !bytes.Contains(trace.Data, []byte(ports.WorktreeRemovalPreparedEvent)) ||
		bytes.Contains(trace.Data, []byte(checkout)) || bytes.Contains(trace.Data, []byte(p.Token)) ||
		bytes.Contains(trace.Data, []byte("operator retirement")) {
		t.Fatalf("public trace lost its event reference or published private removal details: %s", trace.Data)
	}
	if !slices.Contains(f.list(), id) {
		t.Fatal("resource retirement changed normal list visibility")
	}

	f.testParentRetirement()
}

func (f *taskHistoryFixture) testParentRetirement() {
	f.t.Helper()
	parent := f.addParent()
	child := parent.Children[0]
	var spec ports.FrozenSpec
	for _, def := range parent.Definition.Children {
		if def.Name == child.Task.ChildName {
			spec = def.Spec
		}
	}
	wt, err := f.services.Queries.Git.Create(f.t.Context(), child.Task, spec)
	historyMust(f.t, err)
	_, err = f.services.Local.CreateTask(f.t.Context(), ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: child.Task}, Worktree: &wt, Spec: spec,
		Origin: ports.SubmissionOrigin{Kind: "child_task"},
	}})
	historyMust(f.t, err)
	run := f.settle(child.Task.ID, "completed", "completed", nil)
	f.exec("UPDATE runs SET kind=? WHERE id=?", ports.RunHostGit, run)
	p, err := f.services.Queries.Git.Snapshot(f.t.Context(), wt)
	historyMust(f.t, err)
	tree := f.git(wt.Path, "rev-parse", "HEAD^{tree}")
	product := fmt.Sprintf(`{"product_id":%q,"base":%q,"run_id":%q,"commit":%q,"tree":%q}`, p.ID, spec.Base, run, spec.Base, tree)
	f.exec("UPDATE tasks SET product_json=? WHERE id=?", product, child.Task.ID)

	// Supply a settled host-only execution and a completed parent checkpoint.
	state := historyDecode[map[string]any](f.t, parent.Document)
	nodes := state["nodes"].(map[string]any)
	for _, n := range nodes {
		n.(map[string]any)["state"] = "passed"
	}
	nodes[child.Task.ChildName].(map[string]any)["run_id"] = run
	state["status"] = "completed"
	raw, err := json.Marshal(state)
	historyMust(f.t, err)
	db, err := sql.Open("sqlite", sqlite.ParentPath(host.LayoutFromEnv().TasksDB))
	historyMust(f.t, err)
	defer db.Close()
	_, err = db.ExecContext(f.t.Context(), "UPDATE workflows SET status='completed',state_json=? WHERE id=?", string(raw), parent.Task.ID)
	historyMust(f.t, err)
	result := historyDecode[ports.TaskRetirementPage](f.t, f.run("", "retire", string(child.Task.ID)))
	if len(result.Items) != 1 || !contract.ValidSHA(result.Items[0].Token) {
		f.t.Fatalf("terminal member preview: %+v", result)
	}
	token := result.Items[0].Token
	args := []string{"retire", string(child.Task.ID), "--confirm", string(token)}
	removed := historyDecode[ports.TaskRetirementPage](f.t, f.run("", args...)).Items[0]
	if removed.Action != "removed" || removed.Audit == nil || removed.Audit.Task != child.Task.ID {
		f.t.Fatalf("member removal receipt: %+v", removed)
	}
	replay := historyDecode[ports.TaskRetirementPage](f.t, f.run("", args...)).Items[0]
	if replay.Audit == nil || replay.Audit.ID != removed.Audit.ID {
		f.t.Fatalf("member retirement replay: %+v", replay)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		f.t.Fatalf("member checkout remains: %v", err)
	}
}
