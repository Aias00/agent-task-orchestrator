package parent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

const repairTestSession = "8b30d075-d02c-42c9-a355-2ef6ce607146"

type repairFixture struct {
	store   *sqlite.Parents
	path    string
	engine  *Engine
	backend *repairBackend
	exec    *repairExec
	parent  ports.TaskID
	git     *gitops.Repository
}

type repairBackend struct {
	ports.ChildBackend
	t        *testing.T
	products map[string]ports.DependencyProduct
	launches int
}

func (b *repairBackend) QueryChild(_ context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	name := ex.Child.Task.ChildName
	p, ok := b.products[name]
	if !ok {
		return ports.ChildReport{State: "absent"}, nil
	}
	now := time.Now()
	binding := ports.RunBinding{Task: ex.Child.Task, RunID: p.RunID, Attempt: 1}
	return ports.ChildReport{State: "verified", Run: &ports.RunRecord{Binding: binding, State: ports.RunSettled, FinishedAt: &now},
		Product: &ports.Product{ID: p.ProductID, Run: binding, Base: ex.Frozen.Base, Tree: &p.Tree}}, nil
}

func (b *repairBackend) ExportChild(_ context.Context, ex ports.ChildExecution) (ports.DependencyProduct, error) {
	return b.products[ex.Child.Task.ChildName], nil
}

func (b *repairBackend) SyncChildInputs(context.Context, ports.ChildExecution) error { return nil }

func (b *repairBackend) LaunchChild(ctx context.Context, ex ports.ChildExecution, _ ports.RunKind) (ports.RunID, error) {
	b.launches++
	if ex.Child.Task.ChildName != Final || ex.Manifest.Resolution == nil {
		b.t.Fatalf("unexpected worker launch: %v", ex.Child)
	}
	tree := *ex.Manifest.InputTree
	run := ports.RunID("run-" + strings.Repeat("d", 32))
	b.products[Final] = ports.DependencyProduct{ChildName: Final, TaskID: ex.Child.Task.ID, RunID: run,
		ProductID: ports.ProductID("product-" + strings.Repeat("e", 64)), Commit: ex.Manifest.Base, Tree: tree}
	return run, nil
}

type repairExec struct {
	ports.Exec
	t      *testing.T
	reply  string
	calls  int
	checks int
	hook   func()
}

func (x *repairExec) Run(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	x.t.Helper()
	if strings.Contains(strings.Join(req.Env, " "), "CODEX_HOME") {
		x.t.Fatalf("repair lacked a dedicated sandbox: %v", req.Argv)
	}
	if req.Role == ports.ProcessWorker {
		if req.Argv[0] != repairSeatbelt {
			x.t.Fatalf("external worker lacked a dedicated sandbox: %v", req.Argv)
		}
		x.calls++
		var data struct {
			Key   string                         `json:"request_key"`
			Files map[string]gitops.ConflictFile `json:"files"`
		}
		mustRepair(x.t, json.Unmarshal(req.Stdin, &data))
		if p := data.Files["collision.txt"]; len(data.Files) != 1 || p.Base != "base\n" || p.Ours != "left\n" ||
			p.Theirs != "right\n" || !strings.HasPrefix(data.Key, "parent-conflict:") {
			x.t.Fatalf("unexpected repair material: %s", req.Stdin)
		}
		if x.hook != nil {
			x.hook()
		}
		zero := 0
		return ports.ProcessResult{ExitCode: &zero, Cleanup: ports.ProcessExited, Stdout: []byte(x.reply)}, nil
	}
	x.checks++
	if req.Argv[0] != "/usr/bin/grep" {
		x.t.Fatalf("unexpected check command: %v", req.Argv)
	}
	return (&platform.Executor{}).Run(ctx, req, hooks)
}

