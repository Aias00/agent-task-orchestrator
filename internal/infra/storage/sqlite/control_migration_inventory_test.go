package sqlite

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Start from a real settlement, then change exactly one independent witness.
func TestMigrationVerificationExitEvidence(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"intact", ""},
		{"run owner", "UPDATE runs SET pid_identity='other'"},
		{"run pid", "UPDATE runs SET pid=pid+1"},
		{"executor missing", "UPDATE events SET detail_json=json_remove(detail_json,'$.executor') WHERE kind='verification_dispatch_resolved'"},
		{"executor pid", "UPDATE events SET detail_json=json_set(detail_json,'$.executor.PID',1) WHERE kind='verification_dispatch_resolved'"},
		{"child pid", "UPDATE events SET detail_json=json_set(detail_json,'$.process.PID',202) WHERE kind='verification_child_started'"},
		{"child identity missing", "UPDATE events SET detail_json=json_remove(detail_json,'$.process') WHERE kind='verification_child_started'"},
		{"child birth", "UPDATE events SET detail_json=json_set(detail_json,'$.child.Birth','other') WHERE kind='verification_dispatch_resolved'"},
		{"missing child", "UPDATE events SET detail_json=json_remove(detail_json,'$.child') WHERE kind='verification_dispatch_resolved'"},
		{"unrelated child", "UPDATE events SET detail_json=json_set(detail_json,'$.dispatch_id',0) WHERE kind='verification_child_started'"},
		{"unprotected product", "UPDATE events SET detail_json=json_set(detail_json,'$.exit_reason','PRODUCT_CHANGED') WHERE kind='verification_dispatch_resolved'"},
		{"unprotected guardrail", "UPDATE events SET detail_json=json_set(detail_json,'$.exit_reason','GUARDRAIL_VIOLATION') WHERE kind='verification_dispatch_resolved'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			f.claim(t, r2Run)
			set, _ := f.openChecks(t)
			must(t, f.RecordChild(f.ctx, f.run.Binding, &ports.ProcessIdentity{PID: 201, Birth: "child"}))
			stop := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &f.run.Binding.RunID}
			_, err := f.RequestStop(f.ctx, stop)
			must(t, err)
			must(t, f.SettleVerificationExit(f.ctx, ports.VerificationExit{Run: f.run.Binding,
				Dispatch: *set.Dispatch, Executor: *f.run.Executor, Reason: ports.ErrStopped}))
			must(t, f.SettleStop(f.ctx, stop, ports.ProcessExited))
			if tc.change != "" {
				f.execFixture(t, f.ctx, tc.change)
			}
			ledger, err := InspectMigrationLedger(f.ctx, f.path, "tasks")
			must(t, err)
			if tc.change == "" && len(ledger.Blockers) != 0 ||
				tc.change != "" && (len(ledger.Blockers) != 1 || ledger.Blockers[0].Kind != "open_dispatch") {
				t.Fatalf("unexpected migration blockers: %+v", ledger.Blockers)
			}
		})
	}
}

func TestMigrationVerificationChildExit(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	set, _ := f.openChecks(t)
	must(t, f.RecordChild(f.ctx, f.run.Binding, &ports.ProcessIdentity{PID: 201, Birth: "child"}))
	must(t, f.RecordChild(f.ctx, f.run.Binding, nil))
	stop := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &f.run.Binding.RunID}
	_, err := f.RequestStop(f.ctx, stop)
	must(t, err)
	must(t, f.SettleVerificationExit(f.ctx, ports.VerificationExit{Run: f.run.Binding,
		Dispatch: *set.Dispatch, Executor: *f.run.Executor, Reason: ports.ErrStopped}))
	must(t, f.SettleStop(f.ctx, stop, ports.ProcessExited))

	ledger, err := InspectMigrationLedger(f.ctx, f.path, "tasks")
	must(t, err)
	if len(ledger.Blockers) != 0 {
		t.Fatalf("matching child start, exit and receipt blocked migration: %+v", ledger.Blockers)
	}
	// The exit witness and receipt still agree, but the dispatch started a different process.
	f.execFixture(t, f.ctx, "UPDATE events SET detail_json=json_set(detail_json,'$.process.Birth','other') WHERE kind='verification_child_started'")
	ledger, err = InspectMigrationLedger(f.ctx, f.path, "tasks")
	must(t, err)
	if len(ledger.Blockers) != 1 || ledger.Blockers[0].Kind != "open_dispatch" {
		t.Fatalf("mismatched child start cleared dispatch: %+v", ledger.Blockers)
	}
}

