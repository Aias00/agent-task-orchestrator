package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type fixtureOwner struct {
	ports.ProcessInspector
	birth string
}

func (f *fixtureOwner) Identify(_ context.Context, pid int) (ports.ProcessIdentity, error) {
	return ports.ProcessIdentity{PID: pid, Birth: f.birth}, nil
}

func fixtureReviewRun(t *testing.T, reviewer string) (*Local, context.Context, ports.RunRecord, *ports.ReviewerConfig, *fixtureOwner) {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	path := filepath.Join(home, "ato.db")
	if e := InitializeLocal(ctx, path); e != nil {
		t.Fatal(e)
	}
	owner := &fixtureOwner{birth: "fixture-owner"}
	s, e := OpenLocal(ctx, path, fixtureCodec{}, "fixture", false, owner)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	task := ports.TaskBinding{ID: fixtureTask, Kind: ports.StandaloneTask, Repository: ports.Repository{Root: home, Key: "/fixture/repo/.git"}}
	spec := ports.FrozenSpec{Base: "fixture-base", Digest: "fixture-digest", Document: record.Document(`{"worker_contract":{"acceptance":[]}}`)}
	const id ports.RunID = "fixture-run"
	current, e := s.CreateTask(ctx, ports.TaskCreation{
		Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: task}, Spec: spec,
			Worktree: &ports.Worktree{Path: home, Ref: "refs/heads/ato/" + string(task.ID)},
			Reviewer: &ports.ReviewerConfig{Document: record.Document(reviewer)}},
		Run: &ports.RunPreparation{Task: task, RunID: id, Kind: ports.RunInitial, Frozen: spec},
	})
	if e != nil {
		t.Fatal(e)
	}
	run, e := s.ClaimRun(ctx, ports.RunClaim{TaskID: task.ID, RunID: id, Identity: ports.ProcessIdentity{PID: os.Getpid(), Birth: owner.birth}})
	if e != nil {
		t.Fatal(e)
	}
	return s, ctx, run, current.Reviewer, owner
}

const (
	fixtureLaunchID = "12345678-1234-4234-9234-123456789abc"
	otherLaunchID   = "12345678-1234-4234-9234-123456789abd"
)

func fixtureACP(t *testing.T) (*Local, context.Context, ports.ACPDispatch, *fixtureOwner) {
	t.Helper()
	s, ctx, run, cfg, owner := fixtureReviewRun(t, `{"agent":{"kind":"codex_acpx"},"session_mode":"fresh_only"}`)
	i := ports.ACPIntent{RequestID: "fixture-acp", Binding: ports.ReviewerRequestBinding{Run: run.Binding, ConfigSHA: cfg.Digest, Round: 1},
		Bridge: record.Document(`{"pid":812,"birth":"fixture-bridge","launch_id":"` + otherLaunchID + `"}`)}
	var j ports.ACPJournal = s
	if e := j.BeginACP(ctx, i); e != nil {
		t.Fatal(e)
	}
	p := ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: 813, Birth: "fixture-launch"}, PGID: 813}
	if e := j.RecordACPLaunch(ctx, i, ports.ACPLaunchWitness{Process: p}); !record.Is(e, ports.ErrInvalidEvidence) {
		t.Fatalf("accepted launch without native ID: %v", e)
	}
	if e := j.RecordACPLaunch(ctx, i, ports.ACPLaunchWitness{Process: p, LaunchID: fixtureLaunchID}); e != nil {
		t.Fatal(e)
	}
	d := ports.ACPDispatch{Intent: i, Process: p, LaunchID: fixtureLaunchID, RecordID: "fixture-acp",
		Native: record.Document(`{"launch_id":"` + fixtureLaunchID + `","record_id":"fixture-acp","rpc_id":0}`)}
	return s, ctx, d, owner
}