func mustRepair(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixtureGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("/usr/bin/git", append([]string{"-C", root, "-c", "user.name=fixture", "-c", "user.email=fixture@local"}, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s (%v)", args, raw, err)
	}
	return strings.TrimSpace(string(raw))
}

func repairSetup(t *testing.T, reply string, compatible bool) *repairFixture {
	t.Helper()
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	mustRepair(t, err)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	for _, name := range []string{"ATO_CONFLICT_REPAIR_PARENTS", "ATO_CONFLICT_REPAIR_WORKER"} {
		t.Setenv(name, "")
		mustRepair(t, os.Unsetenv(name))
	}
	repo := ports.Repository{Alias: "demo", Root: filepath.Join(root, "repo"), Key: ports.RepoKey(filepath.Join(root, "repo", ".git"))}
	mustRepair(t, os.Mkdir(repo.Root, 0700))
	fixtureGit(t, repo.Root, "init", "--initial-branch=main")
	baseText, left, right := "base\n", "left\n", "right\n"
	if compatible {
		baseText, left, right = "old-left\nold-right\n", "left\nold-right\n", "old-left\nright\n"
	}
	mustRepair(t, os.WriteFile(filepath.Join(repo.Root, "collision.txt"), []byte(baseText), 0600))
	fixtureGit(t, repo.Root, "add", "collision.txt")
	fixtureGit(t, repo.Root, "commit", "-m", "base")
	base := ports.GitOID(fixtureGit(t, repo.Root, "rev-parse", "HEAD"))
	products := make(map[string]ports.DependencyProduct)
	for i, branch := range []string{"left", "right"} {
		fixtureGit(t, repo.Root, "switch", "-c", branch, string(base))
		mustRepair(t, os.WriteFile(filepath.Join(repo.Root, "collision.txt"), []byte([]string{left, right}[i]), 0600))
		mustRepair(t, os.WriteFile(filepath.Join(repo.Root, branch+".txt"), []byte(branch+"\n"), 0600))
		fixtureGit(t, repo.Root, "add", "--all")
		fixtureGit(t, repo.Root, "commit", "-m", branch)
		name := string(rune('a' + i))
		products[name] = ports.DependencyProduct{ChildName: name,
			Commit: ports.GitOID(fixtureGit(t, repo.Root, "rev-parse", "HEAD")),
			Tree:   ports.GitOID(fixtureGit(t, repo.Root, "rev-parse", "HEAD^{tree}")),
			RunID:  ports.RunID("run-" + strings.Repeat(name, 32)), ProductID: ports.ProductID("product-" + strings.Repeat(name, 64))}
	}
	fixtureGit(t, repo.Root, "switch", "main")
	check := func(side string) map[string]any {
		cmd := []string{"/usr/bin/true"}
		if side != "" {
			cmd = []string{"/usr/bin/grep", "-Fqx", "-e", side, "--", "collision.txt"}
		}
		return map[string]any{"objective": "Fixture repair " + side, "scope": "Fixture repository", "authorization": "Fixture only",
			"acceptance": []any{map[string]any{"id": "check", "kind": "command", "description": "Check fixture", "checks": [][]string{cmd}}}}
	}
	raw, err := contract.Encode(map[string]any{"schema_version": 1, "repo": "demo", "base_ref": base, "max_parallel": 2,
		"worker_contract": check(""), "children": []any{
			map[string]any{"child_key": "a", "depends_on": []string{}, "worker_contract": check("left")},
			map[string]any{"child_key": "b", "depends_on": []string{}, "worker_contract": check("right")},
		}})
	mustRepair(t, err)
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(root, "ato")}
	def, err := codec.NormalizeParent(ctx, ports.SpecNormalization{Source: ports.SpecSource{RawSpec: raw, RepoAlias: "demo"}, Repository: repo})
	mustRepair(t, err)
	path := filepath.Join(root, "tasks.db")
	mustRepair(t, sqlite.InitializeLocal(ctx, path))
	mustRepair(t, sqlite.InitializeParents(ctx, path))
	store, err := sqlite.OpenParents(ctx, path, codec, false)
	mustRepair(t, err)
	t.Cleanup(func() { _ = store.Close() })
	session := repairTestSession
	parent, err := store.CreateParent(ctx, ports.ParentAdmission{Definition: def,
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Key: "repair", Digest: "fixture", Operation: ports.OpSubmit},
		Origin:  ports.SubmissionOrigin{Kind: "codex", SessionID: &session}})
	mustRepair(t, err)
	c, err := load(parent, nil)
	mustRepair(t, err)
	for _, ch := range parent.Children {
		name := ch.Task.ChildName
		a := products[name]
		a.TaskID = ch.Task.ID
		products[name] = a
		c.set(name, "passed", "")
		mustRepair(t, c.nodes[name].Set("run_id", a.RunID))
		mustRepair(t, c.nodes[name].Set("artifact", dependencyDocument(a)))
		mustRepair(t, c.nodes[name].Set("manifest", map[string]any{"base_commit": base, "initial_base": base}))
	}
	mustRepair(t, c.save(ctx, store, false))
	git := &gitops.Repository{WorktreesDir: filepath.Join(root, "worktrees")}
	f := &repairFixture{store: store, path: path, parent: parent.Task.ID, git: git,
		backend: &repairBackend{t: t, products: products}}
	if reply != "" {
		t.Setenv("ATO_CONFLICT_REPAIR_PARENTS", string(parent.Task.ID))
		f.exec = &repairExec{t: t, reply: reply}
	}
	f.restart(store)
	mustRepair(t, f.engine.TickLocal(ctx, f.parent))
	if got := f.snapshot(t); got.Final.State != "integration_conflict" || got.Final.RunID != nil {
		t.Fatalf("expected unresolved pre-run final, got %+v", got.Final)
	}
	active, err := store.ActiveParents(ctx, nil, 20)
	mustRepair(t, err)
	if !slices.Contains(active, f.parent) {
		t.Fatal("blocked workflow was skipped by the local driver")
	}
	pending, err := (record.ParentOutbox{Store: store}).Pending(ctx)
	mustRepair(t, err)
	if len(pending) != 0 {
		t.Fatalf("conflict with a handler notified: %v", pending)
	}
	return f
}

