package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestTerminalCleanupRecheckCLI(t *testing.T) {
	f := newRuntimeCLI(t, fixtureFindOutput+`
printf 'product\n' > delivery.txt
`+fixtureWorkerOK)
	t.Setenv("GIT_OPTIONAL_LOCKS", "0")
	ctx := t.Context()
	services, err := host.Bootstrap(ctx)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, services.Close()) })
	layout := host.LayoutFromEnv()
	db := archiveDB(t, layout.TasksDB)
	const workerBase = `{"objective":"Produce a local cleanup fixture","scope":"fixture","authorization":"local fixture only",
		"agent":{"kind":"codex"},"acceptance":[{"id":"check","kind":"command","description":"fixture","checks":[["/usr/bin/true"]]}`
	const worker = workerBase + `]}`
	const final = workerBase + `,{"id":"review","kind":"manual","description":"Review the integrated product"}]}`
	args := f.spec(t, final, `,"max_parallel":1,"children":[{"child_key":"build","depends_on":[],"worker_contract":`+worker+`}]`)
	id := runtimeTaskID(t, f.call(t, append([]string{"run", "--request-id", "terminal-cleanup"}, args...)...))
	approval := filepath.Join(f.root, "review.txt")
	requireNoError(t, os.WriteFile(approval, []byte("Reviewed the integrated fixture product.\n"), 0600))
	inspector := platform.Inspector{}
	requester, err := inspector.Identify(ctx, os.Getpid())
	requireNoError(t, err)
	parent := func() ports.ParentSnapshot {
		t.Helper()
		p, err := services.Parents.Parent(ctx, id)
		requireNoError(t, err)
		return p
	}
	finish := func(gen ports.Generation) ports.ParentSnapshot {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
			requireNoError(t, services.ParentEngine.TickLocal(ctx, id))
			p := parent()
			if ch := p.Final; ch.State == "awaiting_acceptance" {
				f.call(t, "accept", string(id), "--child-task-id", string(ch.Task.ID), "--evidence", approval,
					"--product-id", string(ch.Artifact.ProductID), "--run-id", string(*ch.RunID),
					"--generation", strconv.FormatInt(int64(ch.Generation), 10), "--input-sha256", string(ch.Manifest.Digest))
				continue
			}
			if p.Status == "completed" && p.Children[0].Generation == gen {
				if p.Children[0].Approval != nil || p.Final.Approval == nil {
					t.Fatalf("expected an automatic member and manually approved final check: %s", p.Document)
				}
				for _, ch := range append(p.Children, p.Final) {
					run, err := f.store.Run(ctx, *ch.RunID)
					requireNoError(t, err)
					if run.Launch == nil || !run.Launch.Claimed || run.Launch.Intent.Launcher != requester {
						t.Fatalf("expected a launch from the live parent scheduler: %+v", run.Launch)
					}
					if run.Executor != nil {
						for deadline := time.Now().Add(5 * time.Second); ; {
							obs, err := inspector.Inspect(ctx, *run.Executor)
							requireNoError(t, err)
							if obs.Disposition != ports.ProcessLive {
								break
							}
							if time.Now().After(deadline) {
								t.Fatalf("executor still running: %+v", obs)
							}
							time.Sleep(20 * time.Millisecond)
						}
					}
				}
				return p
			}
			if p.Status == "blocked" || p.Status == "stopped" {
				t.Fatalf("fixture stopped before completion: %s", p.Document)
			}
			time.Sleep(75 * time.Millisecond)
		}
		t.Fatalf("generation %d did not complete: %s", gen, parent().Document)
		return ports.ParentSnapshot{}
	}
	first := finish(0)
	f.call(t, "resume", string(id), "--child-task-id", string(first.Children[0].Task.ID))
	done := finish(1)
	cleanup := func(confirm bool) ports.ParentCleanupReport {
		t.Helper()
		args := []string{"project", "cleanup", string(id)}
		if confirm {
			args = append(args, "--confirm")
		}
		return value[ports.ParentCleanupReport](t, f.call(t, args...))
	}
	find := func(report ports.ParentCleanupReport, task ports.TaskID, gen ports.Generation, kind string) ports.ParentCleanupWorktree {
		t.Helper()
		for _, w := range report.Worktrees {
			if w.Task == task && w.Generation == gen && w.Kind == kind {
				return w
			}
		}
		t.Fatalf("missing %s generation %d: %+v", kind, gen, report)
		return ports.ParentCleanupWorktree{}
	}
	execution := func(report ports.ParentCleanupReport) ports.ParentCleanupWorktree {
		t.Helper()
		return find(report, done.Children[0].Task.ID, 0, "execution")
	}
	for _, p := range []ports.ParentSnapshot{first, done} {
		for _, ch := range append(p.Children, p.Final) {
			// Keep the actual starts and closeouts. Make the fast-launch
			// sampling gap deterministic on both macOS and Linux.
			archiveSQL(t, db, `UPDATE events SET detail_json=json_set(json_remove(detail_json,'$.no_forks'),
				'$.partial',json('true'),'$.coverage_gaps',json('["live_sample_missing"]'))
				WHERE task_id=? AND run_id=? AND kind=? AND json_extract(detail_json,'$.reaped')=1`,
				ch.Task.ID, *ch.RunID, ports.DescendantObservationEvent)
		}
	}
	child := done.Children[0]
	archived := archiveCLI(t, f, "", string(id), "--child", string(child.Task.ID), "--confirm")
	before := parent().Document
	refs := archiveGit(t, f.repo, "for-each-ref")
	preview := cleanup(false)
	old := execution(preview)
	if preview.Confirmed || old.Action != "archive_and_remove" || old.Recheck == "" ||
		len(old.Descendants) != 1 || old.Descendants[0].Recheck == "" ||
		!slices.Contains(old.Descendants[0].Gaps, "live_sample_missing") {
		t.Fatalf("missing terminal recheck: %+v", preview)
	}
	current := find(preview, child.Task.ID, 1, "execution")
	if current.Action != "already_archived" || current.Path != archived.Path {
		t.Fatalf("missing archived execution marker: %+v", current)
	}
	if !bytes.Equal(before, parent().Document) || !bytes.Equal(refs, archiveGit(t, f.repo, "for-each-ref")) {
		t.Fatal("preview changed the parent ledger or Git refs")
	}
	if _, err := os.Stat(filepath.Join(layout.ArtifactsDir, "cleanup")); !os.IsNotExist(err) {
		t.Fatalf("preview created cleanup archive state: %v", err)
	}
	oldRun := *first.Children[0].RunID
	var event ports.EventID
	var original string
	requireNoError(t, db.QueryRow(`SELECT id,detail_json FROM events WHERE run_id=? AND kind=? AND json_extract(detail_json,'$.reaped')=1 ORDER BY id DESC LIMIT 1`,
		oldRun, ports.DescendantObservationEvent).Scan(&event, &original))
	sample := value[ports.DescendantObservation](t, []byte(original))
	setSample := func(v ports.DescendantObservation) {
		t.Helper()
		archiveSQL(t, db, "UPDATE events SET detail_json=? WHERE id=?", string(contractJSON(t, v)), event)
	}
	expectKept := func(reason string) {
		t.Helper()
		got := execution(cleanup(true))
		if got.Action != "keep" || reason != "" && got.Reason != reason {
			t.Fatalf("expected keep (%s), got %+v", reason, got)
		}
	}
	var claim ports.EventID
	requireNoError(t, db.QueryRow("SELECT id FROM events WHERE run_id=? AND kind='runtime_run_owner'", oldRun).Scan(&claim))
	archiveSQL(t, db, "UPDATE events SET kind='fixture_hidden_run_owner' WHERE id=?", claim)
	expectKept("terminal_launch_evidence_unverified")
	archiveSQL(t, db, "UPDATE events SET kind='runtime_run_owner' WHERE id=?", claim)

	childProcess := exec.CommandContext(ctx, "/bin/cat")
	input, err := childProcess.StdinPipe()
	requireNoError(t, err)
	requireNoError(t, childProcess.Start())
	t.Cleanup(func() { _ = input.Close(); _ = childProcess.Wait() })
	childIdentity, err := inspector.Identify(ctx, childProcess.Process.Pid)
	requireNoError(t, err)
	sample.Processes = append(sample.Processes, childIdentity)
	setSample(sample)
	expectKept("descendant_execution_unsettled")
	requireNoError(t, input.Close())
	requireNoError(t, childProcess.Wait())
	sample.Processes = sample.Processes[:len(sample.Processes)-1]

	leader, reapLeader, releaseGroup := startRetirementGroup(t, f.root)
	sample.Processes = append(sample.Processes, leader)
	setSample(sample)
	expectKept("terminal_process_group_still_live")
	reapLeader()
	expectKept("terminal_process_group_unverified")
	releaseGroup()
	archiveSQL(t, db, "UPDATE events SET detail_json=? WHERE id=?", original, event)

	// A live user in the private Git registration blocks removal even when
	// its cwd and files are outside the execution checkout.
	admin := strings.TrimSpace(string(archiveGit(t, old.Path, "rev-parse", "--absolute-git-dir")))
	user := exec.CommandContext(ctx, "/bin/sleep", "60")
	user.Dir = admin
	requireNoError(t, user.Start())
	t.Cleanup(func() { _ = user.Process.Kill(); _ = user.Wait() })
	if got := execution(cleanup(false)); got.Action != "keep" || got.Reason != "CLEANUP_BLOCKED: checkout_has_live_users" {
		t.Fatalf("Git registration user did not block cleanup: %+v", got)
	}
	requireNoError(t, user.Process.Kill())
	_ = user.Wait()

	// Loss of the archived member's protected reference keeps related trees.
	pin := "refs/ato/worktree-archives/" + filepath.Base(archived.ArchivePath)
	archiveGit(t, f.repo, "update-ref", "-d", pin)
	expectKept("")
	archiveGit(t, f.repo, "update-ref", pin, string(archived.Head))
	for _, state := range []string{"archiving", "restoring"} {
		archiveSQL(t, db, "UPDATE tasks SET worktree_state=? WHERE id=?", state, child.Task.ID)
		expectKept("member_execution_unsettled")
	}
	archiveSQL(t, db, "UPDATE tasks SET worktree_state='archived' WHERE id=?", child.Task.ID)

	workflowDB := archiveDB(t, sqlite.ParentPath(layout.TasksDB))
	archiveSQL(t, workflowDB, "UPDATE workflows SET state_json=json_set(state_json,'$.nodes.__final__.acceptance.input_sha256',?) WHERE id=?",
		strings.Repeat("0", 64), id)
	expectKept("terminal_member_binding_unverified")
	archiveSQL(t, workflowDB, "UPDATE workflows SET state_json=json_remove(state_json,'$.nodes.__final__.acceptance') WHERE id=?", id)
	expectKept("terminal_member_binding_unverified")
	archiveSQL(t, workflowDB, "UPDATE workflows SET state_json=? WHERE id=?", string(before), id)
	archiveSQL(t, workflowDB, "UPDATE workflows SET state_json=json_set(state_json,'$.nodes.build.history[0].artifact.commit',?) WHERE id=?",
		strings.Repeat("1", 40), id)
	expectKept("bound_product_cannot_be_retained")
	archiveSQL(t, workflowDB, "UPDATE workflows SET state_json=? WHERE id=?", string(before), id)
	// A former preview does not authorize a now-mismatched reap witness.
	archiveSQL(t, db, "UPDATE events SET detail_json=json_set(detail_json,'$.generation',99) WHERE id=?", event)
	expectKept("")
	archiveSQL(t, db, "UPDATE events SET detail_json=? WHERE id=?", original, event)

	recoveredNote := filepath.Join(old.Path, "local-note")
	requireNoError(t, os.WriteFile(recoveredNote, []byte("saved\n"), 0600))
	archiveSQL(t, db, fmt.Sprintf(`CREATE TRIGGER terminal_cleanup_fixture_fail BEFORE UPDATE OF worktree_state ON tasks
		WHEN NEW.worktree_state='removed' AND OLD.id='%s' BEGIN SELECT RAISE(ABORT, 'fixture lost removal settlement'); END`, done.Final.Task.ID))
	initial := cleanup(true)
	pending := find(initial, done.Final.Task.ID, 1, "execution")
	if pending.Action != "retry" || pending.Receipt == nil || pending.Receipt.State != "prepared" || pending.Receipt.Registration == nil {
		t.Fatalf("lost SQLite settlement did not leave a bound archive: %+v", pending)
	}
	archiveSQL(t, db, "DROP TRIGGER terminal_cleanup_fixture_fail")
	report := cleanup(true)
	finished := find(report, done.Final.Task.ID, 1, "execution")
	if finished.Receipt == nil || finished.Receipt.Archive != pending.Receipt.Archive {
		t.Fatalf("retry did not finish the prepared archive: %+v", finished)
	}
	for _, w := range report.Worktrees {
		if w.ID == current.ID {
			if w.Action != "already_archived" {
				t.Fatalf("archived execution was processed by cleanup: %+v", w)
			}
			continue
		}
		if w.Action != "removed" || w.Receipt == nil || w.Receipt.State != "removed" || w.Recheck == "" {
			t.Fatalf("checkout was not removed with a verified archive: %+v", report)
		}
		if _, err := os.Stat(w.Path); !os.IsNotExist(err) {
			t.Fatalf("removed checkout still exists: %v", err)
		}
	}
	for gen := ports.Generation(0); gen <= 1; gen++ {
		find(report, done.Final.Task.ID, gen, "integration")
	}
	old = execution(report)
	note, err := os.ReadFile(filepath.Join(old.Receipt.Archive, "local-note"))
	requireNoError(t, err)
	if string(note) != "saved\n" {
		t.Fatalf("recoverable checkout changed: %q", note)
	}
	if _, err := os.Stat(archived.ArchivePath); err != nil {
		t.Fatal(err)
	}
	got := execution(cleanup(true))
	if !reflect.DeepEqual(got.Receipt, old.Receipt) || got.Recheck != old.Recheck {
		t.Fatalf("repeat cleanup lost the original receipt: %+v", got)
	}
	var after string
	requireNoError(t, db.QueryRow("SELECT detail_json FROM events WHERE id=?", event).Scan(&after))
	if after != original || !slices.Contains(got.Descendants[0].Gaps, "live_sample_missing") {
		t.Fatal("cleanup changed the historical sampling evidence")
	}
	var archivedState string
	requireNoError(t, db.QueryRow("SELECT worktree_state FROM tasks WHERE id=?", child.Task.ID).Scan(&archivedState))
	if archivedState != "archived" {
		t.Fatal("related cleanup changed the archived member row")
	}
	obs, err := inspector.Inspect(ctx, requester)
	requireNoError(t, err)
	if obs.Disposition != ports.ProcessLive {
		t.Fatalf("expected the launch requester to remain live: %+v", obs)
	}
}
