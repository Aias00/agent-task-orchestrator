package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testfixture/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"golang.org/x/sys/unix"
)

const archiveTaskID ports.TaskID = "task-00000000000000000000000000000031"
const archiveRunID ports.RunID = "run-00000000000000000000000000000031"

func archiveGit(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %q: %v: %s", args, err, stderr.Bytes())
	}
	return raw
}

func archiveDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, db.Close()) })
	return db
}

func archiveSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query, args...)
	requireNoError(t, err)
}

func archiveCLI(t *testing.T, f runtimeCLI, code ports.ErrorCode, args ...string) ports.ArchiveReceipt {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), f.bin, append([]string{"--ato-cli-fixture", "project", "archive"}, args...)...)
	cmd.Dir = f.root
	raw, err := cmd.Output()
	reply := value[envelope.Result](t, raw)
	if reply.OK != (code == "") || (err == nil) != reply.OK || (!reply.OK && (reply.Error == nil || reply.Error.Code != code)) {
		t.Fatalf("%q: got %s (%v), want %s", args, raw, err, code)
	}
	if !reply.OK {
		return ports.ArchiveReceipt{}
	}
	return value[ports.ArchiveReceipt](t, reply.Data)
}

func archiveCheckout(t *testing.T, f runtimeCLI, logical, physical ports.TaskID) (ports.Worktree, ports.FrozenSpec) {
	t.Helper()
	repo := ports.Repository{Root: f.repo, Key: ports.RepoKey(filepath.Join(f.repo, ".git"))}
	base := ports.GitOID(strings.TrimSpace(string(archiveGit(t, f.repo, "rev-parse", "HEAD"))))
	doc := ports.JSONDocument(fmt.Sprintf(`{"base_ref":%q,"repo":%q,"schema_version":1,"worker_contract":{"acceptance":[]}}`, base, repo.Root))
	digest, err := contract.CanonicalJSON(doc)
	requireNoError(t, err)
	spec := ports.FrozenSpec{Repo: repo, Base: base, Document: doc, Digest: contract.SHA256(digest)}
	git := gitops.Repository{WorktreesDir: host.LayoutFromEnv().WorktreesDir}
	wt, err := git.Create(t.Context(), ports.TaskBinding{ID: logical, LocalTaskID: &physical, Repository: repo}, spec)
	if err != nil {
		t.Fatalf("create %q, %q, %q, %q: %+v: %v", logical, physical, base, git.WorktreesDir, wt, err)
	}
	return wt, spec
}

func createArchiveStandalone(t *testing.T, f runtimeCLI) (ports.Worktree, *sql.DB) {
	t.Helper()
	wt, spec := archiveCheckout(t, f, archiveTaskID, archiveTaskID)
	_, err := f.store.CreateTask(t.Context(), ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: wt.Task},
		Spec: spec, Worktree: &wt}, Run: &ports.RunPreparation{Task: wt.Task, RunID: archiveRunID, Kind: ports.RunInitial, Frozen: spec}})
	requireNoError(t, err)
	return wt, archiveDB(t, host.LayoutFromEnv().TasksDB)
}