func TestACPNativeLaunchDispatchAndReopen(t *testing.T) {
	s, ctx, d, _ := fixtureACP(t)
	var j ports.ACPJournal = s
	checkRecovery := func(storage ports.ACPJournal, dispatched bool) {
		t.Helper()
		r, e := storage.UnsettledACP(ctx, fixtureTask)
		if e != nil || r == nil || r.State != ports.EffectUnknown || r.Dispatch.LaunchID != fixtureLaunchID ||
			r.Dispatch.Process.Leader != d.Process.Leader || (r.Dispatch.RecordID == d.RecordID) != dispatched {
			t.Fatalf("unsettled launch: %+v, %v", r, e)
		}
	}
	checkRecovery(j, false)
	launch := ports.ACPDispatch{Intent: d.Intent, LaunchID: d.LaunchID, Process: d.Process}
	calls := 0
	if e := j.WithACPAck(ctx, launch, "launch", func(context.Context) error {
		calls++
		return nil
	}); e != nil || calls != 1 {
		t.Fatalf("launch ACK: calls=%d %v", calls, e)
	}
	foreign := d
	foreign.Native = record.Document(`{"launch_id":"` + otherLaunchID + `"}`)
	if e := j.AuthorizeACPDispatch(ctx, foreign); !record.Is(e, ports.ErrBindingChanged) {
		t.Fatalf("native ID mismatch: %v", e)
	}
	foreign.LaunchID = otherLaunchID
	if e := j.AuthorizeACPDispatch(ctx, foreign); !record.Is(e, ports.ErrBindingChanged) {
		t.Fatalf("stored launch ID mismatch: %v", e)
	}
	if e := j.AuthorizeACPDispatch(ctx, d); e != nil {
		t.Fatal(e)
	}
	if e := j.WithACPAck(ctx, foreign, "dispatch", func(context.Context) error {
		t.Error("ACK crossed native launch fence")
		return nil
	}); !record.Is(e, ports.ErrBindingChanged) {
		t.Fatalf("foreign launch ACK: %v", e)
	}
	if e := j.RecordACPReceipt(ctx, ports.ACPReceipt{Dispatch: foreign, State: ports.EffectApplied,
		Receipt: record.Document(`{"delivery":"finished"}`)}); !record.Is(e, ports.ErrBindingChanged) {
		t.Fatalf("foreign launch receipt: %v", e)
	}
	reopened, e := OpenLocal(ctx, s.path, fixtureCodec{}, "fixture", true)
	if e != nil {
		t.Fatal(e)
	}
	defer reopened.Close()
	checkRecovery(reopened, true)
	if e := j.RecordACPCleanup(ctx, d.Intent.RequestID, ports.ProcessLive, true); !record.Is(e, ports.ErrBindingChanged) {
		t.Fatalf("closed live launch: %v", e)
	}
	if e := j.RecordACPCleanup(ctx, d.Intent.RequestID, ports.ProcessExited, true); e != nil {
		t.Fatal(e)
	}
	checkRecovery(reopened, true)
}

func TestACPAckUsesCurrentOwnerAndStopAfterIntent(t *testing.T) {
	s, ctx, d, owner := fixtureACP(t)
	var j ports.ACPJournal = s
	write := func(context.Context) error {
		t.Error("ACK crossed owner or STOP fence")
		return nil
	}
	owner.birth = "reused-fixture-owner"
	if e := j.WithACPAck(ctx, d, "launch", write); !record.Is(e, ports.ErrBindingChanged) {
		t.Fatalf("stale owner ACK: %v", e)
	}
	owner.birth = string(d.Intent.Binding.Run.Owner)
	if e := s.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `CREATE TRIGGER fixture_stop_at_ack_intent AFTER INSERT ON events
			WHEN NEW.kind='acpx_ack_intent' BEGIN
				UPDATE tasks SET stop_requested=1,revision=revision+1 WHERE id=NEW.task_id;
			END`)
		return e
	}); e != nil {
		t.Fatal(e)
	}
	if e := j.WithACPAck(ctx, d, "launch", write); !record.Is(e, ports.ErrStopped) {
		t.Fatalf("STOP between intent and ACK: %v", e)
	}
}