func (f *repairFixture) restart(authority LocalAuthority) {
	f.engine = NewLocalEngine(authority, LocalBackend{}, f.git, nil)
	f.engine.Backend = f.backend
	if f.exec != nil {
		f.engine.repair.worker = func(string) string { return "/usr/bin/true" }
		f.engine.repair.exec = f.exec
	}
}

func (f *repairFixture) snapshot(t *testing.T) ports.ParentSnapshot {
	t.Helper()
	p, err := f.store.Parent(t.Context(), f.parent)
	mustRepair(t, err)
	return p
}

func (f *repairFixture) integrationPath(t *testing.T) string {
	t.Helper()
	fields, err := record.Decode[record.Object](string(f.snapshot(t).Final.Manifest.Document))
	mustRepair(t, err)
	return record.Get[string](record.Get[record.Object](fields, "integration"), "worktree_path")
}

func TestLocalConflictRepairDefaultDriver(t *testing.T) {
	f := repairSetup(t, "", true)
	fields, err := record.Decode[record.Object](string(f.snapshot(t).Final.Manifest.Document))
	mustRepair(t, err)
	if category := record.Get[string](record.Get[record.Object](fields, "conflict"), "category"); category != "text_merge_conflict" {
		t.Fatalf("missing machine-readable integration conflict category: %q", category)
	}
	if _, present := os.LookupEnv("ATO_CONFLICT_REPAIR_PARENTS"); present {
		t.Fatal("unexpected parent allowlist")
	}
	if _, present := os.LookupEnv("ATO_CONFLICT_REPAIR_WORKER"); present {
		t.Fatal("unexpected worker override")
	}
	wt := f.integrationPath(t)
	if fixtureGit(t, wt, "ls-files", "-u") == "" {
		t.Fatal("fixture did not exercise a Git conflict")
	}
	before, incoming := fixtureGit(t, wt, "rev-parse", "HEAD"), fixtureGit(t, wt, "rev-parse", "MERGE_HEAD")
	for range 3 {
		mustRepair(t, f.engine.TickLocal(t.Context(), f.parent))
	}
	p := f.snapshot(t)
	r := p.Final.ConflictRepair
	if p.Status != "completed" || f.backend.launches != 1 || r == nil || r.State != "resolved" ||
		r.Program != builtinRepair || r.Checks == "" || p.Final.Manifest.Resolution == nil || *p.Final.Manifest.Resolution != r.Commit {
		t.Fatalf("default driver did not check, resolve and continue: %s %+v launches=%d", p.Status, r, f.backend.launches)
	}
	if got := fixtureGit(t, wt, "show", "-s", "--format=%P", string(r.Commit)); got != before+" "+incoming {
		t.Fatalf("merge parents = %s", got)
	}
	data, err := os.ReadFile(filepath.Join(wt, "collision.txt"))
	mustRepair(t, err)
	if string(data) != "left\nright\n" {
		t.Fatalf("merge content = %q", data)
	}
}