func TestWorktreeArchiveStandaloneCLI(t *testing.T) {
	f := newRuntimeCLI(t, fixtureWorkerOK)
	wt, db := createArchiveStandalone(t, f)
	task := string(archiveTaskID)
	archiveCLI(t, f, ports.ErrUsage, task)
	archiveCLI(t, f, ports.ErrCleanupBlocked, task, "--confirm")
	archiveSQL(t, db, "UPDATE tasks SET status='completed' WHERE id=?", task)
	archiveCLI(t, f, ports.ErrBusy, task, "--confirm")
	_, err := host.ArchiveWorktree(t.Context(), host.LayoutFromEnv(), auth.NetworkCaller(auth.Principal{Name: "@local"}, ports.OriginREST, ports.LocalAuthority),
		ports.WorktreeArchiveRequest{TaskID: archiveTaskID, Confirm: true})
	if !record.Is(err, ports.ErrForbidden) {
		t.Fatalf("network principal crossed archive boundary: %v", err)
	}

	archiveSQL(t, db, `UPDATE runs SET phase='settled',outcome='completed',settled_at=1 WHERE id=?`, archiveRunID)
	archiveSQL(t, db, "UPDATE tasks SET active_run_id=NULL WHERE id=?", task)
	archiveCLI(t, f, ports.ErrInvalidEvidence, task, "--confirm")
	archiveSQL(t, db, "UPDATE tasks SET active_run_id=? WHERE id=?", archiveRunID, task)
	// These frozen bytes model both legacy successful evidence and a product
	// which no longer matches current checkout contents.
	const product = `{"product_id":"recorded-historical-hash","worktree":"legacy-location"}`
	const acceptance = `{"disposition":"accepted","evidence":"historical"}`
	const stage = `{"step":"retained"}`
	archiveSQL(t, db, `UPDATE tasks SET status='completed',product_json=?,acceptance_json=?,stage_json=? WHERE id=?`, product, acceptance, stage, archiveTaskID)

	archiveGit(t, wt.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "commit", "--allow-empty", "-qm", "unmerged head")
	head := strings.TrimSpace(string(archiveGit(t, wt.Path, "rev-parse", "HEAD")))
	write := func(name string, payload []byte) {
		t.Helper()
		requireNoError(t, os.WriteFile(filepath.Join(wt.Path, name), payload, 0600))
	}
	staged := []byte{0, 23, 17, 255}
	write("README.md", staged)
	write(".gitignore", []byte("cache.bin\n"))
	archiveGit(t, wt.Path, "add", "README.md", ".gitignore")
	stagedOID := strings.TrimSpace(string(archiveGit(t, wt.Path, "rev-parse", ":README.md")))
	dirty := []byte("unstaged content\n")
	write("README.md", dirty)
	write("new.txt", []byte("untracked"))
	write("cache.bin", []byte{0, 1, 255})
	requireNoError(t, os.Symlink("../target-outside-checkout", filepath.Join(wt.Path, "link")))
	status := archiveGit(t, wt.Path, "status", "--porcelain=v1", "--ignored", "-z")
	indexPath := strings.TrimSpace(string(archiveGit(t, wt.Path, "rev-parse", "--path-format=absolute", "--git-path", "index")))
	index, err := os.ReadFile(indexPath)
	requireNoError(t, err)

	// Inject a DB failure after the physical rename. The retry must adopt
	// exactly the inode named by the committed intent.
	archiveSQL(t, db, `CREATE TRIGGER fail_archive BEFORE INSERT ON events WHEN NEW.kind='worktree_archived'
		BEGIN SELECT RAISE(ABORT, 'fixture archive receipt interrupted'); END`)
	archiveCLI(t, f, ports.ErrRequestUnresolved, task, "--confirm")
	_, err = os.Lstat(wt.Path)
	if !os.IsNotExist(err) {
		t.Fatalf("source still present after failed commit: %v", err)
	}
	row, err := f.store.Task(t.Context(), archiveTaskID)
	requireNoError(t, err)
	if row.WorktreeState != "archiving" {
		t.Fatalf("failed receipt recorded success: %s", row.WorktreeState)
	}
	archiveSQL(t, db, `DROP TRIGGER fail_archive`)
	got := archiveCLI(t, f, "", task, "--confirm")
	if got.TaskID != archiveTaskID || got.ParentID != nil || got.Head != ports.GitOID(head) || got.State != "archived" || got.Path != wt.Path {
		t.Fatalf("archive receipt: %+v", got)
	}
	if again := archiveCLI(t, f, "", task, "--confirm"); !record.Equal(again.RunID, got.RunID) || again.ArchivePath != got.ArchivePath {
		t.Fatalf("archive replay changed receipt: %+v", again)
	}
	info, err := os.Stat(filepath.Dir(got.ArchivePath))
	requireNoError(t, err)
	if info.Mode().Perm() != 0700 {
		t.Fatalf("archive is accessible to other users: %s", info.Mode())
	}
	privateIndex, err := os.ReadFile(got.ArchivePath + ".index")
	requireNoError(t, err)
	if !bytes.Equal(privateIndex, index) {
		t.Fatal("private index differs from original index")
	}

	// Keep the staged-only blob available across Git's aggressive pruning.
	archiveGit(t, f.repo, "worktree", "prune", "--expire", "now")
	archiveGit(t, f.repo, "gc", "--prune=now")
	if listing := string(archiveGit(t, f.repo, "worktree", "list", "--porcelain")); strings.Contains(listing, wt.Path) {
		t.Fatalf("archived checkout still registered: %s", listing)
	}

	requireNoError(t, os.Symlink(got.ArchivePath, wt.Path))
	archiveCLI(t, f, ports.ErrBindingChanged, task, "--restore", "--confirm")
	requireNoError(t, os.Remove(wt.Path))
	requireNoError(t, os.Mkdir(wt.Path, 0700))
	marker := filepath.Join(wt.Path, "replacement")
	requireNoError(t, os.WriteFile(marker, []byte("unrelated"), 0600))
	archiveCLI(t, f, ports.ErrBindingChanged, task, "--restore", "--confirm")
	raw, err := os.ReadFile(marker)
	requireNoError(t, err)
	if string(raw) != "unrelated" {
		t.Fatal("restore changed the replacement directory")
	}
	requireNoError(t, os.Remove(marker))
	requireNoError(t, os.Remove(wt.Path))
	// The archive includes a private copy of the index even if the original
	// index file is lost while the linked worktree is parked.
	requireNoError(t, os.Remove(filepath.Join(string(wt.Task.Repository.Key), "ato-worktree-archives", filepath.Base(got.ArchivePath), "index")))
	archiveSQL(t, db, `CREATE TRIGGER fail_restore BEFORE INSERT ON events WHEN NEW.kind='worktree_restored'
		BEGIN SELECT RAISE(ABORT, 'fixture restore receipt interrupted'); END`)
	archiveCLI(t, f, ports.ErrRequestUnresolved, task, "--restore", "--confirm")
	archiveSQL(t, db, `DROP TRIGGER fail_restore`)
	restored := archiveCLI(t, f, "", task, "--restore", "--confirm")
	if restored.ArchivePath != got.ArchivePath || restored.State != "present" {
		t.Fatalf("restore receipt: %+v", restored)
	}
	_, err = os.Stat(got.ArchivePath + ".index")
	if !os.IsNotExist(err) {
		t.Fatalf("restored index backup still present: %v", err)
	}
	archiveCLI(t, f, "", task, "--restore", "--confirm")
	if blob := archiveGit(t, f.repo, "cat-file", "blob", stagedOID); !bytes.Equal(blob, staged) {
		t.Fatalf("staged-only blob lost: %v", blob)
	}
	afterIndex, err := os.ReadFile(indexPath)
	requireNoError(t, err)
	if !bytes.Equal(index, afterIndex) || !bytes.Equal(status, archiveGit(t, wt.Path, "status", "--porcelain=v1", "--ignored", "-z")) {
		t.Fatal("restore changed the staged index or the dirty checkout")
	}
	for name, want := range map[string][]byte{"README.md": dirty, "new.txt": []byte("untracked"), "cache.bin": {0, 1, 255}} {
		raw, err := os.ReadFile(filepath.Join(wt.Path, name))
		requireNoError(t, err)
		if !bytes.Equal(raw, want) {
			t.Fatalf("%s: %v", name, raw)
		}
	}
	link, err := os.Readlink(filepath.Join(wt.Path, "link"))
	requireNoError(t, err)
	if link != "../target-outside-checkout" || string(archiveGit(t, wt.Path, "rev-parse", "HEAD")) != head+"\n" {
		t.Fatal("restore changed symlink or HEAD")
	}
	var p, a, s, state, outcome, worktreeState string
	requireNoError(t, db.QueryRow(`SELECT product_json,acceptance_json,stage_json,status,outcome,worktree_state
		FROM tasks JOIN runs ON runs.id=tasks.active_run_id WHERE tasks.id=?`, task).Scan(&p, &a, &s, &state, &outcome, &worktreeState))
	if p != product || a != acceptance || s != stage || state != "completed" || outcome != "completed" || worktreeState != "present" {
		t.Fatalf("archive changed frozen data: %s %s %s %s %s %s", p, a, s, state, outcome, worktreeState)
	}
	var count int
	requireNoError(t, db.QueryRow(`SELECT count(*) FROM events WHERE task_id=? AND kind IN ('worktree_archived','worktree_restored')`, task).Scan(&count))
	if count != 2 {
		t.Fatalf("expected one archive and one restore event, got %d", count)
	}
}