func TestACPAckEvidenceInsertFaultCannotRepeatWrite(t *testing.T) {
	s, ctx, d, _ := fixtureACP(t)
	var j ports.ACPJournal = s
	if e := j.AuthorizeACPDispatch(ctx, d); e != nil {
		t.Fatal(e)
	}
	if e := s.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `CREATE TRIGGER fixture_fail_ack BEFORE INSERT ON events
			WHEN NEW.kind='acpx_ack' BEGIN SELECT RAISE(ABORT,'fixture failed ACK evidence insert'); END`)
		return e
	}); e != nil {
		t.Fatal(e)
	}
	calls := 0
	write := func(context.Context) error {
		calls++
		return nil
	}
	for range 2 {
		if e := j.WithACPAck(ctx, d, "dispatch", write); !record.Is(e, ports.ErrACPXDeliveryUnknown) {
			t.Fatalf("ACK outcome: %v", e)
		}
	}
	if calls != 1 {
		t.Fatalf("ACK callback count = %d", calls)
	}
	if r, e := j.UnsettledACP(ctx, fixtureTask); e != nil || r == nil || r.State != ports.EffectUnknown {
		t.Fatalf("ACK uncertainty lost: %+v %v", r, e)
	}
}

func TestCrossReviewSettlementWitnessAndAbort(t *testing.T) {
	s, ctx, run, cfg, _ := fixtureReviewRun(t, `{"cross_review":true,"policy":"all","checklist":[],"design_docs":[],"max_review_rounds":2,
		"members":[{"id":"agy","agent":{"kind":"agy"}},{"id":"codex","agent":{"kind":"codex"}}]}`)
	var v ports.VerificationTx = s
	b := ports.ReviewerRequestBinding{Run: run.Binding, Round: 1, Product: "product-fixture-fingerprint", ConfigSHA: cfg.Digest}
	g, e := v.BeginReviewGroup(ctx, ports.ReviewGroup{Binding: b, Config: *cfg})
	if e != nil {
		t.Fatal(e)
	}
	unchanged := ports.SHA256("fixture-tree")
	for _, phase := range []ports.ReviewPhase{ports.ReviewInitial, ports.ReviewResponse} {
		for _, m := range cfg.Members {
			member := g.Binding
			member.Run, member.Phase, member.MemberID = run.Binding, phase, &m.ID
			if e = v.StartReviewMember(ctx, member); e != nil {
				t.Fatal(e)
			}
			if e = v.SaveReviewMember(ctx, ports.ReviewReceipt{Binding: member, Result: ports.ReviewResult{
				OK: true, Verdict: &ports.ReviewVerdict{Verdict: "approve", Summary: "synthetic"}},
				Tripwire: &ports.MutationWitness{Before: unchanged, After: &unchanged, State: ports.ObservationWitnessed}}); e != nil {
				t.Fatal(e)
			}
		}
	}
	task, e := s.Task(ctx, fixtureTask)
	if e != nil {
		t.Fatal(e)
	}
	proof := ports.ReviewSettlementWitness{Product: ports.Product{ID: b.Product, Base: task.Spec.Base}, ExpectedTaskRevision: task.Revision}
	stale, changedProduct := proof, proof
	stale.ExpectedTaskRevision--
	changedProduct.Product.ID = "product-different"
	for _, witness := range []*ports.ReviewSettlementWitness{nil, &stale, &changedProduct} {
		if _, e = v.FinishReviewGroup(ctx, ports.GroupFinish{Group: g, Witness: witness}); !record.Is(e, ports.ErrProductChanged) {
			t.Fatalf("invalid witness settled group: %v", e)
		}
	}
	setFingerprint := func(fingerprint string) {
		t.Helper()
		if e := s.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "UPDATE review_groups SET product_fingerprint=? WHERE id=?", fingerprint, g.ID)
			return e
		}); e != nil {
			t.Fatal(e)
		}
	}
	setFingerprint("changed-fingerprint")
	if _, e = v.FinishReviewGroup(ctx, ports.GroupFinish{Group: g, Witness: &proof}); !record.Is(e, ports.ErrProductChanged) {
		t.Fatalf("stored fingerprint drift: %v", e)
	}
	setFingerprint("fixture-fingerprint")
	finished, e := v.FinishReviewGroup(ctx, ports.GroupFinish{Group: g, Witness: &proof})
	if e != nil || finished.State != "completed" || finished.Verdict == nil || finished.Verdict.Verdict != "approve" {
		t.Fatalf("host witness: %+v %v", finished, e)
	}
	b.Round++
	g, e = v.BeginReviewGroup(ctx, ports.ReviewGroup{Binding: b, Config: *cfg})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.RequestStop(ctx, ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &run.Binding.RunID}); e != nil {
		t.Fatal(e)
	}
	reason := ports.ErrStopped
	aborted, e := v.FinishReviewGroup(ctx, ports.GroupFinish{Group: g, AbortCode: &reason})
	if e != nil || aborted.State != "incomplete" || aborted.Verdict != nil {
		t.Fatalf("abort after STOP: %+v %v", aborted, e)
	}
}

