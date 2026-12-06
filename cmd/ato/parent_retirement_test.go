package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"golang.org/x/sys/unix"
)

func TestLegacyParentRetirementCLI(t *testing.T) {
	f := newRuntimeCLI(t, fixtureWorkerOK)
	layout := host.LayoutFromEnv()
	ctx := t.Context()
	t.Setenv("GIT_OPTIONAL_LOCKS", "0")
	parents, err := sqlite.OpenParents(ctx, layout.TasksDB, contract.Codec{}, false)
	requireNoError(t, err)
	defer parents.Close()
	base := strings.TrimSpace(string(archiveGit(t, f.repo, "rev-parse", "HEAD")))
	tree := strings.TrimSpace(string(archiveGit(t, f.repo, "rev-parse", "HEAD^{tree}")))
	repoKey := filepath.Join(f.repo, ".git")
	specJSON := fmt.Sprintf(`{"base_ref":%q,"repo":%q,"schema_version":1,"worker_contract":{"acceptance":[]}}`, base, f.repo)
	p, err := parents.CreateParent(ctx, ports.ParentAdmission{Definition: ports.ParentDefinition{Document: ports.JSONDocument(fmt.Sprintf(
		`{"repo_root":%q,"repo_key":%q,"base_commit":%q,"max_parallel":1,"order":["child"],"parent":%s,"nodes":[{"id":"child","depends_on":[],"spec":%s}]}`,
		f.repo, repoKey, base, specJSON, specJSON))},
		Request: ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpSubmit, Key: "retire-fixture", Digest: "retire-fixture-digest"}})
	requireNoError(t, err)
	db := archiveDB(t, layout.TasksDB)
	workflowDB := archiveDB(t, sqlite.ParentPath(layout.TasksDB))
	state := value[record.Object](t, p.Document)
	nodes := record.Get[map[string]record.Object](state, "nodes")
	finalID := p.Final.Task.ID
	finalName := p.Final.Task.ChildName
	integrationID := record.StableTaskID(p.Task.ID, fmt.Sprintf("input/%s/2", finalName))
	integration, _ := archiveCheckout(t, f, integrationID, integrationID)
	var execution, childPath string
	var upstream record.Object
	var finalSample ports.DescendantObservation
	for i, member := range []ports.ChildSnapshot{p.Children[0], p.Final} {
		name, logical := member.Task.ChildName, member.Task.ID
		gen, physical := ports.Generation(0), logical
		if i == 1 {
			gen = 2
			physical = record.StableTaskID(p.Task.ID, fmt.Sprintf("execution/%s/%d", name, gen))
		}
		wt, spec := archiveCheckout(t, f, logical, physical)
		run := ports.RunID(fmt.Sprintf("run-%032x", i+1))
		product := record.Object{}
		for key, v := range map[string]any{"node": name, "task_id": logical, "generation": gen, "run_id": run,
			"product_id": "product-" + strings.Repeat(fmt.Sprintf("%d", i+1), 64), "commit": base, "tree": tree} {
			requireNoError(t, product.Set(key, v))
		}
		archiveSQL(t, db, `INSERT INTO tasks(id,repo_root,repo_key,base_commit,branch,worktree_path,spec_json,spec_sha256,origin_kind,status,
			active_run_id,product_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,'child_task','completed',?,?,1,1)`,
			logical, spec.Repo.Root, spec.Repo.Key, base, wt.Ref, wt.Path, string(spec.Document), spec.Digest, run, string(contractJSON(t, product)))
		archiveSQL(t, db, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?,?,'initial','settled','completed',1,2)`, run, logical)
		sample := ports.DescendantObservation{Version: 1, Parent: p.Task.ID, Task: logical, Run: run, Generation: gen,
			At: time.Unix(2, 0).UTC(), Partial: true}
		archiveSQL(t, db, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,2)`,
			logical, run, ports.DescendantObservationEvent, string(contractJSON(t, sample)))
		manifest := map[string]any{"initial_base": base, "base_commit": base, "input_tree": tree}
		if i == 0 {
			upstream, childPath = product, wt.Path
		} else {
			execution, finalSample = wt.Path, sample
			manifest["dependencies"] = []record.Object{upstream}
			manifest["integration"] = map[string]any{"id": integrationID, "repo_key": repoKey, "repo_root": f.repo,
				"base_commit": base, "worktree_path": integration.Path, "branch": integration.Ref, "worktree_state": "present"}
		}
		for key, v := range map[string]any{"state": "passed", "generation": gen, "run_id": run, "artifact": product, "manifest": manifest} {
			requireNoError(t, nodes[name].Set(key, v))
		}
	}
	requireNoError(t, state.Set("nodes", nodes))
	requireNoError(t, state.Set("status", "completed"))
	completed := p
	completed.Document = contractJSON(t, state)
	requireNoError(t, parents.SaveTransition(ctx, ports.ParentTransition{Before: p, After: completed}))
	parentID := string(p.Task.ID)
	conservative := value[ports.ParentCleanupReport](t, f.call(t, "project", "cleanup", parentID, "--confirm"))
	if len(conservative.Worktrees) != 3 {
		t.Fatalf("expected three legacy checkouts: %+v", conservative)
	}
	for _, w := range conservative.Worktrees {
		if w.Action != "keep" || w.Reason != "descendant_coverage_incomplete" {
			t.Fatalf("normal cleanup accepted a partial sample: %+v", w)
		}
	}

	archiveSQL(t, db, "PRAGMA user_version=7")
	// The maintenance CLI does not require the request ledger or its bootstrap.
	requireNoError(t, os.Remove(layout.RequestsDB))
	requireNoError(t, os.WriteFile(filepath.Join(integration.Path, "ignored.bin"), []byte{0, 0xff}, 0700))
	requireNoError(t, os.WriteFile(filepath.Join(integration.Path, ".gitignore"), []byte("ignored.bin\n"), 0600))
	requireNoError(t, os.Symlink("ignored.bin", filepath.Join(integration.Path, "local-link")))
	readme := filepath.Join(integration.Path, "README.md")
	requireNoError(t, os.WriteFile(readme, []byte("staged\n"), 0600))
	archiveGit(t, integration.Path, "add", "README.md")
	requireNoError(t, os.WriteFile(readme, []byte("working copy\n"), 0600))
	indexPath := strings.TrimSpace(string(archiveGit(t, integration.Path, "rev-parse", "--path-format=absolute", "--git-path", "index")))
	index, err := os.ReadFile(indexPath)
	requireNoError(t, err)
	var before string
	requireNoError(t, workflowDB.QueryRow("SELECT state_json FROM workflows WHERE id=?", p.Task.ID).Scan(&before))

	call := func(code ports.ErrorCode, tokens ...ports.SHA256) ports.ParentCleanupReport {
		t.Helper()
		args := []string{"--ato-cli-fixture", "project", "retire-worktrees", parentID}
		for _, token := range tokens {
			args = append(args, "--confirm", string(token))
		}
		cmd := exec.CommandContext(ctx, f.bin, args...)
		cmd.Dir = f.root
		raw, err := cmd.Output()
		reply := value[envelope.Result](t, raw)
		if reply.OK != (code == "") || reply.OK != (err == nil) || (!reply.OK && (reply.Error == nil || reply.Error.Code != code)) {
			t.Fatalf("retirement %q: %s (%v), want %s", tokens, raw, err, code)
		}
		if !reply.OK {
			return ports.ParentCleanupReport{}
		}
		return value[ports.ParentCleanupReport](t, reply.Data)
	}
	find := func(report ports.ParentCleanupReport, path string) ports.ParentCleanupWorktree {
		t.Helper()
		for _, w := range report.Worktrees {
			if w.Path == path {
				return w
			}
		}
		t.Fatalf("missing %s: %+v", path, report)
		return ports.ParentCleanupWorktree{}
	}
	preview := call("")
	ex, in := find(preview, execution), find(preview, integration.Path)
	if preview.Confirmed || ex.Kind != "execution" || in.Kind != "integration" || ex.Generation != 2 || in.Generation != 2 ||
		ex.RetirementToken == "" || in.RetirementToken == "" || ex.RetirementToken == in.RetirementToken {
		t.Fatalf("review failed to bind both checkouts in the same generation: %+v", preview)
	}
	var after string
	requireNoError(t, workflowDB.QueryRow("SELECT state_json FROM workflows WHERE id=?", p.Task.ID).Scan(&after))
	if before != after {
		t.Fatal("preview changed parent state")
	}
	assertRegistered := func(paths ...string) {
		t.Helper()
		list := string(archiveGit(t, f.repo, "worktree", "list", "--porcelain", "-z"))
		for _, path := range paths {
			_, err := os.Stat(path)
			requireNoError(t, err)
			if !strings.Contains(list, "worktree "+path+"\x00") {
				t.Fatalf("checkout registration lost for %s", path)
			}
		}
	}
	// Dependencies still describe the integration input, but they cannot
	// authorize removal after the manifest loses its checkout binding.
	archiveSQL(t, workflowDB, "UPDATE workflows SET state_json=json_remove(state_json,?) WHERE id=?",
		fmt.Sprintf("$.nodes.%q.manifest.integration", finalName), p.Task.ID)
	if got := find(call(""), integration.Path); got.Reason != "checkout_unverified" || got.RetirementToken != "" {
		t.Fatalf("integration checkout without a manifest binding was eligible: %+v", got)
	}
	call(ports.ErrBindingChanged, ex.RetirementToken, in.RetirementToken)
	assertRegistered(execution, integration.Path)
	archiveSQL(t, workflowDB, "UPDATE workflows SET state_json=? WHERE id=?", before, p.Task.ID)

	sleep := func(dir string) *exec.Cmd {
		t.Helper()
		p := exec.CommandContext(ctx, "/bin/sleep", "60")
		p.Dir = dir
		requireNoError(t, p.Start())
		t.Cleanup(func() { _ = p.Process.Kill(); _ = p.Wait() })
		return p
	}
	// These independently live users were absent from all run records.
	for _, dir := range []string{integration.Path, filepath.Dir(indexPath)} {
		user := sleep(dir)
		if got := find(call(""), integration.Path); got.Reason != "CLEANUP_BLOCKED: checkout_has_live_users" || got.RetirementToken != "" {
			t.Fatalf("live user in %s was missed: %+v", dir, got)
		}
		call(ports.ErrBindingChanged, ex.RetirementToken, in.RetirementToken)
		assertRegistered(execution, integration.Path)
		requireNoError(t, user.Process.Kill())
		_ = user.Wait()
	}
	if runtime.GOOS == "linux" {
		for _, user := range []struct{ arg, path string }{
			{"-test.run=^TestRetirementMappingFixture$", filepath.Join(integration.Path, "ignored.bin")},
			{"-test.run=^TestRetirementMappingFixture$", indexPath},
			{"-test.run=^TestRetirementThreadWriterFixture$", filepath.Join(integration.Path, "ignored.bin")},
			{"--ato-retirement-surviving-thread-fixture", filepath.Join(integration.Path, "ignored.bin")},
		} {
			// A second name exercises device and inode matching in procfs.
			outside := filepath.Join(f.root, "aliased file")
			requireNoError(t, os.Link(user.path, outside))
			_, stopUser := startRetirementCheckoutUser(t, f, user.arg, outside, 0)
			if got := find(call(""), integration.Path); got.Reason != "CLEANUP_BLOCKED: checkout_has_live_users" || got.RetirementToken != "" {
				t.Fatalf("%s of %s was missed: %+v", user.arg, user.path, got)
			}
			call(ports.ErrBindingChanged, ex.RetirementToken, in.RetirementToken)
			assertRegistered(execution, integration.Path)
			stopUser()
			if got := find(call(""), integration.Path); got.RetirementToken != in.RetirementToken {
				t.Fatalf("%s still blocked retirement after release: %+v", user.arg, got)
			}
			requireNoError(t, os.Remove(outside))
		}
	}

	saveSample := func(sample ports.DescendantObservation) {
		t.Helper()
		archiveSQL(t, db, "UPDATE events SET detail_json=? WHERE task_id=? AND run_id=? AND kind=?",
			string(contractJSON(t, sample)), sample.Task, sample.Run, ports.DescendantObservationEvent)
	}
	// Keep an exited group leader unreaped with a live member outside the checkouts.
	leader, reapLeader, releaseGroup := startRetirementGroup(t, f.root)
	checkActivity := func(wantReason string) {
		t.Helper()
		report := call("")
		for _, path := range []string{execution, integration.Path} {
			if got := find(report, path); got.Reason != wantReason || got.RetirementToken != "" {
				t.Fatalf("live process did not block %s with %s: %+v", path, wantReason, got)
			}
		}
		call(ports.ErrBindingChanged, ex.RetirementToken, in.RetirementToken)
		assertRegistered(execution, integration.Path)
	}
	checkEligible := func() {
		t.Helper()
		report := call("")
		if find(report, execution).RetirementToken != ex.RetirementToken || find(report, integration.Path).RetirementToken != in.RetirementToken {
			t.Fatalf("expected both reviewed checkouts to be eligible: %+v", report)
		}
	}
	if runtime.GOOS == "linux" {
		// The fixture has a zombie leader and a live thread, with no checkout
		// resources. Its PID is distinct from its process group ID.
		pid, stopUser := startRetirementCheckoutUser(t, f, "--ato-retirement-surviving-thread-fixture", "", leader.PID)
		inspect := platform.Inspector{}
		identity, err := inspect.Identify(ctx, pid)
		requireNoError(t, err)
		live := finalSample
		replaced := identity
		replaced.Birth = strings.Repeat("a", 64)
		live.Processes = []ports.ProcessIdentity{replaced}
		saveSample(live)
		checkEligible() // A reused PID and the checkout scan do not block.
		live.Processes[0] = identity
		saveSample(live)
		checkActivity("descendant_execution_unsettled")
		archiveSQL(t, db, "UPDATE runs SET pid=?,pid_identity=? WHERE id=?", pid, identity.Birth, finalSample.Run)
		checkActivity("member_execution_unsettled")
		members, err := inspect.Members(ctx, leader.PID)
		requireNoError(t, err)
		if !slices.Contains(members, identity) {
			t.Fatal("group enumeration omitted a process with a surviving thread")
		}
		stopUser()
		checkEligible() // The same sampled identity has now exited.
		archiveSQL(t, db, "UPDATE runs SET pid=NULL,pid_identity=NULL WHERE id=?", finalSample.Run)
		saveSample(finalSample)
	}

	sampledLeader := finalSample
	sampledLeader.Processes = []ports.ProcessIdentity{leader}
	saveSample(sampledLeader)
	checkActivity("descendant_execution_unsettled")
	saveSample(finalSample)

	archiveSQL(t, db, "UPDATE runs SET pid=?,pid_identity=? WHERE id=?", leader.PID, leader.Birth, finalSample.Run)
	checkActivity("member_execution_unsettled")
	archiveSQL(t, db, "UPDATE runs SET pid_identity=? WHERE id=?", strings.Repeat("a", 64), finalSample.Run)
	recycled := call("")
	if find(recycled, execution).RetirementToken != ex.RetirementToken || find(recycled, integration.Path).RetirementToken != in.RetirementToken {
		t.Fatalf("a reused PID attributed the new group to the run: %+v", recycled)
	}
	archiveSQL(t, db, "UPDATE runs SET pid=NULL,pid_identity=NULL WHERE id=?", finalSample.Run)
	archiveSQL(t, db, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
		VALUES(?,?,'run_launch_reserved','{}',2),(?,?,'runtime_run_owner','{}',2),(?,?,'run_launch_settled',?,2)`,
		finalID, finalSample.Run, finalID, finalSample.Run, finalID, finalSample.Run,
		string(contractJSON(t, ports.LaunchReceipt{State: ports.EffectApplied, Process: &leader})))
	checkActivity("member_execution_unsettled")
	reapLeader()
	checkActivity("executor_group_unverified")
	archiveSQL(t, db, "DELETE FROM events WHERE task_id=? AND run_id=? AND kind IN ('run_launch_reserved','runtime_run_owner','run_launch_settled')",
		finalID, finalSample.Run)
	saveSample(sampledLeader)
	checkActivity("descendant_group_unverified")
	archiveSQL(t, db, "UPDATE runs SET pid=?,pid_identity=? WHERE id=?", leader.PID, leader.Birth, finalSample.Run)
	checkActivity("executor_group_unverified")
	releaseGroup()
	checkEligible()
	archiveSQL(t, db, "UPDATE runs SET pid=NULL,pid_identity=NULL WHERE id=?", finalSample.Run)
	saveSample(finalSample)

	// A recorded live descendant blocks both checkouts even with its cwd elsewhere.
	descendant := sleep(f.root)
	pid, err := (platform.Inspector{}).Identify(ctx, descendant.Process.Pid)
	requireNoError(t, err)
	live := finalSample
	live.Processes = []ports.ProcessIdentity{pid}
	saveSample(live)
	if got := find(call(""), execution); got.Reason != "descendant_execution_unsettled" || got.RetirementToken != "" {
		t.Fatalf("recorded live descendant was missed: %+v", got)
	}
	wrong := finalSample
	wrong.Generation--
	saveSample(wrong)
	if got := find(call(""), integration.Path); got.Reason != "descendant_ownership_unverified" || got.RetirementToken != "" {
		t.Fatalf("mismatched sample was accepted: %+v", got)
	}
	saveSample(finalSample)
	requireNoError(t, descendant.Process.Kill())
	_ = descendant.Wait()
	archiveSQL(t, workflowDB, `UPDATE workflows SET status='running',state_json=json_set(state_json,'$.status','running') WHERE id=?`, p.Task.ID)
	call(ports.ErrCleanupBlocked, ex.RetirementToken, in.RetirementToken)
	archiveSQL(t, workflowDB, "UPDATE workflows SET status='completed',state_json=? WHERE id=?", before, p.Task.ID)
	archiveSQL(t, db, "UPDATE runs SET phase='running' WHERE id=?", finalSample.Run)
	if got := find(call(""), execution); got.Reason != "member_execution_unsettled" || got.RetirementToken != "" {
		t.Fatalf("unsettled current run was eligible: %+v", got)
	}
	archiveSQL(t, db, "UPDATE runs SET phase='settled' WHERE id=?", finalSample.Run)
	archiveSQL(t, workflowDB, "DELETE FROM workflow_tasks WHERE task_id=?", finalID)
	call(ports.ErrBindingChanged, in.RetirementToken)
	archiveSQL(t, workflowDB, "INSERT INTO workflow_tasks(task_id,workflow_id) VALUES(?,?)", finalID, p.Task.ID)

	// Hold the task lease so cleanup writes prepared but cannot begin removal.
	lockPath := filepath.Join(filepath.Dir(layout.TasksDB), "worktree-locks", string(finalID))
	requireNoError(t, os.MkdirAll(filepath.Dir(lockPath), 0700))
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	requireNoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	requireNoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	prepared := find(call("", ex.RetirementToken), execution)
	requireNoError(t, lock.Close())
	if prepared.Action != "retry" || prepared.Receipt == nil || prepared.Receipt.State != "prepared" {
		t.Fatalf("worktree lease did not interrupt prepared cleanup: %+v", prepared)
	}
	assertRegistered(execution, integration.Path)
	if got := find(call(""), execution); got.RetirementToken != ex.RetirementToken {
		t.Fatalf("unchanged source lost its prepared token: %+v", got)
	}
	note := filepath.Join(execution, "new-after-review")
	requireNoError(t, os.WriteFile(note, []byte("operator change\n"), 0600))
	call(ports.ErrBindingChanged, ex.RetirementToken, in.RetirementToken)
	assertRegistered(execution, integration.Path)
	ex = find(call(""), execution)
	if ex.RetirementToken == "" || ex.RetirementToken == prepared.RetirementToken || ex.Action != "archive_and_remove" {
		t.Fatalf("updated checkout cannot be reviewed again: %+v", ex)
	}
	archiveSQL(t, db, fmt.Sprintf(`CREATE TRIGGER retirement_fixture_fail BEFORE UPDATE OF worktree_state ON tasks
		WHEN NEW.worktree_state='removed' AND OLD.id='%s' BEGIN SELECT RAISE(ABORT, 'fixture lost removal settlement'); END`, finalID))
	first := call("", ex.RetirementToken, in.RetirementToken)
	pending, archived := find(first, execution), find(first, integration.Path)
	if len(first.Worktrees) != 2 || pending.Action != "retry" || pending.Receipt == nil || pending.Receipt.State != "prepared" ||
		archived.Action != "removed" || archived.Receipt == nil || archived.Receipt.State != "removed" {
		t.Fatalf("wrong partial settlement: %+v", first)
	}
	var schema int
	requireNoError(t, db.QueryRow("PRAGMA user_version").Scan(&schema))
	if schema != 7 {
		t.Fatalf("retirement changed task schema 7 to %d", schema)
	}
	// Retry the prepared receipt against schema 6 without notification tables.
	archiveSQL(t, db, "DROP TABLE notification_outbox; DROP TABLE notification_routes; PRAGMA user_version=6")
	archiveSQL(t, db, "UPDATE runs SET phase='running' WHERE id=?", finalSample.Run)
	child := find(call(""), childPath)
	call(ports.ErrBindingChanged, ex.RetirementToken, child.RetirementToken)
	_, err = os.Stat(childPath)
	requireNoError(t, err)
	archiveSQL(t, db, "UPDATE runs SET phase='settled' WHERE id=?", finalSample.Run)
	archiveSQL(t, db, "DROP TRIGGER retirement_fixture_fail")
	second := call("", ex.RetirementToken, in.RetirementToken)
	settled := find(second, execution)
	if settled.Action != "removed" || settled.RetirementToken != ex.RetirementToken || settled.Receipt == nil ||
		settled.Receipt.Archive != pending.Receipt.Archive || settled.Descendants[0].Coverage != "partial" ||
		!reflect.DeepEqual(find(second, integration.Path).Receipt, archived.Receipt) {
		t.Fatalf("retry changed the authorization or archive: %+v", second)
	}
	if len(settled.PriorRetirements) != 1 || !reflect.DeepEqual(settled.PriorRetirements[0], ports.ParentCleanupRetirement{
		Head: prepared.Head, Token: prepared.RetirementToken, Receipt: *prepared.Receipt,
	}) || settled.Receipt.Archive == prepared.Receipt.Archive {
		t.Fatalf("rearchiving lost the prior retirement receipt: %+v", settled)
	}
	if _, err := os.Stat(filepath.Join(prepared.Receipt.Archive, filepath.Base(note))); !os.IsNotExist(err) {
		t.Fatalf("the prior archive was changed: %v", err)
	}
	if got := string(archiveGit(t, prepared.Receipt.Archive, "rev-parse", "HEAD")); strings.TrimSpace(got) != string(prepared.Head) {
		t.Fatalf("the prior archive HEAD changed: %q", got)
	}
	for _, path := range []string{execution, integration.Path} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("selected checkout %s remained: %v", path, err)
		}
	}
	_, err = os.Stat(childPath)
	requireNoError(t, err)
	ignored, err := os.ReadFile(filepath.Join(archived.Receipt.Archive, "ignored.bin"))
	requireNoError(t, err)
	link, err := os.Readlink(filepath.Join(archived.Receipt.Archive, "local-link"))
	requireNoError(t, err)
	if !bytes.Equal(ignored, []byte{0, 0xff}) || link != "ignored.bin" {
		t.Fatal("retirement archive lost ignored data or symlink")
	}
	mode, err := os.Stat(filepath.Join(archived.Receipt.Archive, "ignored.bin"))
	requireNoError(t, err)
	archivedIndex, err := os.ReadFile(filepath.Join(archived.Receipt.Archive, ".git", "index"))
	requireNoError(t, err)
	working, err := os.ReadFile(filepath.Join(archived.Receipt.Archive, "README.md"))
	requireNoError(t, err)
	if mode.Mode().Perm() != 0700 || !bytes.Equal(archivedIndex, index) || string(working) != "working copy\n" ||
		string(archiveGit(t, archived.Receipt.Archive, "show", ":README.md")) != "staged\n" {
		t.Fatal("retirement archive lost the file mode, raw index, or one of the staged and working copies")
	}
	gotNote, err := os.ReadFile(filepath.Join(settled.Receipt.Archive, filepath.Base(note)))
	requireNoError(t, err)
	if string(gotNote) != "operator change\n" {
		t.Fatal("retirement archive lost the reviewed operator change")
	}

	// Model an interruption after the checkout vanished but before Git
	// unregistered it. Keep an unrelated prunable checkout in the same repo.
	child = find(call(""), childPath)
	childID := p.Children[0].Task.ID
	childLockPath := filepath.Join(filepath.Dir(lockPath), string(childID))
	childLock, err := os.OpenFile(childLockPath, os.O_CREATE|os.O_RDWR, 0600)
	requireNoError(t, err)
	t.Cleanup(func() { _ = childLock.Close() })
	requireNoError(t, unix.Flock(int(childLock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	childPrepared := find(call("", child.RetirementToken), childPath)
	requireNoError(t, childLock.Close())
	if childPrepared.Action != "retry" || childPrepared.Receipt == nil || childPrepared.Receipt.State != "prepared" ||
		childPrepared.Receipt.Registration == nil {
		t.Fatalf("missing prepared Git registration: %+v", childPrepared)
	}
	childAdmin := filepath.Join(repoKey, "worktrees", childPrepared.Receipt.Registration.Name)
	requireNoError(t, os.Rename(childPath, filepath.Join(f.root, "interrupted-checkout")))
	unrelated := filepath.Join(f.root, "unrelated-checkout")
	archiveGit(t, f.repo, "worktree", "add", "-b", "unrelated", unrelated)
	requireNoError(t, os.Rename(unrelated, unrelated+"-saved"))
	listed := func(path string) bool {
		t.Helper()
		list := string(archiveGit(t, f.repo, "worktree", "list", "--porcelain", "-z"))
		return strings.Contains(list, "worktree "+path+"\x00")
	}
	if !listed(childPath) || !listed(unrelated) {
		t.Fatal("fixture did not leave both prunable registrations")
	}

	// Identical Git pointers at the expected admin path cannot substitute
	// for the registration that was bound by the receipt.
	originalAdmin := filepath.Join(f.root, "original-admin")
	requireNoError(t, os.Rename(childAdmin, originalAdmin))
	requireNoError(t, os.Mkdir(childAdmin, 0700))
	for _, name := range []string{"HEAD", "gitdir", "commondir", "index"} {
		raw, err := os.ReadFile(filepath.Join(originalAdmin, name))
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(childAdmin, name), raw, 0600))
	}
	if got := find(call(""), childPath); got.Action != "keep" || got.RetirementToken != "" {
		t.Fatalf("replacement registration was eligible: %+v", got)
	}
	call(ports.ErrBindingChanged, child.RetirementToken)
	if !listed(childPath) || !listed(unrelated) {
		t.Fatal("rejected retry removed a Git registration")
	}
	requireNoError(t, os.Rename(childAdmin, filepath.Join(f.root, "replacement-admin")))
	requireNoError(t, os.Rename(originalAdmin, childAdmin))
	adminUser := sleep(childAdmin)
	if got := find(call(""), childPath); got.Reason != "CLEANUP_BLOCKED: checkout_has_live_users" {
		t.Fatalf("prunable registration had an undetected live user: %+v", got)
	}
	call(ports.ErrBindingChanged, child.RetirementToken)
	requireNoError(t, adminUser.Process.Kill())
	_ = adminUser.Wait()

	recovery := find(call(""), childPath)
	if recovery.Action != "finish_removal_receipt" || recovery.RetirementToken != child.RetirementToken || !listed(childPath) {
		t.Fatalf("prunable registration could not be reviewed safely: %+v", recovery)
	}
	archiveSQL(t, db, fmt.Sprintf(`CREATE TRIGGER retirement_fixture_fail BEFORE UPDATE OF worktree_state ON tasks
		WHEN NEW.worktree_state='removed' AND OLD.id='%s' BEGIN SELECT RAISE(ABORT, 'fixture lost quarantine settlement'); END`, childID))
	lost := find(call("", child.RetirementToken), childPath)
	if lost.Action != "retry" || lost.Receipt.State != "prepared" || listed(childPath) || !listed(unrelated) {
		t.Fatalf("interrupted quarantine affected the wrong registrations: %+v", lost)
	}
	archiveSQL(t, db, "DROP TRIGGER retirement_fixture_fail")
	recovered := find(call("", child.RetirementToken), childPath)
	if recovered.Action != "removed" || recovered.Receipt.QuarantinedRegistration == "" ||
		recovered.Receipt.Archive != childPrepared.Receipt.Archive || !listed(unrelated) {
		t.Fatalf("quarantine could not settle the same receipt: %+v", recovered)
	}
	parkedIndex, err := os.ReadFile(filepath.Join(recovered.Receipt.QuarantinedRegistration, "index"))
	requireNoError(t, err)
	recoveredIndex, err := os.ReadFile(filepath.Join(recovered.Receipt.Archive, ".git", "index"))
	requireNoError(t, err)
	if !bytes.Equal(parkedIndex, recoveredIndex) || !reflect.DeepEqual(find(call("", child.RetirementToken), childPath).Receipt, recovered.Receipt) {
		t.Fatal("retry lost registration data or changed the settled receipt")
	}

	for ledger, want := range map[*sql.DB]int{db: 6, workflowDB: 3} {
		var version int
		requireNoError(t, ledger.QueryRow("PRAGMA user_version").Scan(&version))
		if version != want {
			t.Fatalf("retirement changed the schema from %d to %d", want, version)
		}
	}
	var stored string
	requireNoError(t, db.QueryRow("SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind=?",
		finalID, finalSample.Run, ports.DescendantObservationEvent).Scan(&stored))
	if stored != string(contractJSON(t, finalSample)) {
		t.Fatal("retirement changed the historical descendant event")
	}
}

func startRetirementGroup(t *testing.T, dir string) (ports.ProcessIdentity, func(), func()) {
	t.Helper()
	ctx := t.Context()
	read, write, err := os.Pipe()
	requireNoError(t, err)
	defer read.Close()
	t.Cleanup(func() { _ = write.Close() })
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `/bin/cat <&3 >/dev/null & printf '%s\n' "$!"; read ready`)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{read}
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	requireNoError(t, err)
	stdin, err := cmd.StdinPipe()
	requireNoError(t, err)
	requireNoError(t, cmd.Start())
	t.Cleanup(func() { _ = stdin.Close(); _ = write.Close(); _ = cmd.Wait() })
	inspect := platform.Inspector{}
	leader, err := inspect.Identify(ctx, cmd.Process.Pid)
	requireNoError(t, err)
	requireNoError(t, stdin.Close())
	raw, err := io.ReadAll(stdout)
	requireNoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	requireNoError(t, err)
	survivor, err := inspect.Identify(ctx, pid)
	requireNoError(t, err)
	for deadline := time.Now().Add(3 * time.Second); ; {
		obs, err := inspect.Inspect(ctx, leader)
		requireNoError(t, err)
		if obs.Disposition == ports.ProcessExited && obs.GroupID != nil && *obs.GroupID == leader.PID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected exited group leader, observed %+v", obs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertSurvivingMember := func() {
		t.Helper()
		obs, err := inspect.Inspect(ctx, survivor)
		requireNoError(t, err)
		if obs.Disposition != ports.ProcessLive || obs.GroupID == nil || *obs.GroupID != leader.PID {
			t.Fatalf("expected a live group member, observed %+v", obs)
		}
	}
	assertSurvivingMember()
	reap := func() {
		t.Helper()
		_ = cmd.Wait() // The leader's read ended at EOF.
		obs, err := inspect.Inspect(ctx, leader)
		requireNoError(t, err)
		if obs.Disposition != ports.ProcessAbsent {
			t.Fatalf("expected a reaped group leader, observed %+v", obs)
		}
		assertSurvivingMember()
	}
	return leader, reap, func() {
		t.Helper()
		requireNoError(t, write.Close())
		for deadline := time.Now().Add(3 * time.Second); ; {
			obs, err := inspect.Inspect(ctx, survivor)
			requireNoError(t, err)
			if obs.Disposition == ports.ProcessAbsent || obs.Disposition == ports.ProcessExited {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected the surviving member to exit, observed %+v", obs)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func startRetirementCheckoutUser(t *testing.T, f runtimeCLI, arg, path string, group int) (int, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, f.bin, arg)
	cmd.Dir = f.root
	cmd.Env = append(os.Environ(), "ATO_TEST_RETIREMENT_CHECKOUT_FILE="+path)
	cmd.Stderr = os.Stderr
	if group != 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: group}
	}
	stdin, err := cmd.StdinPipe()
	requireNoError(t, err)
	stdout, err := cmd.StdoutPipe()
	requireNoError(t, err)
	requireNoError(t, cmd.Start())
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
	ready := bufio.NewScanner(stdout)
	if !ready.Scan() || ready.Text() != "ready" {
		t.Fatalf("%s did not start: %s (%v)", arg, ready.Text(), ready.Err())
	}
	return cmd.Process.Pid, func() {
		requireNoError(t, stdin.Close())
		requireNoError(t, cmd.Wait())
	}
}

func contractJSON(t *testing.T, v any) ports.JSONDocument {
	t.Helper()
	doc, err := json.Marshal(v)
	requireNoError(t, err)
	return doc
}