func TestWorktreeArchiveParentMemberCLI(t *testing.T) {
	f := newRuntimeCLI(t, fixtureWorkerOK)
	ctx := t.Context()
	legacyHome := filepath.Join(f.root, "legacy")
	requireNoError(t, sqlite.InitializeLocal(ctx, filepath.Join(legacyHome, "tasks.db")))
	t.Setenv("ATO_HOME", legacyHome)
	layout := host.LayoutFromEnv()
	requireNoError(t, sqlite.InitializeParents(ctx, layout.TasksDB))
	parents, err := sqlite.OpenParents(ctx, layout.TasksDB, contract.Codec{}, false)
	requireNoError(t, err)
	defer parents.Close()
	base := strings.TrimSpace(string(archiveGit(t, f.repo, "rev-parse", "HEAD")))
	doc := ports.JSONDocument(fmt.Sprintf(`{"base_ref":%q,"repo":%q,"schema_version":1,"worker_contract":{"acceptance":[]}}`, base, f.repo))
	parent, err := parents.CreateParent(ctx, ports.ParentAdmission{Definition: ports.ParentDefinition{Document: parentfixture.Frozen(t, ports.JSONDocument(fmt.Sprintf(
		`{"repo_root":%q,"repo_key":%q,"base_commit":%q,"max_parallel":1,"order":["child"],"parent":%s,"nodes":[{"id":"child","depends_on":[],"spec":%s}]}`,
		f.repo, filepath.Join(f.repo, ".git"), base, doc, doc)))},
		Request: ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpSubmit, Key: "fixture", Digest: "fixture-digest"}})
	requireNoError(t, err)
	member := parent.Children[0].Task.ID
	old, _ := archiveCheckout(t, f, member, member)
	physical := record.StableTaskID(parent.Task.ID, "execution/child/2")
	wt, _ := archiveCheckout(t, f, member, physical)
	spec, err := contract.RebaseTask(parent.Definition.Children[0].Spec, ports.GitOID(base), "")
	requireNoError(t, err)
	db := archiveDB(t, layout.TasksDB)
	parentDB := archiveDB(t, sqlite.ParentPath(layout.TasksDB))
	// Insert a historical child row with no Go admission event. Its logical
	// identity and checkout identity differ after a generation replacement.
	archiveSQL(t, db, `INSERT INTO tasks(id,repo_root,repo_key,base_commit,branch,worktree_path,spec_json,spec_sha256,origin_kind,status,active_run_id,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,'child_task','completed',?,1,1)`,
		member, spec.Repo.Root, spec.Repo.Key, spec.Base, wt.Ref, wt.Path, string(spec.Document), spec.Digest, archiveRunID)
	archiveSQL(t, db, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
		VALUES(?,?,'initial','settled','completed',1,2)`, archiveRunID, member)
	args := []string{string(parent.Task.ID), "--child", string(member), "--confirm"}
	setGeneration := func(gen int) {
		archiveSQL(t, parentDB, `UPDATE workflows SET status='completed',state_json=json_set(state_json,
			'$.status','completed','$.nodes.child.state','passed','$.nodes.child.generation',?,
			'$.nodes.child.run_id',?,'$.nodes.child.manifest',json_object('base_commit',?)) WHERE id=?`, gen, archiveRunID, base, parent.Task.ID)
	}
	archiveCLI(t, f, ports.ErrCleanupBlocked, args...)
	setGeneration(1)
	archiveCLI(t, f, ports.ErrBindingChanged, args...)
	setGeneration(2)
	lease, err := parents.AcquireParentLease(ctx, parent.Task.ID, false)
	requireNoError(t, err)
	archiveCLI(t, f, ports.ErrBusy, args...)
	requireNoError(t, lease.Release())
	archiveCLI(t, f, ports.ErrParentTaskControl, string(member), "--confirm")
	got := archiveCLI(t, f, "", args...)
	if got.ParentID == nil || *got.ParentID != parent.Task.ID || got.Generation == nil || *got.Generation != 2 ||
		got.TaskID != member || got.Path != wt.Path {
		t.Fatalf("incorrect logical member receipt: %+v", got)
	}
	_, err = os.Stat(old.Path)
	requireNoError(t, err)
	f.call(t, "system", "worktree-storage", "set", filepath.Join(f.root, "new-storage"))
	restored := archiveCLI(t, f, "", append(args, "--restore")...)
	if restored.Path != wt.Path || restored.ArchivePath != got.ArchivePath {
		t.Fatalf("legacy restore changed placement: %+v", restored)
	}
	for ledger, want := range map[*sql.DB]int{db: ports.LocalSchemaVersion, parentDB: ports.ParentSchemaVersion} {
		var version int
		requireNoError(t, ledger.QueryRow("PRAGMA user_version").Scan(&version))
		if version != want {
			t.Fatalf("archiving changed schema %d to %d", want, version)
		}
	}
}

func TestWorktreeArchiveUnknownCLI(t *testing.T) {
	f := newRuntimeCLI(t, fixtureWorkerOK)
	wt, db := createArchiveStandalone(t, f)
	task := string(archiveTaskID)
	archiveSQL(t, db, `UPDATE tasks SET status='completed',reason='FOREGROUND_CLOSED',stop_requested=1 WHERE id=?`, task)
	archiveSQL(t, db, `UPDATE runs SET phase='settled',outcome='blocked',error_code='EXECUTION_UNKNOWN',settled_at=1 WHERE id=?`, archiveRunID)
	archiveSQL(t, db, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
		VALUES(?,?,'worker_failure_evidence','{"execution":"unknown","worker":"cursor"}',1)`, task, archiveRunID)
	archiveCLI(t, f, ports.ErrExecutionUnknown, task, "--confirm")
	identity, err := (platform.Inspector{}).Identify(t.Context(), os.Getpid())
	requireNoError(t, err)
	archiveSQL(t, db, "UPDATE runs SET child_pid=?,child_pid_identity=? WHERE id=?", identity.PID, identity.Birth, archiveRunID)
	path := filepath.Join(f.root, "terminal-evidence.json")
	proof := func(run ports.RunID, state string) {
		t.Helper()
		requireNoError(t, os.WriteFile(path, fmt.Appendf(nil, `{"task_id":%q,"run_id":%q,"state":%q,"reference":"fixture provider execution canceled receipt 123"}`,
			task, run, state), 0600))
	}
	proof("run-00000000000000000000000000000032", "canceled")
	args := []string{task, "--confirm", "--execution-ended", path}
	archiveCLI(t, f, ports.ErrCleanupBlocked, args...)
	archiveSQL(t, db, "UPDATE runs SET child_pid=NULL WHERE id=?", archiveRunID)
	archiveCLI(t, f, ports.ErrCleanupBlocked, args...)
	archiveSQL(t, db, "UPDATE runs SET child_pid=?,child_pid_identity='invalid-birth' WHERE id=?", identity.PID, archiveRunID)
	archiveCLI(t, f, ports.ErrCleanupBlocked, args...)
	archiveSQL(t, db, "UPDATE runs SET child_pid=NULL,child_pid_identity=NULL WHERE id=?", archiveRunID)
	archiveCLI(t, f, ports.ErrExecutionUnknown, args...)
	proof(archiveRunID, "running")
	archiveCLI(t, f, ports.ErrInvalidEvidence, args...)
	proof(archiveRunID, "canceled")
	// Hold the exact task lease used by ordinary controls.
	leasePath := filepath.Join(host.LayoutFromEnv().StateRoot, "worktree-locks", task)
	lease, err := os.OpenFile(leasePath, os.O_RDWR, 0600)
	requireNoError(t, err)
	requireNoError(t, unix.Flock(int(lease.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	archiveCLI(t, f, ports.ErrBusy, args...)
	requireNoError(t, lease.Close())
	requireNoError(t, os.Rename(leasePath, leasePath+"-real"))
	requireNoError(t, os.Symlink(leasePath+"-real", leasePath))
	archiveCLI(t, f, ports.ErrBindingChanged, args...)
	requireNoError(t, os.Remove(leasePath))
	requireNoError(t, os.Rename(leasePath+"-real", leasePath))
	// Replacing the checkout with any different directory cannot redirect
	// archive into another Git worktree or outside the state root.
	requireNoError(t, os.Rename(wt.Path, wt.Path+"-real"))
	requireNoError(t, os.Symlink(wt.Path+"-real", wt.Path))
	archiveCLI(t, f, ports.ErrBindingChanged, args...)
	requireNoError(t, os.Remove(wt.Path))
	requireNoError(t, os.Rename(wt.Path+"-real", wt.Path))
	got := archiveCLI(t, f, "", args...)
	if got.State != "archived" || got.RunID == nil || *got.RunID != archiveRunID {
		t.Fatalf("unexpected archive: %+v", got)
	}
	archiveCLI(t, f, "", task, "--confirm", "--restore")
	var outcome, reason, detail string
	var proofDigest ports.SHA256
	requireNoError(t, db.QueryRow(`SELECT json_extract(detail_json,'$.external_execution_evidence_sha256') FROM events
		WHERE task_id=? AND kind='worktree_archived'`, task).Scan(&proofDigest))
	proofBytes, err := os.ReadFile(path)
	requireNoError(t, err)
	if proofDigest != contract.SHA256(proofBytes) {
		t.Fatal("archive is missing the terminal evidence digest")
	}
	requireNoError(t, db.QueryRow("SELECT outcome,error_code FROM runs WHERE id=?", archiveRunID).Scan(&outcome, &reason))
	requireNoError(t, db.QueryRow("SELECT detail_json FROM events WHERE task_id=? AND kind='worker_failure_evidence'", task).Scan(&detail))
	if outcome != "blocked" || reason != "EXECUTION_UNKNOWN" || detail != `{"execution":"unknown","worker":"cursor"}` {
		t.Fatalf("archive rewrote unknown execution: %s %s %s", outcome, reason, detail)
	}
}

func TestWorktreeArchiveForegroundClosureCLI(t *testing.T) {
	f := newRuntimeCLI(t, fixtureWorkerOK)
	wt, _ := createArchiveStandalone(t, f)
	stop := ports.StopRequest{TaskID: archiveTaskID, ExpectedRun: new(archiveRunID)}
	_, err := f.store.RequestStop(t.Context(), stop)
	requireNoError(t, err)
	requireNoError(t, f.store.SettleStop(t.Context(), stop, ports.ProcessAbsent))
	task := string(archiveTaskID)
	archiveCLI(t, f, ports.ErrCleanupBlocked, task, "--confirm")
	f.call(t, "project", "close-foreground", task, "--run-id", string(archiveRunID),
		"--operator", "Fixture owner", "--delivery-repo", "team/fixture",
		"--commit", string(wt.Base), "--static-review", "Fixture review evidence", "--product-tests", "not_run")
	archiveCLI(t, f, "", task, "--confirm")
	row, err := f.store.Task(t.Context(), archiveTaskID)
	requireNoError(t, err)
	if row.Summary.ForegroundClosure == nil || row.Summary.ForegroundClosure.RunOutcome != "stopped" ||
		row.Summary.State != "stopped" || row.Product != nil {
		t.Fatalf("archive changed the closure or run result: %+v", row)
	}
	archiveCLI(t, f, "", task, "--confirm", "--restore")
}