func TestMigrationSavedCheckResult(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	set, _ := f.openChecks(t)
	for _, child := range []ports.ProcessIdentity{{PID: 201, Birth: "first"}, {PID: 202, Birth: "second"}} {
		must(t, f.RecordChild(f.ctx, f.run.Binding, &child))
		must(t, f.RecordChild(f.ctx, f.run.Binding, nil))
	}
	must(t, f.SaveChecks(f.ctx, set))
	_, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision, State: "blocked"})
	must(t, err)
	check := func(blocked bool) {
		t.Helper()
		ledger, err := InspectMigrationLedger(f.ctx, f.path, "tasks")
		must(t, err)
		if blocked && (len(ledger.Blockers) != 1 || ledger.Blockers[0].Kind != "open_dispatch") ||
			!blocked && len(ledger.Blockers) != 0 {
			t.Fatalf("want blocked=%t, got %+v", blocked, ledger.Blockers)
		}
	}
	check(false)
	// A valid second child must not erase conflicting evidence from the first.
	const first = `UPDATE events SET detail_json=json_set(detail_json,'$.process.PID',?)
		WHERE kind='verification_child_started' AND json_extract(detail_json,'$.process.Birth')='first'`
	f.execFixture(t, f.ctx, first, 999)
	check(true)
	f.execFixture(t, f.ctx, first, 201)
	// Older ledgers without runtime_run_owner still bind the dispatch to runs.
	f.execFixture(t, f.ctx, "DELETE FROM events WHERE kind='runtime_run_owner'")
	check(false)
	f.execFixture(t, f.ctx, "UPDATE runs SET pid_identity='other'")
	check(true)
}