func TestActionableNoticeEvidenceConflictReason(t *testing.T) {
	f := repairSetup(t, "", false)
	ctx := t.Context()
	mustRepair(t, f.engine.TickLocal(ctx, f.parent))
	queue := record.ParentOutbox{Store: f.store}
	pending, err := queue.Pending(ctx)
	mustRepair(t, err)
	if len(pending) != 1 {
		t.Fatalf("missing conflict notice: %+v", pending)
	}
	claim, err := queue.Claim(ctx, pending[0])
	mustRepair(t, err)
	if claim == nil {
		t.Fatal("unclaimed conflict")
	}
	intent, err := queue.Begin(ctx, *claim, nil)
	mustRepair(t, err)
	if intent == nil || !strings.Contains(intent.Notice.Body, "REPAIR_AMBIGUOUS") || !strings.Contains(intent.Notice.Body, "歧义") ||
		strings.Contains(intent.Notice.Body, "collision.txt") || strings.Contains(intent.Notice.Body, repairTestSession) {
		t.Fatalf("unbound repair reason: %+v", intent)
	}
}

func TestLocalConflictRepairDefaultExceptions(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"ambiguous", "REPAIR_AMBIGUOUS"},
		{"unavailable", "REPAIR_WORKER_UNAVAILABLE"},
		{"excluded", "REPAIR_NOT_AUTHORIZED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := repairSetup(t, "", tc.name != "ambiguous")
			switch tc.name {
			case "unavailable":
				t.Setenv("ATO_CONFLICT_REPAIR_WORKER", "grep")
			case "excluded":
				t.Setenv("ATO_CONFLICT_REPAIR_PARENTS", "")
			}
			wt := f.integrationPath(t)
			mustRepair(t, f.engine.TickLocal(ctx, f.parent))
			if tc.name == "unavailable" {
				mustRepair(t, os.Unsetenv("ATO_CONFLICT_REPAIR_WORKER"))
			}
			active, err := f.store.ActiveParents(ctx, nil, 20)
			mustRepair(t, err)
			if slices.Contains(active, f.parent) {
				t.Fatal("driver would repeat a settled attempt")
			}
			mustRepair(t, f.engine.TickLocal(ctx, f.parent))
			r := f.snapshot(t).Final.ConflictRepair
			pending, err := (record.ParentOutbox{Store: f.store}).Pending(ctx)
			mustRepair(t, err)
			if r == nil || r.Reason != ports.ErrorCode(tc.reason) || fixtureGit(t, wt, "ls-files", "-u") == "" ||
				f.backend.launches != 0 || len(pending) != 1 || !strings.Contains(pending[0].Body, tc.reason) ||
				pending[0].Target == nil || *pending[0].Target != repairTestSession {
				t.Fatalf("conflict was not retained and escalated once: %+v %v", r, pending)
			}
		})
	}
}