func TestLegacyTaskAndRunProvenanceRoundTrip(t *testing.T) {
	s, ctx, old := fixtureLocal(t)
	if old.LegacySpecTimeoutSource != nil || old.LegacyReviewerSources != nil || old.LegacyReviewerSourcesRaw != nil {
		t.Fatalf("missing provenance was synthesized: %+v", old)
	}
	created := old
	created.Summary.Task.ID = "task-00000000000000000000000000000002"
	created.Spec.Document = record.Document(`{"worker_contract":{"acceptance":[],"timeout_seconds":600}}`)
	timeoutSource := "legacy_default"
	created.LegacySpecTimeoutSource = &timeoutSource
	created.LegacyReviewerSourcesRaw = record.Document(`{ "agy": "spec", "codex": null, "legacy_detail": {"version":2} }`)
	const id ports.RunID = "fixture-history"
	saved, e := s.CreateTask(ctx, ports.TaskCreation{Task: created, Run: &ports.RunPreparation{
		Task: created.Summary.Task, RunID: id, Kind: ports.RunInitial}})
	if e != nil || !record.Equal(saved.LegacySpecTimeoutSource, &timeoutSource) ||
		string(saved.LegacyReviewerSourcesRaw) != string(created.LegacyReviewerSourcesRaw) ||
		len(saved.LegacyReviewerSources) != 1 || saved.LegacyReviewerSources["agy"] != "spec" {
		t.Fatalf("task provenance: %+v %v", saved, e)
	}
	run, e := s.Run(ctx, id)
	if e != nil || run.LegacyTimeoutSeconds == nil || *run.LegacyTimeoutSeconds != 600 {
		t.Fatalf("historical frozen default for nullable run: %+v %v", run, e)
	}
	if e = s.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "UPDATE runs SET timeout_seconds=19,timeout_source='resume_override',worker_timed_out=1 WHERE id=?", id)
		return e
	}); e != nil {
		t.Fatal(e)
	}
	list, e := s.Runs(ctx, saved.Summary.Task.ID)
	if e != nil || len(list) != 1 || list[0].LegacyTimeoutSeconds == nil || *list[0].LegacyTimeoutSeconds != 19 {
		t.Fatalf("run history: %+v %v", list, e)
	}
	if e = s.read(ctx, func(tx *sql.Tx) error {
		var source string
		var timedOut bool
		e := tx.QueryRowContext(ctx, "SELECT timeout_source,worker_timed_out FROM runs WHERE id=?", id).Scan(&source, &timedOut)
		if e == nil && (source != "resume_override" || !timedOut) {
			t.Errorf("stored run provenance changed: %q %v", source, timedOut)
		}
		return e
	}); e != nil {
		t.Fatal(e)
	}
	created.Summary.Task.ID = "task-00000000000000000000000000000003"
	created.LegacyReviewerSourcesRaw = nil
	created.LegacyReviewerSources = map[string]string{"codex": "default"}
	typed, e := s.CreateTask(ctx, ports.TaskCreation{Task: created})
	if e != nil || string(typed.LegacyReviewerSourcesRaw) != `{"codex":"default"}` || typed.LegacyReviewerSources["codex"] != "default" {
		t.Fatalf("typed reviewer sources: %+v %v", typed, e)
	}
}