// A worker can finish without ever dispatching a check or review. Use real
// ownership, dispatch and settlement receipts before altering a single witness.
func TestMigrationWorkerOnlySettlement(t *testing.T) {
	for _, state := range []ports.EffectState{ports.EffectApplied, ports.EffectRejected, ports.EffectNotIssued} {
		t.Run(string(state), func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			f.claim(t, r2Run)
			b := f.run.Binding
			snap, err := f.FreezeInputs(f.ctx, b)
			must(t, err)
			digest := contract.SHA256([]byte("worker-only"))
			dispatch, err := f.OpenDispatch(f.ctx, ports.DispatchIntent{Run: b, SpecSHA: f.task.Spec.Digest,
				Inputs: snap, CriteriaSHA: digest, ContractViewSHA: digest, PromptSHA: digest})
			must(t, err)
			must(t, f.ResolveDispatch(f.ctx, dispatch, state, nil))
			_, err = f.SettleRun(f.ctx, ports.RunOutcome{Run: b, ExpectedRevision: f.current(t).Revision, State: "blocked"})
			must(t, err)
			check := func(blocked bool) {
				t.Helper()
				ledger, err := InspectMigrationLedger(f.ctx, f.path, "tasks")
				must(t, err)
				if blocked && (len(ledger.Blockers) != 1 || ledger.Blockers[0].Kind != "open_dispatch" ||
					ledger.Blockers[0].ID != string(fixtureTask)) || !blocked && len(ledger.Blockers) != 0 {
					t.Errorf("want blocked=%t, got %+v", blocked, ledger.Blockers)
				}
			}
			check(false)
			const setRun = "UPDATE runs SET pid=?,pid_identity=? WHERE id=?"
			executor := f.run.Executor
			f.execFixture(t, f.ctx, setRun, executor.PID+1, executor.Birth, r2Run)
			check(true)
			f.execFixture(t, f.ctx, setRun, executor.PID, executor.Birth+"-stale", r2Run)
			check(true)
			f.execFixture(t, f.ctx, setRun, nil, nil, r2Run)
			check(true)
			f.execFixture(t, f.ctx, setRun, executor.PID, executor.Birth, r2Run)
			check(false)
			// A present but damaged claim is not an absent legacy receipt.
			var owner string
			must(t, f.reader.QueryRowContext(f.ctx, "SELECT detail_json FROM events WHERE kind='runtime_run_owner'").Scan(&owner))
			const setOwner = "UPDATE events SET detail_json=? WHERE kind='runtime_run_owner'"
			f.execFixture(t, f.ctx, setOwner, "")
			check(true)
			// A permissive JSON decoder would keep only the last (matching) PID.
			f.execFixture(t, f.ctx, setOwner, `{"pid":0,`+strings.TrimPrefix(owner, "{"))
			check(true)
			f.execFixture(t, f.ctx, setOwner, owner)
			check(false)
			f.execFixture(t, f.ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
				SELECT task_id,run_id,kind,detail_json,created_at FROM events WHERE kind='runtime_run_owner'`)
			check(true)
			// Older ledgers may not have emitted a separate executor receipt.
			f.execFixture(t, f.ctx, "DELETE FROM events WHERE kind='runtime_run_owner'")
			check(false)
		})
	}
}

// All verification receipt shapes must reject contradictions in the same execution history.
func TestMigrationVerificationSettlement(t *testing.T) {
	const checks = `{"source":"checks","attempt":2,"owner":"a"}`
	const review = `{"source":"reviewer","attempt":2,"owner":"a","round":1,"member_id":"b","phase":"initial"}`
	for _, proof := range []struct {
		name, opened, result string
		requiresCleanup      bool
	}{
		{"checks", checks, `{"dispatch_id":10,"source":"checks","passed":true}`, true},
		{"failed checks", checks, `{"dispatch_id":10,"source":"checks","passed":false}`, true},
		{"review", review, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1,"member_id":"b","phase":"initial"}`, true},
		{"exit", checks, `{"dispatch_id":10,"source":"checks","attempt":2,"owner":"a","executor":{"PID":101,"Birth":"a"},"child":{"PID":201,"Birth":"c"},"exit_reason":"STOPPED"}`, false},
		{"recovery", review, `{"reconciled_event_id":10}`, false},
	} {
		t.Run(proof.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, change string
				blocked      bool
			}{
				{"intact", "", false},
				{"run owner", "UPDATE runs SET pid_identity='stale'", true},
				{"dispatch owner", "UPDATE events SET detail_json=json_set(detail_json,'$.owner','stale') WHERE id=10", true},
				{"runtime owner", "UPDATE events SET detail_json=json_set(detail_json,'$.startup_identity','stale') WHERE id=9", true},
				{"run pid", "UPDATE runs SET pid=102", true},
				{"missing executor", "UPDATE runs SET pid=NULL,pid_identity=NULL", true},
				{"child pid", "UPDATE events SET detail_json=json_set(detail_json,'$.process.PID',202) WHERE id=11", true},
				{"child birth", "UPDATE events SET detail_json=json_set(detail_json,'$.process.Birth','stale') WHERE id=12", true},
				{"duplicate start", "UPDATE events SET kind='verification_child_started' WHERE id=12", true},
				{"duplicate exit", "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) SELECT task_id,run_id,kind,detail_json,created_at FROM events WHERE id=12", true},
				{"missing start", "DELETE FROM events WHERE id=11", true},
				{"missing exit", "DELETE FROM events WHERE id=12", proof.requiresCleanup},
				{"unrelated exit", "UPDATE events SET detail_json=json_set(detail_json,'$.dispatch_id',1) WHERE id=12", true},
				{"sequential children", "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) SELECT task_id,run_id,kind,json_set(detail_json,'$.process.PID',202),created_at FROM events WHERE id IN (11,12) ORDER BY id", proof.name == "exit"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s, ctx, _ := fixtureLocal(t)
					const run = "run-00000000000000000000000000000010"
					s.execFixture(t, ctx, `INSERT INTO runs(id,task_id,kind,phase,pid,pid_identity,outcome,created_at,settled_at)
						VALUES(?,?,'initial','settled',101,'a','blocked',1,5)`, run, fixtureTask)
					s.execFixture(t, ctx, `INSERT INTO events(id,task_id,run_id,kind,detail_json,created_at)
						VALUES(9,?1,?2,'runtime_run_owner','{"pid":101,"startup_identity":"a"}',1),
						(10,?1,?2,'verification_dispatch_open',?3,2),
						(11,?1,?2,'verification_child_started','{"dispatch_id":10,"process":{"PID":201,"Birth":"c"}}',3),
						(12,?1,?2,'verification_child_exited','{"dispatch_id":10,"process":{"PID":201,"Birth":"c"}}',4)`,
						fixtureTask, run, proof.opened)
					if tc.change != "" {
						s.execFixture(t, ctx, tc.change)
					}
					s.execFixture(t, ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
						VALUES(?,?,'verification_dispatch_resolved',?,5)`, fixtureTask, run, proof.result)
					ledger, err := InspectMigrationLedger(ctx, s.path, "tasks")
					must(t, err)
					if tc.blocked && (len(ledger.Blockers) != 1 || ledger.Blockers[0].Kind != "open_dispatch") ||
						!tc.blocked && len(ledger.Blockers) != 0 {
						t.Fatalf("want blocked=%t, got %+v", tc.blocked, ledger.Blockers)
					}
				})
			}
		})
	}
}

func TestMigrationProtectedExit(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	base := strings.Repeat("1", 40)
	manifest := `{"base_commit":"` + base + `","files":[{"path":"check.sh","mode":"100644","sha256":"` + strings.Repeat("2", 64) + `"}]}`
	files, err := contract.ReadCheckFileManifest([]byte(manifest))
	must(t, err)
	doc, err := contract.Encode(map[string]any{
		"schema_version": 1, "repo": task.Summary.Task.Repository.Root, "repo_key": task.Summary.Task.Repository.Key,
		"base_ref": base, "frozen_check_files": json.RawMessage(manifest),
	})
	must(t, err)
	digest := contract.SHA256(doc)
	s.execFixture(t, ctx, "UPDATE tasks SET base_commit=?,spec_json=?,spec_sha256=?", base, string(doc), digest)
	const run = "run-00000000000000000000000000000010"
	s.execFixture(t, ctx, `INSERT INTO runs(id,task_id,kind,phase,pid,pid_identity,outcome,created_at,settled_at)
		VALUES(?,?,'initial','settled',101,'a','blocked',1,4)`, run, fixtureTask)
	s.execFixture(t, ctx, `INSERT INTO events(id,task_id,run_id,kind,detail_json,created_at)
		VALUES(10,?1,?2,'verification_dispatch_open','{}',2),
		(11,?1,?2,'verification_dispatch_resolved','{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"PRODUCT_CHANGED","owner":"a","executor":{"PID":101,"Birth":"a"},"child":null}',3)`, fixtureTask, run)
	for _, tc := range []struct {
		spec, manifest ports.SHA256
		blocked        bool
	}{
		{digest, files.Digest, false},
		{files.Digest, files.Digest, true},
		{digest, digest, true},
		{digest, "", true},
	} {
		s.execFixture(t, ctx, `UPDATE events SET detail_json=json_object('source','checks','attempt',2,'owner','a',
			'check_binding',json_object('version',1,'spec_sha256',?,'check_files_sha256',?)) WHERE id=10`, tc.spec, tc.manifest)
		ledger, err := InspectMigrationLedger(ctx, s.path, "tasks")
		must(t, err)
		if tc.blocked != (len(ledger.Blockers) > 0) {
			t.Fatalf("binding %+v yielded %+v", tc, ledger.Blockers)
		}
	}
}

func TestMigrationDispatchReceipts(t *testing.T) {
	const checks = `{"attempt":2,"source":"checks","owner":"a","owner_epoch":7}`
	const review = `{"attempt":2,"source":"reviewer","round":1,"member_id":"a","phase":"initial","owner":"b","owner_epoch":7}`
	for _, tc := range []struct {
		name, kind, opened, receipt string
		blocked                     bool
	}{
		{"recovery with attempt", "verification", checks, `{"reconciled_event_id":10,"attempt":2}`, false},
		{"recovery wrong attempt", "verification", checks, `{"reconciled_event_id":10,"attempt":1}`, true},
		{"recovery stale owner", "verification", checks, `{"reconciled_event_id":10,"owner_epoch":6}`, true},
		{"recovery null epoch", "verification", checks, `{"reconciled_event_id":10,"owner_epoch":null}`, true},
		{"recovery mixed with result", "verification", checks, `{"reconciled_event_id":10,"passed":true}`, true},
		{"bound exit", "verification", `{"attempt":2,"source":"checks","owner":"a"}`, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"CHECKS_FAILED","owner":"a","executor":{"PID":101,"Birth":"a"},"child":null}`, false},
		{"bound exit without executor", "verification", checks, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"CHECKS_FAILED","owner":"a","owner_epoch":7}`, true},
		{"wrong epoch", "verification", checks, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"CHECKS_FAILED","owner":"a","owner_epoch":6}`, true},
		{"wrong owner", "verification", checks, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"STOPPED","owner":"b","owner_epoch":7}`, true},
		{"missing owner", "verification", checks, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"STOPPED"}`, true},
		{"missing exit epoch", "verification", checks, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"CHECKS_FAILED","owner":"a"}`, true},
		{"epoch without owner", "verification", `{"attempt":2,"source":"checks","owner_epoch":7}`, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"CHECKS_FAILED","owner_epoch":7}`, true},
		{"exit mixed with binding", "verification", checks, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"CHECKS_FAILED","owner":"a","owner_epoch":7,"check_binding":{"generation":1}}`, true},
		{"check empty owner", "verification", checks, `{"dispatch_id":10,"source":"checks","passed":true,"owner":""}`, true},
		{"check null dispatch owner", "verification", `{"source":"checks","attempt":2,"owner":null}`, `{"dispatch_id":10,"source":"checks","passed":true}`, true},
		{"review empty dispatch owner", "verification", `{"source":"reviewer","attempt":2,"round":1,"owner":""}`, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1}`, true},
		{"check explicit null epoch", "verification", checks, `{"dispatch_id":10,"source":"checks","passed":true,"owner_epoch":null}`, true},
		{"bound review", "verification", review, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1,"member_id":"a","phase":"initial"}`, false},
		{"wrong reviewer", "verification", review, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1,"member_id":"b","phase":"initial"}`, true},
		{"wrong phase", "verification", review, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1,"member_id":"a","phase":"response"}`, true},
		{"missing member", "verification", review, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1,"phase":"initial"}`, true},
		{"missing phase", "verification", review, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1,"member_id":"a"}`, true},
		{"review null epoch", "verification", review, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1,"member_id":"a","phase":"initial","owner_epoch":null}`, true},
		{"single reviewer", "verification", `{"attempt":2,"source":"reviewer","round":1,"member_id":null,"phase":"initial"}`, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1,"member_id":null,"phase":"initial"}`, false},
		{"missing attempt", "verification", review, `{"dispatch_id":10,"source":"reviewer","round":1,"member_id":"a","phase":"initial"}`, true},
		{"reviewer exit", "verification", `{"attempt":2,"source":"reviewer","round":1,"member_id":"a","phase":"initial","owner":"b"}`, `{"dispatch_id":10,"source":"reviewer","attempt":2,"exit_reason":"REVIEW_EXECUTION_ERROR","owner":"b","executor":{"PID":101,"Birth":"b"},"child":null}`, false},
		{"reviewer exit without executor", "verification", review, `{"dispatch_id":10,"source":"reviewer","attempt":2,"exit_reason":"REVIEW_EXECUTION_ERROR","owner":"b","owner_epoch":7}`, true},
		{"reviewer stale exit", "verification", review, `{"dispatch_id":10,"source":"reviewer","attempt":2,"exit_reason":"REVIEW_EXECUTION_ERROR","owner":"b","owner_epoch":8}`, true},
		{"mixed result and exit", "verification", checks, `{"dispatch_id":10,"source":"checks","attempt":2,"passed":true,"exit_reason":"CHECKS_FAILED","owner":"a","owner_epoch":7}`, true},
		{"wrong check binding", "verification", `{"attempt":2,"source":"checks","check_binding":{"generation":1}}`, `{"dispatch_id":10,"source":"checks","passed":true,"check_binding":{"generation":0}}`, true},
		{"matching check binding", "verification", `{"attempt":2,"source":"checks","check_binding":{"generation":1,"version":1}}`, `{"dispatch_id":10,"source":"checks","passed":true,"check_binding":{"version":1,"generation":1}}`, false},
		{"applied", "worker", `{"attempt":2}`, `{"dispatch_id":10,"state":"applied"}`, false},
		{"not issued", "worker", `{"attempt":2}`, `{"dispatch_id":10,"state":"not_issued"}`, false},
		{"rejected", "worker", `{"attempt":2}`, `{"dispatch_id":10,"state":"rejected"}`, false},
		{"prepared", "worker", `{"attempt":2}`, `{"dispatch_id":10,"state":"prepared"}`, true},
		{"unknown", "worker", `{"attempt":2}`, `{"dispatch_id":10,"state":"unknown"}`, true},
		{"missing state", "worker", `{"attempt":2}`, `{"dispatch_id":10}`, true},
		{"wrong attempt", "worker", `{"attempt":2}`, `{"dispatch_id":10,"attempt":1,"state":"applied"}`, true},
		{"checks", "verification", `{"attempt":2,"source":"checks"}`, `{"dispatch_id":10,"source":"checks","passed":false}`, false},
		{"review", "verification", `{"attempt":2,"source":"reviewer","round":1}`, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":1}`, false},
		{"exit", "verification", `{"attempt":2,"source":"checks"}`, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"STOPPED"}`, false},
		{"missing verification result", "verification", `{"attempt":2,"source":"checks"}`, `{"dispatch_id":10,"source":"checks"}`, true},
		{"unknown exit", "verification", `{"attempt":2,"source":"checks"}`, `{"dispatch_id":10,"source":"checks","attempt":2,"exit_reason":"unknown"}`, true},
		{"wrong source", "verification", `{"attempt":2,"source":"checks"}`, `{"dispatch_id":10,"source":"reviewer","attempt":2,"exit_reason":"STOPPED"}`, true},
		{"wrong review attempt", "verification", `{"attempt":2,"source":"reviewer","round":1}`, `{"dispatch_id":10,"source":"reviewer","attempt":3,"round":1}`, true},
		{"wrong review round", "verification", `{"attempt":2,"source":"reviewer","round":1}`, `{"dispatch_id":10,"source":"reviewer","attempt":2,"round":2}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _ := fixtureLocal(t)
			const run = "run-00000000000000000000000000000010"
			s.execFixture(t, ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
				VALUES(?,?,'initial','settled','blocked',1,4)`, run, fixtureTask)
			s.execFixture(t, ctx, `UPDATE runs SET pid=101,pid_identity=json_extract(?1,'$.owner')
				WHERE json_extract(?1,'$.owner') IS NOT NULL`, tc.opened)
			s.execFixture(t, ctx, `INSERT INTO events(id,task_id,run_id,kind,detail_json,created_at)
				VALUES(10,?1,?2,?3,?4,2),(11,?1,?2,?5,?6,3)`, fixtureTask, run,
				tc.kind+"_dispatch_open", tc.opened, tc.kind+"_dispatch_resolved", tc.receipt)
			ledger, err := InspectMigrationLedger(ctx, s.path, "tasks")
			must(t, err)
			if tc.blocked {
				if len(ledger.Blockers) != 1 || ledger.Blockers[0].Kind != "open_dispatch" {
					t.Fatalf("expected an open dispatch, got %+v", ledger.Blockers)
				}
			} else if len(ledger.Blockers) != 0 {
				t.Fatalf("valid receipt did not settle dispatch: %+v", ledger.Blockers)
			}
		})
	}
}