func TestLocalConflictRepairLegacyBlockedReentersDefault(t *testing.T) {
	for _, reason := range []ports.ErrorCode{"REPAIR_NOT_AUTHORIZED", "REPAIR_WORKER_UNAVAILABLE"} {
		t.Run(string(reason), func(t *testing.T) {
			ctx := t.Context()
			f := repairSetup(t, "", true)
			t.Setenv("ATO_CONFLICT_REPAIR_PARENTS", "")
			mustRepair(t, f.engine.TickLocal(ctx, f.parent))
			old, err := load(f.snapshot(t), nil)
			mustRepair(t, err)
			legacy := record.CurrentConflictRepair(f.parent, old.snapshot.Final, old.nodes[Final])
			legacy.Reason, legacy.SelectionVersion = reason, 0
			old.setRepair(Final, legacy)
			mustRepair(t, old.save(ctx, f.store, false))
			mustRepair(t, os.Unsetenv("ATO_CONFLICT_REPAIR_PARENTS"))
			active, err := f.store.ActiveParents(ctx, nil, 20)
			mustRepair(t, err)
			if !slices.Contains(active, f.parent) {
				t.Fatal("legacy conflict was skipped")
			}
			f.restart(f.store)
			mustRepair(t, f.engine.TickLocal(ctx, f.parent))
			current, err := load(f.snapshot(t), nil)
			mustRepair(t, err)
			r := record.Get[map[string]record.ConflictRepair](current.nodes[Final], "conflict_repairs")[legacy.Key]
			if r.State != "resolved" || r.Program != builtinRepair || r.Previous == nil || *r.Previous != legacy {
				t.Fatalf("legacy receipt was not carried into the new attempt: %+v", r)
			}
		})
	}
}

func TestConfiguredConflictRepairExecutableTakesPrecedence(t *testing.T) {
	if !repairSeatbeltAvailable() {
		return
	}
	repo, worktrees := t.TempDir(), t.TempDir()
	t.Setenv("ATO_CONFLICT_REPAIR_WORKER", "/usr/bin/true")
	want, err := filepath.EvalSymlinks("/usr/bin/true")
	mustRepair(t, err)
	if program := selectRepairWorker(repo, worktrees); program != want {
		t.Fatalf("explicit program was ignored: %q", program)
	}
	program := filepath.Join(worktrees, "worker")
	mustRepair(t, os.WriteFile(program, []byte("#!/bin/sh\n"), 0700))
	t.Setenv("ATO_CONFLICT_REPAIR_WORKER", program)
	if got := selectRepairWorker(repo, worktrees); got != "" {
		t.Fatalf("untrusted program selected: %q", got)
	}
}

var errRepairCrash = errors.New("fixture interrupted before journal commit")

type repairCrash struct {
	*sqlite.Parents
	beforeApply bool
}

func (s repairCrash) ApplyLocalConflict(ctx context.Context, before ports.ParentSnapshot, effect func() (ports.ParentSnapshot, error)) error {
	if s.beforeApply {
		return errRepairCrash
	}
	return s.Parents.ApplyLocalConflict(ctx, before, func() (ports.ParentSnapshot, error) {
		after, err := effect()
		if err == nil {
			err = errRepairCrash
		}
		return after, err
	})
}

