package host

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type stallScope struct {
	target ports.TaskBinding
	reads  int
	revoke bool
	onRead func(int)
}

func (a *stallScope) Authorize(ctx context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if a.reads > 0 && a.revoke || r.Operation != ports.OpEvidence || r.Task == nil || r.Task.TaskID != a.target.ID {
		return ports.AuthorizedScope{}, &ports.APIError{Code: ports.ErrForbidden}
	}
	a.reads++
	if a.onRead != nil {
		a.onRead(a.reads)
	}
	return ports.AuthorizedScope{Task: &a.target}, nil
}

func TestStallEvidenceExactReadOnly(t *testing.T) {
	q, row := newCheckWaitFixture(t, checkWaitInspector{})
	ctx := t.Context()
	target := row.Summary.Task
	scope := &stallScope{target: target}
	q.Auth = scope
	kind := ports.EvidenceStallDiagnosis
	req := ports.EvidenceRequest{Section: &kind, Target: ports.TaskTarget{TaskID: target.ID}}
	first := prepareCheckWaitRun(t, q, row, checkWaitRun, ports.RunInitial, true)
	row, err := q.Store.Task(ctx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	settleCheckWaitRun(t, q, row, first)
	before, err := q.Store.ReadStallSnapshot(ctx, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	var last []byte
	for range 3 {
		result, err := q.Evidence(ctx, auth.LocalCaller(), req)
		if err != nil {
			t.Fatal(err)
		}
		var view struct {
			Diagnosis task.StallDiagnosis `json:"stall_diagnosis"`
		}
		if json.Unmarshal(result.Document, &view) != nil || view.Diagnosis.Binding.Run != checkWaitRun || view.Diagnosis.Historical || view.Diagnosis.Binding.Revision == nil {
			t.Fatalf("wrong target %s", result.Document)
		}
		if last != nil && !bytes.Equal(last, result.Document) {
			t.Fatal("unstable observation")
		}
		last = result.Document
	}
	if err := q.Store.CheckStallVersion(ctx, target.ID, before.Version); err != nil {
		t.Fatal(err)
	}
	absent := ports.RunID("run-" + strings.Repeat("f", 32))
	req.Run = &absent
	if _, err := q.Evidence(ctx, auth.LocalCaller(), req); err == nil {
		t.Fatal("substituted active run")
	}
	row, err = q.Store.Task(ctx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	next := ports.RunID("run-" + strings.Repeat("a", 32))
	prepareCheckWaitRun(t, q, row, next, ports.RunResume, false)
	if err := q.Store.CheckStallVersion(ctx, target.ID, before.Version); err == nil {
		t.Fatal("accepted obsolete revision")
	}
	prior := ports.RunID(checkWaitRun)
	req.Run = &prior
	history, err := q.Evidence(ctx, auth.LocalCaller(), req)
	if err != nil || !bytes.Contains(history.Document, []byte(`"historical":true`)) || bytes.Contains(history.Document, []byte(next)) {
		t.Fatalf("history %s %v", history.Document, err)
	}
}

func TestStallReloadOnConcurrentRunChange(t *testing.T) {
	q, row := newCheckWaitFixture(t, checkWaitInspector{})
	target := row.Summary.Task
	section := ports.EvidenceStallDiagnosis
	scope := &stallScope{target: target, onRead: func(n int) {
		if n == 2 {
			prepareCheckWaitRun(t, q, row, checkWaitRun, ports.RunInitial, false)
		}
	}}
	q.Auth = scope
	req := ports.EvidenceRequest{Section: &section, Target: ports.TaskTarget{TaskID: target.ID}}
	result, err := q.Evidence(t.Context(), auth.LocalCaller(), req)
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrBindingChanged || len(result.Document) > 0 {
		t.Fatalf("returned mixed result %s %v", result.Document, err)
	}
}

func TestStallRecheckAuthorization(t *testing.T) {
	q, row := newCheckWaitFixture(t, checkWaitInspector{})
	target := row.Summary.Task
	section := ports.EvidenceStallDiagnosis
	scope := &stallScope{target: target, revoke: true}
	q.Auth = scope
	result, err := q.Evidence(t.Context(), auth.LocalCaller(), ports.EvidenceRequest{Section: &section, Target: ports.TaskTarget{TaskID: target.ID}})
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrForbidden || len(result.Document) > 0 {
		t.Fatalf("authorization leaked %s %v", result.Document, err)
	}
}

func TestStallExecutionOwnership(t *testing.T) {
	ctx := t.Context()
	q, row := newCheckWaitFixture(t, checkWaitInspector{})
	id := row.Summary.Task.ID
	run := prepareCheckWaitRun(t, q, row, checkWaitRun, ports.RunInitial, true)
	read := func() task.StallObservation {
		t.Helper()
		o, e := q.stallObservation(ctx, row.Summary.Task, nil)
		if e != nil {
			t.Fatal(e)
		}
		return o
	}
	initial := read()
	if initial.Facts.Uncertainty != "" {
		t.Fatal("claimed active executor is unknown")
	}

	owner := map[string]any{"pid": run.Executor.PID, "startup_identity": run.Executor.Birth, "schema_version": ports.LocalSchemaVersion, "handover_protocol": ports.RuntimeHandoverVersion, "execution_policy": ports.ObserverOnly}
	db, err := sql.Open("sqlite", filepath.Join(row.Summary.Task.Repository.Root, "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	appendEvent := func(kind string, args any) {
		t.Helper()
		raw, e := json.Marshal(args)
		if e != nil {
			t.Fatal(e)
		}
		_, e = db.ExecContext(ctx, "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,0)", id, run.Binding.RunID, kind, string(raw))
		if e != nil {
			t.Fatal(e)
		}
	}
	owner["startup_identity"] = "unverified"
	appendEvent("runtime_run_owner", owner)
	unowned := read()
	if unowned.Facts.Uncertainty != ports.ErrExecutionUnknown || task.DiagnoseStall(unowned.Facts).Category != "reconcile_first" {
		t.Fatal("executor not proven")
	}
	view, err := presentation.StallView(row.Summary.Task, unowned, nil)
	if err != nil || !bytes.Contains(view.Document, []byte(`"exportable":false`)) || bytes.Contains(view.Document, []byte("takeover_text")) {
		t.Fatal("unverified executor exported")
	}
	owner["startup_identity"] = run.Executor.Birth
	appendEvent("runtime_run_owner", owner)
	for _, source := range []string{"worker", "checks", "reviewer"} {
		kind := "verification_dispatch_open"
		if source == "worker" {
			kind = "worker_dispatch_open"
		}
		appendEvent(kind, map[string]any{"attempt": 1, "source": source})
		open, err := q.Store.ExecutionUncertainty(ctx, id, &run.Binding.RunID)
		if err != nil || open["dispatch_kind"] != kind {
			t.Fatalf("dispatch fixture %s not open: %v %v", kind, open, err)
		}
		o := read()
		if o.Facts.Uncertainty != "" || task.DiagnoseStall(o.Facts).Category == "reconcile_first" {
			t.Fatalf("%s treated as unknown: %+v", kind, o)
		}
	}
	appendEvent("verification_dispatch_resolved", map[string]any{})
	owner["startup_identity"] = "lost"
	appendEvent("runtime_run_owner", owner)
	detached := read()
	closed, err := q.Store.ExecutionUncertainty(ctx, id, &run.Binding.RunID)
	if err != nil || closed != nil {
		t.Fatalf("expected closed dispatch: %v %v", closed, err)
	}
	if detached.Facts.Uncertainty != ports.ErrExecutionUnknown || task.DiagnoseStall(detached.Facts).Category != "reconcile_first" {
		t.Fatal("closed dispatch obscured ownership loss")
	}
	owner["startup_identity"] = run.Executor.Birth
	appendEvent("runtime_run_owner", owner)
	restored := read()
	if restored.Facts.Uncertainty != "" {
		t.Fatal("stale unknown after recovery")
	}
	stop := ports.StopRequest{TaskID: id, ExpectedRun: &run.Binding.RunID}
	if _, e := q.Store.RequestStop(ctx, stop); e != nil {
		t.Fatal(e)
	}
	o := read()
	diag := task.DiagnoseStall(o.Facts)
	if !o.Facts.StopRequested || !slices.Contains(diag.Constraints, "stop_requested") || diag.RecommendedAction != "none" {
		t.Fatalf("stop %+v", o)
	}
	if err := q.Store.SettleStop(ctx, stop, ports.ProcessExited); err != nil {
		t.Fatal(err)
	}
	clean := read()
	if clean.Facts.StopRequested || clean.Facts.Uncertainty != "" || slices.Contains(task.DiagnoseStall(clean.Facts).Constraints, "stop_requested") {
		t.Fatal("stale stop after cleanup")
	}
}

func TestStallSettledChildObservation(t *testing.T) {
	q, row := newCheckWaitFixture(t, checkWaitInspector{})
	child := ports.ProcessIdentity{PID: 101, Birth: "fixture"}
	run := ports.RunRecord{State: ports.RunSettled, Child: &child}
	for _, pending := range []bool{true, false} {
		if !pending {
			run.Child = nil
		}
		var obs task.StallObservation
		obs.Facts.State = "blocked"
		obs.Facts.Binding = task.StallBinding{Task: row.Summary.Task.ID, Revision: &row.Revision, Run: checkWaitRun}
		q.observeStallExecution(t.Context(), row.Summary.Task.ID, &run, &obs)
		if (obs.Facts.Uncertainty != "") != pending {
			t.Fatalf("uncertainty after child observation: %+v", obs)
		}
	}
}
