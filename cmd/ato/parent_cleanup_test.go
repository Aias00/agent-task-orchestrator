package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func testParentCleanupArchive(t *testing.T) {
	f := newRuntimeCLI(t, fixtureFindOutput+`
printf 'original product\n' > delivered.txt
if [ -e "$ATO_FIXTURE_ROOT/hold-worker" ]; then
  : > "$ATO_FIXTURE_ROOT/worker-ready"
  while [ -e "$ATO_FIXTURE_ROOT/hold-worker" ]; do /bin/sleep 0.2; done
fi
`+fixtureWorkerOK)
	t.Setenv("GIT_OPTIONAL_LOCKS", "0")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	services, err := host.Bootstrap(ctx)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, services.Close()) })
	layout := host.LayoutFromEnv()
	db, err := sql.Open("sqlite", layout.TasksDB)
	requireNoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, "PRAGMA busy_timeout=5000")
	requireNoError(t, err)
	git := func(dir string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %q in %s: %v", args, dir, err)
		}
		return out
	}
	const worker = `{"objective":"Produce a local cleanup fixture","scope":"fixture","authorization":"local fixture only",
		"agent":{"kind":"codex"},
		"acceptance":[{"id":"check","kind":"command","description":"fixture","checks":[["/usr/bin/true"]]}]}`
	start := func(key string) ports.TaskID {
		t.Helper()
		args := f.spec(t, worker, `,"max_parallel":1,"children":[{"child_key":"build","depends_on":[],"worker_contract":`+worker+`}]`)
		id := runtimeTaskID(t, f.call(t, append([]string{"run", "--request-id", key}, args...)...))
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			if services.ParentEngine.RequestStop(ctx, id) == nil {
				_ = services.ParentEngine.TickLocal(ctx, id)
			}
		})
		requireNoError(t, services.ParentEngine.TickLocal(ctx, id))
		return id
	}
	parent := func(id ports.TaskID) ports.ParentSnapshot {
		t.Helper()
		p, err := services.Parents.Parent(ctx, id)
		requireNoError(t, err)
		return p
	}
	wait := func(label string, check func() bool) {
		t.Helper()
		for ctx.Err() == nil {
			if check() {
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
		f.logRuntimeState(t)
		t.Fatalf("fixture timed out waiting for %s", label)
	}
	row := func(member ports.TaskID) ports.TaskRecord {
		t.Helper()
		row, err := f.store.Task(ctx, member)
		requireNoError(t, err)
		return row
	}
	cleanup := func(id ports.TaskID, confirm bool) ports.ParentCleanupReport {
		t.Helper()
		args := []string{"project", "cleanup", string(id)}
		if confirm {
			args = append(args, "--confirm")
		}
		return value[ports.ParentCleanupReport](t, f.call(t, args...))
	}
	find := func(report ports.ParentCleanupReport, member ports.TaskID, kind string) ports.ParentCleanupWorktree {
		t.Helper()
		for _, w := range report.Worktrees {
			if w.Task == member && w.Kind == kind {
				return w
			}
		}
		t.Fatalf("missing %s for %s: %+v", kind, member, report)
		return ports.ParentCleanupWorktree{}
	}
	custom := filepath.Join(f.root, "parent-storage")
	f.call(t, "system", "worktree-storage", "set", custom)
	selected := start("cleanup-selected")
	wait("completed parent", func() bool {
		if err := services.ParentEngine.TickLocal(ctx, selected); err != nil {
			f.logRuntimeState(t)
			t.Fatalf("tick cleanup fixture parent: %v", err)
		}
		p := parent(selected)
		if p.Status == "blocked" || p.Status == "stopped" {
			f.logRuntimeState(t)
			t.Fatalf("cleanup fixture parent reached %s: %s", p.Status, p.Document)
		}
		return p.Status == "completed"
	})
	done := parent(selected)
	child, final := done.Children[0], done.Final
	childPath := row(child.Task.ID).Worktree.Path
	integration := record.Get[record.Object](value[record.Object](t, final.Manifest.Document), "integration")
	for _, path := range []string{childPath, row(final.Task.ID).Worktree.Path, record.Get[string](integration, "worktree_path")} {
		if filepath.Dir(path) != filepath.Join(custom, "worktrees") {
			t.Fatalf("running scheduler did not pick up worktree storage: %s", path)
		}
	}
	f.call(t, "system", "worktree-storage", "reset")
	waitExit := func(member ports.ChildSnapshot) {
		t.Helper()
		wait("executor exit", func() bool {
			run, err := f.store.Run(ctx, *member.RunID)
			requireNoError(t, err)
			if run.State != ports.RunSettled || run.Child != nil {
				return false
			}
			if run.Executor == nil {
				return true
			}
			o, err := (platform.Inspector{}).Inspect(ctx, *run.Executor)
			requireNoError(t, err)
			return o.Disposition == ports.ProcessAbsent || o.Disposition == ports.ProcessExited || o.Disposition == ports.ProcessOther
		})
	}
	clearSamples := func(member ports.ChildSnapshot) {
		t.Helper()
		_, err := db.ExecContext(ctx, `DELETE FROM events WHERE task_id=? AND run_id=? AND kind=?`,
			member.Task.ID, *member.RunID, ports.DescendantObservationEvent)
		requireNoError(t, err)
	}
	insertSample := func(member ports.ChildSnapshot, sample ports.DescendantObservation) {
		t.Helper()
		raw, err := json.Marshal(sample)
		requireNoError(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,?)`,
			member.Task.ID, *member.RunID, ports.DescendantObservationEvent, string(raw), record.Unix(sample.At))
		requireNoError(t, err)
	}
	// Model a legacy run and both of its historical sample outcomes.
	legacy := func(member ports.ChildSnapshot, parentID ports.TaskID) ports.DescendantObservation {
		return ports.DescendantObservation{Version: 1, Parent: parentID, Task: member.Task.ID,
			Run: *member.RunID, Generation: member.Generation, At: time.Now().UTC()}
	}
	waitExit(child)
	clearSamples(child)
	incomplete := legacy(child, selected)
	incomplete.Partial = true
	insertSample(child, incomplete)
	insertSample(child, legacy(child, selected))
	if entry := find(cleanup(selected, false), child.Task.ID, "execution"); entry.Action != "keep" || entry.Reason != "descendant_coverage_incomplete" {
		t.Fatalf("later sample hid a legacy coverage gap: %+v", entry)
	}
	waitExit(final)
	terminal, err := f.store.ReadDescendantObservation(ctx, final.Task.ID, *final.RunID)
	requireNoError(t, err)
	if terminal == nil || terminal.Version != 2 || !terminal.Reaped || runtime.GOOS == "darwin" && !terminal.NoForks {
		t.Fatalf("final host check did not record its terminal witness: %+v", terminal)
	}
	clearSamples(final)
	if entry := find(cleanup(selected, false), final.Task.ID, "execution"); entry.Action != "keep" || entry.Reason != "descendant_evidence_missing" {
		t.Fatalf("cleanup accepted a verification run without descendant evidence: %+v", entry)
	}
	partial := *terminal
	partial.Reaped, partial.NoForks, partial.Partial = false, false, true
	partial.Gaps = []string{"process_topology_incomplete"}
	insertSample(final, partial)
	if entry := find(cleanup(selected, false), final.Task.ID, "execution"); entry.Action != "keep" || entry.Reason != "descendant_coverage_incomplete" ||
		len(entry.Descendants) != 1 || !slices.Contains(entry.Descendants[0].Gaps, "child_reap_evidence_missing") {
		t.Fatalf("cleanup accepted a historical gap without a terminal witness: %+v", entry)
	}
	unresolved := *terminal
	unresolved.NoForks, unresolved.Partial = false, true
	insertSample(final, unresolved)
	if entry := find(cleanup(selected, true), final.Task.ID, "execution"); entry.Action != "keep" || entry.Reason != "descendant_coverage_incomplete" ||
		len(entry.Descendants) != 1 || !slices.Contains(entry.Descendants[0].Gaps, "process_topology_incomplete") {
		t.Fatalf("terminal group cleanup concealed a coverage gap: %+v", entry)
	}
	clearSamples(final)
	insertSample(final, partial)
	moved := *terminal
	moved.Run = *child.RunID
	insertSample(final, moved)
	if entry := find(cleanup(selected, true), final.Task.ID, "execution"); entry.Action != "keep" || entry.Reason != "descendant_ownership_unverified" {
		t.Fatalf("cleanup accepted a terminal witness from another run: %+v", entry)
	}
	clearSamples(final)
	insertSample(final, partial)
	// Linux has no fork witness. Emulate the Darwin host receipt for cleanup
	// projection tests on Linux, where the ordinary reap was checked above.
	if runtime.GOOS != "darwin" {
		terminal.NoForks, terminal.Partial = true, false
	}
	insertSample(final, *terminal)
	clearSamples(child)
	insertSample(child, legacy(child, selected))
	if child.Artifact == nil || final.Artifact == nil {
		t.Fatalf("missing bound history: %+v / %+v", child.Artifact, final.Artifact)
	}
	finalPath := row(final.Task.ID).Worktree.Path
	hold := filepath.Join(f.root, "hold-worker")
	requireNoError(t, os.WriteFile(hold, nil, 0600))
	other := start("cleanup-other")
	parallel := parent(other).Children[0]
	otherPath := row(parallel.Task.ID).Worktree.Path
	if filepath.Dir(otherPath) != layout.WorktreesDir {
		t.Fatalf("running scheduler did not pick up reset: %s", otherPath)
	}
	wait("other worker readiness", func() bool {
		_, err := os.Stat(filepath.Join(f.root, "worker-ready"))
		return err == nil
	})
	if entry := find(cleanup(other, true), parallel.Task.ID, "execution"); entry.Action != "keep" {
		t.Fatalf("active worktree was not kept: %+v", entry)
	}

	// A terminal checkout may have commits beyond the accepted product.
	requireNoError(t, os.WriteFile(filepath.Join(childPath, "later.txt"), []byte("later operator change\n"), 0600))
	git(childPath, "add", "later.txt")
	git(childPath, "-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "commit", "-qm", "later checkout change")

	// Stage a historical repair receipt and its corresponding proof checkout.
	// Normal successful repair removes this checkout before persisting its
	// terminal receipt. This models a leftover checkout with a known binding.
	repairKey := fmt.Sprintf("parent-conflict:%s:%s:%d:%s:%s", selected, final.Task.ID, final.Generation, final.Artifact.Commit, child.Artifact.Commit)
	repairID := record.StableTaskID(selected, "repair/"+repairKey)
	repairPath := filepath.Join(layout.WorktreesDir, string(repairID))
	git(f.repo, "worktree", "add", "--quiet", "-b", "ato/"+string(repairID), repairPath, string(final.Artifact.Commit))
	requireNoError(t, os.WriteFile(filepath.Join(repairPath, "repair-note"), []byte("repair witness\n"), 0600))
	state := value[record.Object](t, done.Document)
	nodes := record.Get[map[string]record.Object](state, "nodes")
	requireNoError(t, nodes[final.Task.ChildName].Set("conflict_repairs", map[string]record.ConflictRepair{
		repairKey: {Key: repairKey, Owner: done.Task.Owner, Epoch: done.Epoch, Manifest: final.Manifest.Digest,
			Spec: done.Definition.Digest, State: "failed", Reason: "REPAIR_AMBIGUOUS"},
	}))
	requireNoError(t, state.Set("nodes", nodes))
	delivery := done
	delivery.Document, err = json.Marshal(state)
	requireNoError(t, err)
	requireNoError(t, services.Parents.SaveTransition(ctx, ports.ParentTransition{Before: done, After: delivery}))

	requireNoError(t, os.WriteFile(filepath.Join(childPath, "README.md"), []byte("staged\n"), 0600))
	git(childPath, "add", "README.md")
	requireNoError(t, os.WriteFile(filepath.Join(childPath, "README.md"), []byte("unstaged\n"), 0600))
	requireNoError(t, os.WriteFile(filepath.Join(childPath, "raw.bin"), []byte{0, 0xff, 0x17}, 0700))
	requireNoError(t, os.Symlink("raw.bin", filepath.Join(childPath, "raw-link")))
	requireNoError(t, os.WriteFile(filepath.Join(childPath, ".gitignore"), []byte("ignored.bin\n"), 0600))
	requireNoError(t, os.WriteFile(filepath.Join(childPath, "ignored.bin"), []byte{0x42, 0xff}, 0600))
	requireNoError(t, os.WriteFile(filepath.Join(f.repo, "keep-main"), []byte("main\n"), 0600))
	requireNoError(t, os.WriteFile(filepath.Join(otherPath, "keep-other"), []byte("other\n"), 0600))
	wantStatus := git(childPath, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	index := strings.TrimSpace(string(git(childPath, "rev-parse", "--path-format=absolute", "--git-path", "index")))
	wantIndex, err := os.ReadFile(index)
	requireNoError(t, err)
	refs := git(f.repo, "for-each-ref")
	before := parent(selected).Document
	preview := cleanup(selected, false)
	entry := find(preview, child.Task.ID, "execution")
	if preview.Confirmed || entry.Action != "archive_and_remove" || !slices.Contains(entry.Committed, "later.txt") ||
		!slices.Contains(entry.Changes, "MM README.md") || !slices.Contains(entry.Changes, "?? raw.bin") ||
		!slices.Contains(entry.Changes, "!! ignored.bin") {
		t.Fatalf("wrong dirty preview: %+v", preview)
	}
	if integration := find(preview, final.Task.ID, "integration"); integration.Action != "archive_and_remove" || len(integration.Products) < 2 {
		t.Fatalf("missing integration and product bindings: %+v", integration)
	}
	if repair := find(preview, final.Task.ID, "repair"); repair.ID != repairID || repair.Action != "archive_and_remove" {
		t.Fatalf("missing bound repair worktree: %+v", repair)
	}
	indexAfter, err := os.ReadFile(index)
	requireNoError(t, err)
	if !bytes.Equal(before, parent(selected).Document) || !bytes.Equal(refs, git(f.repo, "for-each-ref")) || !bytes.Equal(wantIndex, indexAfter) {
		t.Fatal("preview changed a parent record, Git reference, or live index")
	}
	if _, err := os.Stat(filepath.Join(layout.ArtifactsDir, "cleanup")); !os.IsNotExist(err) {
		t.Fatalf("preview created archive state: %v", err)
	}

	_, err = db.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER cleanup_fixture_fail BEFORE UPDATE OF worktree_state ON tasks
		WHEN NEW.worktree_state='removed' AND OLD.id='%s' BEGIN SELECT RAISE(ABORT, 'fixture lost removal settlement'); END`, final.Task.ID))
	requireNoError(t, err)
	first := cleanup(selected, true)
	archived := find(first, child.Task.ID, "execution")
	retry := find(first, final.Task.ID, "execution")
	if archived.Action != "removed" || archived.Receipt == nil || retry.Action != "retry" || retry.Receipt == nil || retry.Receipt.State != "prepared" {
		t.Fatalf("cleanup did not report the partial removal: %+v", first)
	}
	if _, err := os.Stat(finalPath); !os.IsNotExist(err) || row(final.Task.ID).WorktreeState != "present" {
		t.Fatalf("fixture did not lose its DB settlement: %v", err)
	}
	if pending := find(cleanup(selected, false), final.Task.ID, "execution"); pending.Action != "finish_removal_receipt" {
		t.Fatalf("pending cleanup receipt was not readable: %+v", pending)
	}
	_, err = db.ExecContext(ctx, "DROP TRIGGER cleanup_fixture_fail")
	requireNoError(t, err)
	archive := archived.Receipt.Archive
	if got := git(archive, "status", "--porcelain=v1", "-z", "--untracked-files=all"); !bytes.Equal(got, wantStatus) {
		t.Fatalf("recovered checkout status differs\n got %q\nwant %q", got, wantStatus)
	}
	if got := git(archive, "show", ":README.md"); string(got) != "staged\n" {
		t.Fatalf("recovered staged blob: %q", got)
	}
	assertFile := func(path string, want []byte) {
		t.Helper()
		data, err := os.ReadFile(path)
		requireNoError(t, err)
		if !bytes.Equal(data, want) {
			t.Fatalf("%s contents: got %q, want %q", path, data, want)
		}
	}
	assertFile(filepath.Join(archive, "README.md"), []byte("unstaged\n"))
	assertFile(filepath.Join(archive, "raw.bin"), []byte{0, 0xff, 0x17})
	assertFile(filepath.Join(archive, "ignored.bin"), []byte{0x42, 0xff})
	assertFile(filepath.Join(archive, ".git", "index"), wantIndex)
	info, err := os.Stat(filepath.Join(archive, "raw.bin"))
	requireNoError(t, err)
	if info.Mode().Perm() != 0700 {
		t.Fatalf("recovered raw.bin mode: %v", info.Mode())
	}
	target, err := os.Readlink(filepath.Join(archive, "raw-link"))
	requireNoError(t, err)
	if target != "raw.bin" {
		t.Fatalf("recovered symlink target: %q", target)
	}
	repair := find(first, final.Task.ID, "repair")
	if repair.Action != "removed" || repair.Receipt == nil {
		t.Fatalf("repair checkout was not archived: %+v", repair)
	}
	assertFile(filepath.Join(repair.Receipt.Archive, "repair-note"), []byte("repair witness\n"))

	// A checkout can be recreated after Git removal and before SQLite settles.
	// Preserve both that new content and the original prepared archive.
	git(f.repo, "worktree", "add", "--quiet", finalPath, retry.Branch)
	requireNoError(t, os.WriteFile(filepath.Join(finalPath, "recreated.txt"), []byte("new checkout\n"), 0600))
	changed := find(cleanup(selected, true), final.Task.ID, "execution")
	if changed.Action != "keep" || changed.Reason != "checkout_changed_after_archive" || changed.Receipt == nil || *changed.Receipt != *retry.Receipt {
		t.Fatalf("cleanup lost a changed checkout or its prepared receipt: %+v", changed)
	}
	assertFile(filepath.Join(finalPath, "recreated.txt"), []byte("new checkout\n"))
	git(f.repo, "worktree", "remove", "--force", finalPath)

	// The missing-checkout retry can settle only while the prepared archive
	// can still be independently verified.
	finalReadme := filepath.Join(retry.Receipt.Archive, "README.md")
	savedReadme, err := os.ReadFile(finalReadme)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(finalReadme, []byte("damaged archive\n"), 0600))
	if damaged := find(cleanup(selected, true), final.Task.ID, "execution"); damaged.Action != "retry" || row(final.Task.ID).WorktreeState != "present" {
		t.Fatalf("damaged archive settled the pending receipt: %+v", damaged)
	}
	requireNoError(t, os.WriteFile(finalReadme, savedReadme, 0600))
	second := cleanup(selected, true)
	finished := find(second, final.Task.ID, "execution")
	if finished.Action != "removed" || *find(second, child.Task.ID, "execution").Receipt != *archived.Receipt ||
		finished.Receipt.Archive != retry.Receipt.Archive || row(final.Task.ID).WorktreeState != "removed" {
		t.Fatalf("retry did not settle with the original archive: %+v", second)
	}
	if _, err := os.Stat(childPath); !os.IsNotExist(err) {
		t.Fatalf("execution checkout survived removal: %v", err)
	}
	assertFile(filepath.Join(f.repo, "keep-main"), []byte("main\n"))
	assertFile(filepath.Join(otherPath, "keep-other"), []byte("other\n"))
	old := child.Artifact
	if got := git(f.repo, "show", string(old.Commit)+":delivered.txt"); string(got) != "original product\n" {
		t.Fatalf("old bound product was lost: %q", got)
	}
	if got := git(f.repo, "rev-parse", "refs/ato/cleanup/"+string(selected)+"/"+string(old.Commit)); strings.TrimSpace(string(got)) != string(old.Commit) {
		t.Fatalf("old product was not pinned: %q", got)
	}
	if diff := string(f.call(t, "project", "diff", string(child.Task.ID), "--stat")); !strings.Contains(diff, "delivered.txt") || strings.Contains(diff, "later.txt") {
		t.Fatalf("historical product diff changed after cleanup: %s", diff)
	}
	after := parent(selected)
	if after.Children[0].Artifact == nil || *after.Children[0].Artifact != *old {
		t.Fatalf("parent lost the original product binding: %+v", after.Children[0].Artifact)
	}

	// The other parent was running throughout cleanup. After STOP, its
	// matching receipt permits a preview. A stale generation is retained.
	requireNoError(t, os.Remove(hold))
	waitExit(parallel)
	clearSamples(parallel)
	insertSample(parallel, legacy(parallel, other))
	f.call(t, "stop", string(other))
	requireNoError(t, services.ParentEngine.TickLocal(ctx, other))
	waitExit(parallel)
	stopped := parent(other)
	stoppedNode := value[record.Object](t, stopped.Children[0].Document)
	descendants := record.Get[*ports.DescendantCleanup](stoppedNode, "descendant_cleanup")
	if descendants == nil || descendants.Coverage != "sampled" || descendants.Unverified != 0 {
		t.Fatalf("missing fixture STOP witness: %+v", descendants)
	}
	if entry := find(cleanup(other, false), parallel.Task.ID, "execution"); entry.Action != "archive_and_remove" {
		t.Fatalf("cleanup did not reuse the matching STOP witness: %+v", entry)
	}
	descendants.Generation++
	state = value[record.Object](t, stopped.Document)
	nodes = record.Get[map[string]record.Object](state, "nodes")
	requireNoError(t, nodes[parallel.Task.ChildName].Set("descendant_cleanup", descendants))
	requireNoError(t, state.Set("nodes", nodes))
	stale := stopped
	stale.Document, err = json.Marshal(state)
	requireNoError(t, err)
	requireNoError(t, services.Parents.SaveTransition(ctx, ports.ParentTransition{Before: stopped, After: stale}))
	if entry := find(cleanup(other, true), parallel.Task.ID, "execution"); entry.Action != "keep" || entry.Reason != "descendant_ownership_unverified" {
		t.Fatalf("cleanup removed a checkout with unverified STOP ownership: %+v", entry)
	}
	assertFile(filepath.Join(otherPath, "keep-other"), []byte("other\n"))
}