func TestLocalConflictRepairReadyCandidateCannotCrossOwner(t *testing.T) {
	f := repairSetup(t, "", true)
	ctx := t.Context()
	wt := f.integrationPath(t)
	before := fixtureGit(t, wt, "rev-parse", "HEAD")
	f.restart(repairCrash{Parents: f.store, beforeApply: true})
	if err := f.engine.TickLocal(ctx, f.parent); !errors.Is(err, errRepairCrash) {
		t.Fatalf("fixture did not interrupt before publication: %v", err)
	}
	if r := f.snapshot(t).Final.ConflictRepair; r == nil || r.State != "ready" || r.Program != builtinRepair {
		t.Fatalf("no verified candidate: %+v", r)
	}
	db, err := sql.Open("sqlite", sqlite.ParentPath(f.path))
	mustRepair(t, err)
	defer db.Close()
	_, err = db.ExecContext(ctx, "UPDATE workflows SET owner='new-owner' WHERE id=?", f.parent)
	mustRepair(t, err)
	f.restart(f.store)
	mustRepair(t, f.engine.TickLocal(ctx, f.parent))
	p := f.snapshot(t)
	r := p.Final.ConflictRepair
	pending, err := (record.ParentOutbox{Store: f.store}).Pending(ctx)
	mustRepair(t, err)
	if p.Final.State != "integration_conflict" || r == nil || r.Reason != "REPAIR_STALE" || f.backend.launches != 0 ||
		len(pending) != 0 || fixtureGit(t, wt, "rev-parse", "HEAD") != before {
		t.Fatalf("candidate crossed owner: %+v %v", r, pending)
	}
}

func TestLocalConflictRepairReplaysReadyCandidateAndContinues(t *testing.T) {
	f := repairSetup(t, `{"status":"resolved","files":{"collision.txt":"left\nright\n"}}`, false)
	custom, err := filepath.EvalSymlinks(t.TempDir())
	mustRepair(t, err)
	var target gitops.WorktreeStorage
	f.git.LocalStorage = &gitops.LocalWorktreeStorage{StateRoot: filepath.Dir(f.path), Current: func() (gitops.WorktreeStorage, error) {
		return target, nil
	}}
	custom = filepath.Join(custom, "storage")
	target, err = f.git.LocalStorage.Initialize(custom)
	mustRepair(t, err)
	f.restart(repairCrash{Parents: f.store})
	err = f.engine.TickLocal(t.Context(), f.parent)
	if !errors.Is(err, errRepairCrash) {
		t.Fatalf("did not interrupt after publishing candidate: %v", err)
	}
	p := f.snapshot(t)
	c, err := load(p, nil)
	mustRepair(t, err)
	receipt := record.CurrentConflictRepair(f.parent, p.Final, c.nodes[Final])
	if receipt.State != "ready" || receipt.Commit == "" || receipt.Checks == "" || f.exec.checks != 2 {
		t.Fatalf("missing host acceptance: %+v (%d checks)", receipt, f.exec.checks)
	}
	fields, err := record.Decode[record.Object](string(p.Final.Manifest.Document))
	mustRepair(t, err)
	wt := record.Get[string](record.Get[record.Object](fields, "integration"), "worktree_path")
	if heads := strings.Fields(fixtureGit(t, wt, "show", "-s", "--format=%P", string(receipt.Commit))); len(heads) != 2 ||
		!slices.Contains(heads, string(f.backend.products["b"].Commit)) {
		t.Fatalf("lost incoming history: %v", heads)
	}
	for path, want := range map[string]string{"collision.txt": "left\nright\n", "left.txt": "left\n", "right.txt": "right\n"} {
		data, err := os.ReadFile(filepath.Join(wt, path))
		mustRepair(t, err)
		if string(data) != want {
			t.Fatalf("%s = %q", path, data)
		}
	}
	target = gitops.WorktreeStorage{}
	proofID := record.StableTaskID(f.parent, "repair/"+receipt.Key)
	proof, err := f.git.ExpectedWorktree(ports.TaskBinding{ID: proofID, Repository: p.Definition.Spec.Repo}, p.Definition.Spec.Base)
	mustRepair(t, err)
	if filepath.Dir(proof.Path) != filepath.Join(custom, "worktrees") || filepath.Dir(wt) != f.git.WorktreesDir {
		t.Fatalf("repair or integration changed placement: proof %s, integration %s", proof.Path, wt)
	}
	f.restart(f.store)
	for i := 0; i < 3; i++ {
		mustRepair(t, f.engine.TickLocal(t.Context(), f.parent))
	}
	if got := f.snapshot(t); got.Status != "completed" || got.Final.Manifest.Resolution == nil ||
		*got.Final.Manifest.Resolution != receipt.Commit || f.exec.calls != 1 || f.backend.launches != 1 {
		t.Fatalf("did not continue same final node: %s %v, repairs=%d, launches=%d", got.Status, got.Final, f.exec.calls, f.backend.launches)
	}
}