func TestLegacyCheckDiagnosticPreservesMissingNullAndReceipt(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	failed := -1
	for _, tc := range []struct {
		name string
		raw  ports.JSONDocument
		code *int
	}{
		{name: "sql-null"},
		{name: "json-null", raw: record.Document(`null`)},
		{name: "missing-returncode", raw: record.Document(`{ "command_index":1,"code":"PROCESS_ERROR" }`)},
		{name: "null-returncode", raw: record.Document(`{"command_index":1,"code":"PROCESS_ERROR","returncode":null}`)},
		{name: "partial-invocations", raw: record.Document(`{"invocations":[{"argv":["fixture"],"passed":true}]}`)},
		{name: "null-argument", raw: record.Document(`{"invocations":[{"argv":[null],"returncode":0,"passed":true}]}`)},
		{name: "failed", raw: record.Document(`{"command_index":1,"code":"PROCESS_ERROR","returncode":-1}`), code: &failed},
	} {
		if e := s.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,diagnostic_json,created_at)
				VALUES(?, 'legacy-run', ?, 'failed', ?, ?, 1)`, fixtureTask, tc.name, tc.name+"-receipt", record.Value(tc.raw))
			return e
		}); e != nil {
			t.Fatal(e)
		}
		rows, e := s.CurrentChecks(ctx, fixtureTask, nil)
		if e != nil || len(rows) == 0 {
			t.Fatalf("read check: %+v %v", rows, e)
		}
		c := rows[len(rows)-1]
		if c.Criterion != tc.name || string(c.RawDiagnostic) != string(tc.raw) || c.Proof.ReceiptID != tc.name+"-receipt" || c.Invocations != nil {
			t.Fatalf("legacy check mutated: %+v", c)
		}
		if tc.code == nil && c.Diagnostic != nil || tc.code != nil && (c.Diagnostic == nil || c.Diagnostic.ExitCode != *tc.code) {
			t.Fatalf("legacy diagnostic: %+v", c.Diagnostic)
		}
	}
	doc, e := checkDiagnostic(ports.CheckReceipt{Invocations: []ports.CheckInvocation{{Argv: []string{"fixture"}, ExitCode: 0, Passed: true}}})
	if e != nil || doc != `{"invocations":[{"argv":["fixture"],"returncode":0,"passed":true}]}` {
		t.Fatalf("new invocation wire: %s %v", doc, e)
	}
}

func TestACPReviewStatusUsesDurablePublicFields(t *testing.T) {
	s, ctx, d, _ := fixtureACP(t)
	run := d.Intent.Binding.Run.RunID
	status, err := s.ACPReviewStatus(ctx, fixtureTask, &run)
	if err != nil || status["delivery"] != "pending" || status["dispatch_recorded"] != false {
		t.Fatalf("live public status: %v %v", status, err)
	}
	if err = s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE acpx_reviews SET dispatch_json='{}',receipt_json=?,bridge_closed=1,cleanup='verified_gone'
			WHERE request_id=?`,
			`{"delivery":"finished","transport":"response","cancel_acknowledged":true,"session_id":"private"}`,
			d.Intent.RequestID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	status, err = s.ACPReviewStatus(ctx, fixtureTask, nil)
	if err != nil || status["delivery"] != "finished" || status["transport"] != "response" ||
		status["execution_cleanup_verified"] != true || status["session_id"] != nil || status["launch_id"] != nil {
		t.Fatalf("historical public status: %v %v", status, err)
	}
	ack, _ := status["cancel_acknowledged"].(*bool)
	if ack == nil || !*ack {
		t.Fatalf("cancel acknowledgement = %v", status["cancel_acknowledged"])
	}
}