func TestLocalConflictRepairEscalationAndStop(t *testing.T) {
	for _, tc := range []struct{ name, reply, reason string }{
		{"ambiguous", `{"status":"needs_input"}`, "REPAIR_AMBIGUOUS"},
		{"check failure", `{"status":"resolved","files":{"collision.txt":"left\n"}}`, "REPAIR_CHECKS_FAILED"},
		{"stop", `{"status":"resolved","files":{"collision.txt":"left\nright\n"}}`, ""},
		{"stale checkout", `{"status":"resolved","files":{"collision.txt":"left\nright\n"}}`, "REPAIR_STALE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := repairSetup(t, tc.reply, false)
			if tc.name == "stop" {
				f.exec.hook = func() {
					if err := f.engine.TickLocal(t.Context(), f.parent); code(err) != ports.ErrBusy {
						t.Fatalf("parallel driver acquired repair lease: %v", err)
					}
					mustRepair(t, f.engine.RequestStop(t.Context(), f.parent))
				}
			}
			if tc.name == "stale checkout" {
				integration := record.Get[record.Object](record.Object{"manifest": f.snapshot(t).Final.Manifest.Document}, "manifest")
				wt := record.Get[string](record.Get[record.Object](integration, "integration"), "worktree_path")
				f.exec.hook = func() {
					mustRepair(t, os.WriteFile(filepath.Join(wt, "collision.txt"), []byte("human edit\n"), 0600))
				}
			}
			err := f.engine.TickLocal(t.Context(), f.parent)
			if tc.name != "stop" || code(err) != ports.ErrBusy {
				mustRepair(t, err)
			}
			f.restart(f.store)
			mustRepair(t, f.engine.TickLocal(t.Context(), f.parent))
			box := record.ParentOutbox{Store: f.store}
			pending, err := box.Pending(t.Context())
			mustRepair(t, err)
			if tc.name == "stop" {
				if f.snapshot(t).Status != "stopped" || len(pending) != 0 || f.backend.launches != 0 {
					t.Fatalf("STOP crossed pending repair: %v", pending)
				}
				return
			}
			if len(pending) != 1 || !strings.Contains(pending[0].Body, tc.reason) || pending[0].Target == nil ||
				*pending[0].Target != repairTestSession || f.exec.calls != 1 || f.backend.launches != 0 {
				t.Fatalf("expected one attempt and escalated conflict: %v", pending)
			}
			claim, err := box.Claim(t.Context(), pending[0])
			mustRepair(t, err)
			if claim == nil {
				t.Fatal("conflict notification did not claim")
			}
			attempt, err := box.Begin(t.Context(), *claim, nil)
			mustRepair(t, err)
			if attempt == nil || attempt.Notice.State != ports.NoticeUnknown {
				t.Fatalf("missing durable delivery intent: %v", attempt)
			}
			mustRepair(t, f.engine.TickLocal(t.Context(), f.parent))
			pending, err = box.Pending(t.Context())
			mustRepair(t, err)
			if len(pending) != 0 {
				t.Fatalf("ambiguous send became retryable: %v", pending)
			}
		})
	}
}
