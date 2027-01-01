package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// PinExecutionBudget records the head read by the authenticated host. For
// node and workflow placements the execution journal and the ledger belong
// to different databases. Claim still needs the exact prepare decision.
func (s *Local) PinExecutionBudget(ctx context.Context, authority ports.BudgetAuthority, head ports.BudgetHead) error {
	site := head.Location
	if authority == nil || !task.ValidBudgetHead(head) || site.Site.Instance != s.instance ||
		site.Site.Authority == ports.LocalAuthority && site.Key.Parent == "" {
		return record.Error(ports.ErrBindingChanged)
	}
	snap, err := authority.ReadBudget(ctx, site)
	if err != nil {
		return err
	}
	if snap.Head != head || !contract.ValidSHA(snap.Cursor) || snap.Version < 1 || snap.Open != 0 || snap.Uncertain != 0 {
		return record.Error(ports.ErrBindingChanged)
	}
	doc, err := record.JSON(snap)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		row, err := s.task(ctx, tx, site.Local)
		if err != nil {
			return err
		}
		if row.Spec.Digest != head.Contract || row.Stop {
			return record.Error(ports.ErrBindingChanged)
		}
		if err = s.idle(ctx, tx, row); err != nil {
			return err
		}
		if site.Key.Parent != "" {
			target, err := watchdogBinding(ctx, tx, row)
			if err != nil {
				return err
			}
			if target.ParentID == nil || *target.ParentID != site.Key.Parent || target.ChildName != site.Key.Child || target.Generation == nil || *target.Generation != site.Key.Generation {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		prior, err := s.preparationHead(ctx, tx, site.Local)
		if err != nil {
			return err
		}
		if prior != nil && (prior.Group != snap.Group || prior.Version > snap.Version || prior.Version == snap.Version && prior.Cursor != snap.Cursor) {
			return record.Error(ports.ErrBindingChanged)
		}
		return affectedRow(tx, ctx, ports.ErrBindingChanged, `INSERT INTO budget_execution_head(local_task,ledger_version,admission,admission_sha)
        VALUES(?,?,?,?) ON CONFLICT(local_task) DO UPDATE SET ledger_version=excluded.ledger_version,
        admission=excluded.admission,admission_sha=excluded.admission_sha WHERE budget_execution_head.ledger_version<=excluded.ledger_version`,
			site.Local, snap.Version, doc, record.Digest([]byte(doc)))
	})
}

func (s *Local) preparationHead(ctx context.Context, tx *sql.Tx, id ports.TaskID) (*ports.BudgetSnapshot, error) {
	local, err := s.localBudget(ctx, tx).LocalHead(id)
	if err != nil {
		return nil, err
	}
	var text string
	var sha ports.SHA256
	var version int64
	err = tx.QueryRowContext(ctx, "SELECT admission,admission_sha,ledger_version FROM budget_execution_head WHERE local_task=?", id).Scan(&text, &sha, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return local, nil
	}
	if err != nil {
		return nil, err
	}
	snapshot, err := record.Decode[ports.BudgetSnapshot](text)
	if err != nil || local != nil || record.Digest([]byte(text)) != sha || snapshot.Head.Location.Local != id ||
		snapshot.Head.Location.Site.Instance != s.instance || snapshot.Version != version || !task.ValidBudgetHead(snapshot.Head) {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	return &snapshot, nil
}

// PreparedBudgetRun reads the execution binding for reconciliation before
// ClaimRun. Its presence never authorizes a dispatch.
func (s *Local) PreparedBudgetRun(ctx context.Context, id ports.TaskID, run ports.RunID) (b ports.BudgetRun, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var key, hash ports.SHA256
		if err := tx.QueryRowContext(ctx, `SELECT delivery_key,request_sha FROM budget_delivery
            WHERE local_task=? AND run_id=? AND instance=? AND json_extract(request,'$.Step')='prepare'`, id, run, s.instance).Scan(&key, &hash); err != nil {
			return err
		}
		saved, err := s.budgetDelivery(ctx, tx, key, hash)
		if err != nil {
			return err
		}
		if saved.Event.Run.Run != run || saved.Event.Run.Head.Location.Local != id || saved.Event.Step != ports.BudgetPrepare {
			return record.Error(ports.ErrBindingChanged)
		}
		b = saved.Event.Run
		return nil
	})
	return
}

func (s *Local) localBudget(ctx context.Context, tx *sql.Tx) budget.BudgetQuery {
	q := BudgetQuery(ctx, tx)
	q.Instance, q.Workflow = s.instance, new(bool)
	return q
}

// MarkRunStarted installs the observed owner and the preparation request in
// one transaction. A later executor claim may only use the original receipt.
func (s *Local) authorizePreparedRetry(ctx context.Context, tx *sql.Tx, t taskRow, r *ports.RunRecord, identity ports.ProcessIdentity) error {
	p := r.Preparation
	if p == nil || p.Admission == nil {
		head, err := s.preparationHead(ctx, tx, r.Binding.Task.ID)
		if err != nil {
			return err
		}
		if head != nil || p != nil && p.RetryPending {
			return record.Error(ports.ErrBusy)
		}
		return nil
	}
	admit := p.Admission
	h := admit.Head
	if h.Location.Key.Parent != "" {
		actual, err := watchdogBinding(ctx, tx, t)
		if err != nil {
			return err
		}
		if actual.ParentID == nil || *actual.ParentID != h.Location.Key.Parent || actual.ChildName != h.Location.Key.Child ||
			actual.Generation == nil || *actual.Generation != h.Location.Key.Generation {
			return record.Error(ports.ErrBindingChanged)
		}
	}
	if h.Contract != t.Spec.Digest || h.Location.Site.Instance != s.instance || h.Location.Local != r.Binding.Task.ID ||
		r.Binding.Task.Generation != nil && !record.Equal(p.Generation, r.Binding.Task.Generation) ||
		h.Location.Key.Parent != "" && (p.Generation == nil || *p.Generation != h.Location.Key.Generation) {
		return record.Error(ports.ErrBindingChanged)
	}
	if p.RetryAuthority != nil {
		snapshot, err := s.preparationHead(ctx, tx, r.Binding.Task.ID)
		if err != nil {
			return err
		}
		if snapshot == nil || snapshot.Group != admit.Group || snapshot.Head != h || h.Location.Key.Parent == "" && h.Location.Site.Authority == ports.LocalAuthority && snapshot.Cursor != p.RetryAuthority.Cursor {
			return record.Error(ports.ErrBindingChanged)
		}
		if h.Location.Site.Authority != ports.LocalAuthority || h.Location.Key.Parent != "" {
			if snapshot.Cursor != admit.Cursor {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		if p.RetryAuthority.Run.Owner != r.Binding.Owner || r.Binding.Owner == "" {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	}
	if r.State != ports.RunLaunching {
		return record.Error(ports.ErrBusy)
	}
	var id ports.EventID
	if err := tx.QueryRowContext(ctx, "SELECT id FROM events WHERE run_id=? AND task_id=? AND kind='run_prepared'", r.Binding.RunID, r.Binding.Task.ID).Scan(&id); err != nil {
		return err
	}
	b := ports.BudgetRun{Head: h, Run: r.Binding.RunID, Kind: r.Kind, Owner: r.Binding.Owner, OwnerEpoch: ports.Epoch(id),
		VerificationOnly: p.VerificationOnly || p.ChecksOnly || r.Kind == ports.RunRecheck}
	if b.Owner == "" {
		b.Owner = ports.OwnerID(identity.Birth)
	}
	if r.Binding.OwnerEpoch != nil {
		b.OwnerEpoch = *r.Binding.OwnerEpoch
	}
	event := ports.BudgetEvent{Step: ports.BudgetPrepare, Run: b, Receipt: id, ExpectedCursor: admit.Cursor}
	if h.Location.Site.Authority != ports.LocalAuthority || h.Location.Key.Parent != "" {
		_, err := s.QueueBudgetEvidence(ctx, tx, event)
		return err
	}
	d, err := s.ApplyLocalBudgetEvidence(ctx, tx, event)
	if err != nil {
		return err
	}
	if d.Head != h || d.Group != admit.Group || d.Version != admit.Version+1 {
		return record.Error(ports.ErrBindingChanged)
	}
	p.RetryPending, p.RetryAuthority = false, &d
	return nil
}

func verifyAuthorityDecision(e ports.BudgetEvent, d ports.BudgetDecision) error {
	hash, err := task.EvidenceDigest("budget_request/v1", e)
	if err != nil {
		return err
	}
	site := e.Run.Head.Location
	group, err := task.BudgetGroupID(site)
	if err != nil {
		return err
	}
	if hash != d.RequestSHA || d.Run != e.Run || d.Head != e.Run.Head || site.Key.Parent != "" && d.Group != group ||
		!contract.ValidSHA(d.Cursor) || d.Version < 1 || !contract.ValidSHA(d.Group) {
		return record.Error(ports.ErrBindingChanged)
	}
	var expected ports.SHA256
	var phase string
	switch e.Step {
	case ports.BudgetPrepare:
		phase = "prepared"
	case ports.BudgetReserve:
		phase = "reserved"
		expected, err = task.BudgetPermit(d.Group, e.Run, e.Action)
		if err != nil {
			return err
		}
	case ports.BudgetIssue:
		phase, expected = "issued", e.Permit
	case ports.BudgetUnknown:
		phase, expected = "unknown", e.Permit
	case ports.BudgetSettle:
		phase, expected = "settled", e.Permit
	case ports.BudgetClose:
		phase = "closed"
	case ports.BudgetApprove, ports.BudgetRecheck, ports.BudgetNewReview:
	default:
		return record.Error(ports.ErrInvalidEvidence)
	}
	if d.Phase != phase || d.Permit != expected {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

// Resolve the exact durable action, in this execution, using the original
// decision. Never select the most recent provider action by attempt alone.
func (s *Local) reservedBudgetIntent(ctx context.Context, tx *sql.Tx, e ports.BudgetEvent) (ports.BudgetAction, error) {
	var key, hash ports.SHA256
	var zero ports.BudgetAction
	run := e.Run
	err := tx.QueryRowContext(ctx, `SELECT delivery_key,request_sha FROM budget_delivery
		WHERE local_task=? AND run_id=? AND instance=? AND json_extract(request,'$.Step')='reserve'
		AND json_extract(decision,'$.Permit')=? AND event_id<?`, run.Head.Location.Local, run.Run, s.instance, e.Permit, e.Receipt).Scan(&key, &hash)
	if err != nil {
		return zero, err
	}
	saved, err := s.budgetDelivery(ctx, tx, key, hash)
	if err != nil {
		return zero, err
	}
	if saved.Decision == nil || saved.Event.Run != run || saved.Event.Step != ports.BudgetReserve || saved.Event.Action.Intent != saved.Event.Receipt ||
		verifyAuthorityDecision(saved.Event, *saved.Decision) != nil {
		return zero, record.Error(ports.ErrInvalidEvidence)
	}
	return saved.Event.Action, nil
}

// The internal round start and a witnessed pre-call interruption may be
// queued behind an unconfirmed reservation. Recompute the exact intent.
// Member calls still require the round's confirmed decision.
func (s *Local) bindPendingIntent(ctx context.Context, tx *sql.Tx, e *ports.BudgetEvent, dispatch ports.EventID) (ports.BudgetAction, error) {
	var key, hash ports.SHA256
	var zero ports.BudgetAction
	b := e.Run
	if err := tx.QueryRowContext(ctx, `SELECT delivery_key,request_sha FROM budget_delivery
		WHERE local_task=? AND run_id=? AND instance=? AND event_id=? AND decision IS NULL`,
		b.Head.Location.Local, b.Run, s.instance, dispatch).Scan(&key, &hash); err != nil {
		return zero, err
	}
	saved, err := s.budgetDelivery(ctx, tx, key, hash)
	if err != nil {
		return zero, err
	}
	a := saved.Event.Action
	if saved.Event.Run != b || saved.Event.Step != ports.BudgetReserve || saved.Event.Receipt != dispatch ||
		a.Intent != dispatch || dispatch >= e.Receipt || a.Payload != saved.Event.Evidence {
		return zero, record.Error(ports.ErrBindingChanged)
	}
	group, err := s.preparedBudgetGroup(ctx, tx, b)
	if err != nil {
		return zero, err
	}
	e.Permit, err = task.BudgetPermit(group, b, a)
	return a, err
}

func (s *Local) bindBudgetEvidence(ctx context.Context, tx *sql.Tx, kind, raw string, e *ports.BudgetEvent) error {
	b := e.Run
	id := b.Head.Location.Local
	doc, err := record.Decode[record.Object](raw)
	if err != nil {
		return err
	}
	if e.Step == ports.BudgetPrepare {
		var mode ports.RunPreparationMode
		if json.Unmarshal([]byte(raw), &mode) != nil || !contract.ValidSHA(e.ExpectedCursor) ||
			b.VerificationOnly != (mode.ChecksOnly || mode.VerificationOnly || b.Kind == ports.RunRecheck) ||
			(mode.Generation != nil) != (b.Head.Location.Key.Parent != "") || mode.Generation != nil && *mode.Generation != b.Head.Location.Key.Generation {
			return record.Error(ports.ErrBindingChanged)
		}
		if mode.Admission == nil || mode.Admission.Head != b.Head || mode.Admission.Cursor != e.ExpectedCursor || mode.Admission.Version < 1 || !contract.ValidSHA(mode.Admission.Group) {
			return record.Error(ports.ErrBindingChanged)
		}
		var native ports.RunKind
		var owner *ports.OwnerID
		if err = tx.QueryRowContext(ctx, "SELECT kind,pid_identity FROM runs WHERE task_id=? AND id=?", id, b.Run).Scan(&native, &owner); err != nil {
			return err
		}
		var launch string
		var epoch *ports.Epoch
		err = tx.QueryRowContext(ctx, "SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='run_launch_reserved' ORDER BY id DESC LIMIT 1", id, b.Run).Scan(&launch)
		if err == nil {
			binding, err := record.Decode[storedLaunch](launch)
			if err != nil || binding.Spec != b.Head.Contract || binding.Owner != "" && b.Owner != binding.Owner || binding.Epoch != nil && *binding.Epoch != b.OwnerEpoch {
				return record.Error(ports.ErrBindingChanged)
			}
			epoch = binding.Epoch
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		} else if b.Head.Location.Site.Authority == ports.ClusterAuthority {
			return record.Error(ports.ErrBindingChanged)
		}
		if owner == nil || *owner != b.Owner {
			return record.Error(ports.ErrBindingChanged)
		}
		if !contract.ValidSHA(mode.Admission.Cursor) || mode.Admission.Head.Location.Site.Instance != s.instance ||
			epoch == nil && b.OwnerEpoch != ports.Epoch(e.Receipt) {
			return record.Error(ports.ErrBindingChanged)
		}
		if native != b.Kind {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	}
	if e.Step == ports.BudgetClose && kind == "stop_observed" && record.Get[string](doc, "state") != "stopped" {
		return record.Error(ports.ErrBindingChanged)
	}
	if e.Step == ports.BudgetClose {
		if kind != "run_settled" && kind != "stop_observed" && !(kind == "run_launch_settled" && record.Get[ports.EffectState](doc, "State") == ports.EffectNotIssued && record.Get[*ports.ProcessIdentity](doc, "Process") == nil) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		return nil
	}
	if e.Step == ports.BudgetRecheck {
		native, err := record.Decode[ports.VerificationRecheckEvidence](raw)
		native.Event = e.Receipt
		if err != nil || kind != ports.VerificationRecheckEvent || !reflect.DeepEqual(&native, e.Recheck) || native.Run != b.Run || !b.VerificationOnly {
			return record.Error(ports.ErrInvalidEvidence)
		}
		return nil
	}
	if e.Step == ports.BudgetNewReview {
		r, err := record.DecodeInput(raw)
		if err != nil || r.Repair == nil || record.VerifyInput(s.codec, r, r.TaskID, r.Revision) != nil || !reflect.DeepEqual(r.Repair, e.Repair) || r.TaskID != b.Head.Location.Key.Task ||
			!task.BudgetEventValid(*e) {
			return record.Error(ports.ErrBindingChanged)
		}
		var native bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events i JOIN reviews v ON v.task_id=i.task_id
          AND v.run_id=? AND v.product_id=? WHERE i.task_id=? AND i.id=? AND i.kind='task_input_stored'
          AND i.run_id IS NULL AND i.id>(SELECT max(id) FROM events WHERE task_id=? AND run_id=? AND kind='run_settled'))`,
			b.Run, r.Repair.Product, id, e.Receipt, id, b.Run).Scan(&native); err != nil {
			return err
		}
		if !native {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	}
	if e.Step == ports.BudgetApprove {
		return nil
	}
	if e.Step == ports.BudgetReserve {
		if e.Action.Payload != e.Evidence || e.Action.Intent != e.Receipt {
			return record.Error(ports.ErrBindingChanged)
		}
		if e.Action.Stage == ports.BudgetChecks && record.Get[string](doc, "source") != "checks" ||
			e.Action.Stage == ports.BudgetReviewCall && record.Get[string](doc, "source") != "reviewer" {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	}
	dispatch := record.Get[ports.EventID](doc, "dispatch_id")
	var a ports.BudgetAction
	round := kind == "review_round_started" && e.Step == ports.BudgetIssue || kind == "review_round_aborted" && e.Step == ports.BudgetSettle
	unissued := e.Step == ports.BudgetSettle && e.Result != nil && e.Result.Effect == ports.EffectNotIssued &&
		(kind == "worker_dispatch_resolved" || kind == "verification_dispatch_resolved" && doc["exit_reason"] != nil)
	if (round || unissued) && e.Permit == "" && (b.Head.Location.Site.Authority != ports.LocalAuthority || b.Head.Location.Key.Parent != "") {
		a, err = s.bindPendingIntent(ctx, tx, e, dispatch)
		if err == nil && round && a.Stage != ports.BudgetReview {
			return record.Error(ports.ErrBindingChanged)
		}
	} else {
		a, err = s.reservedBudgetIntent(ctx, tx, *e)
	}
	if err != nil {
		return err
	}
	if kind == "review_round_started" && (a.Stage != ports.BudgetReview || record.Get[int](doc, "round") != a.Round ||
		record.Get[ports.SHA256](doc, "config_sha256") != a.Config || record.Get[ports.ProductID](doc, "product_id") != a.Product) {
		return record.Error(ports.ErrBindingChanged)
	}
	if kind == "review_call_validated" {
		docSHA, err := task.EvidenceDigest("review_protocol/v1", []any{a.RoundPermit, a.Previous, a.Config, a.Member, a.Phase, a.FormatAttempt})
		var config ports.SHA256
		if err != nil || record.Get[ports.SHA256](doc, "call_proof") != docSHA || a.Stage != ports.BudgetReviewCall ||
			tx.QueryRowContext(ctx, "SELECT json_extract(detail_json,'$.config_sha256') FROM events WHERE task_id=? AND run_id=? AND id=? AND kind='verification_dispatch_open'",
				id, b.Run, a.Intent).Scan(&config) != nil || record.Get[ports.SHA256](doc, "config_sha256") != config ||
			record.Get[ports.SHA256](doc, "input_sha256") != a.Input ||
			(record.Get[string](doc, "protocol") == "INVALID_PROTOCOL") != (record.Get[string](doc, "code") == "INVALID_PROTOCOL") {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	if kind == ports.VerificationDispositionEvent && e.Step == ports.BudgetSettle {
		disposition, err := record.Decode[ports.VerificationDisposition](raw)
		if err != nil {
			return err
		}
		if disposition.Dispatch != nil {
			dispatch = *disposition.Dispatch
		} else if disposition.Guardrail != nil {
			dispatch = *disposition.Guardrail
		}
	} else if kind == "review_result_recorded" && a.Stage == ports.BudgetReview {
		// The round is unique per run. Aggregate proof joins the storage ID,
		// aggregate digest, round and product below.
		dispatch = a.Intent
	}
	if kind == "review_round_aborted" && a.Stage == ports.BudgetReview && e.Result != nil && e.Result.Effect == ports.EffectRejected {
		if record.Get[ports.SHA256](doc, "config_sha256") != a.Config || record.Get[int](doc, "round") != a.Round || record.Get[ports.ProductID](doc, "product_id") != a.Product {
			return record.Error(ports.ErrBindingChanged)
		}
		dispatch = a.Intent
	}
	if e.Step == ports.BudgetSettle && e.Result.Effect == ports.EffectApplied && a.Stage != ports.BudgetGuardrail {
		var issue ports.EventID
		if err := tx.QueryRowContext(ctx, `SELECT event_id FROM budget_delivery WHERE local_task=? AND run_id=? AND instance=? AND event_id>? AND event_id<?
			AND json_extract(request,'$.Step')='issue' AND json_extract(request,'$.Permit')=?
			AND json_extract(decision,'$.Phase')='issued' AND json_extract(decision,'$.Permit')=?
			AND (dispatch_claim=? OR ?='review_round')`, id, b.Run, s.instance, a.Intent, e.Receipt, e.Permit, e.Permit, e.Permit, a.Stage).Scan(&issue); err != nil {
			return err
		}
	}
	if e.Step == ports.BudgetSettle && kind == "verification_dispatch_resolved" && doc["exit_reason"] != nil {
		return verifyBudgetExit(ctx, tx, *e, a, doc)
	}
	if e.Step == ports.BudgetSettle && a.Stage == ports.BudgetReviewCall && e.Result.Effect == ports.EffectApplied {
		var completed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND id>? AND id<? AND kind='verification_dispatch_resolved'
			AND json_extract(detail_json,'$.source')='reviewer' AND json_extract(detail_json,'$.dispatch_id')=? AND json_extract(detail_json,'$.round')=?
			AND json_extract(detail_json,'$.attempt')=? AND coalesce(json_extract(detail_json,'$.member_id'),'')=? AND json_extract(detail_json,'$.phase')=?)`,
			id, b.Run, a.Intent, e.Receipt, a.Intent, a.Round, a.Attempt, a.Member, a.Phase).Scan(&completed); err != nil {
			return err
		}
		if !completed {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	if kind == "guardrail_violation" && a.Stage == ports.BudgetGuardrail && record.Get[ports.ProductID](doc, "product_id") != a.Product {
		return record.Error(ports.ErrBindingChanged)
	}
	if a.Stage == ports.BudgetReviewCall && (kind == "review_call_validated" || kind == "review_call_started") && doc["member_id"] == nil && a.Member != "" {
		return record.Error(ports.ErrBindingChanged)
	}
	if dispatch != a.Intent || e.Receipt <= a.Intent || record.Get[ports.Attempt](doc, "attempt") != a.Attempt {
		return record.Error(ports.ErrBindingChanged)
	}
	if kind == "budget_issue_witness" || kind == "budget_effect_unknown" || kind == "budget_effect_reconciled" {
		if record.Get[ports.SHA256](doc, "permit") != e.Permit {
			return record.Error(ports.ErrBindingChanged)
		}
	}
	if e.Step == ports.BudgetIssue {
		if kind == "budget_issue_witness" {
			if record.Get[ports.SHA256](doc, "permit") != e.Permit || record.Get[ports.BudgetStage](doc, "stage") != a.Stage {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		if kind != "budget_issue_witness" && kind != map[ports.BudgetStage]string{
			ports.BudgetWorker: "worker_started", ports.BudgetChecks: "checks_started", ports.BudgetReview: "review_round_started",
			ports.BudgetReviewCall: "review_call_started"}[a.Stage] {
			return record.Error(ports.ErrBindingChanged)
		}
		// The generic issue witness names a permit over the full intent.
		// A native verification start must carry the same execution and
		// batch or reviewer slot as the original dispatch.
		if kind == "checks_started" || kind == "review_call_started" {
			var intent string
			if err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events
				WHERE task_id=? AND run_id=? AND id=? AND kind='verification_dispatch_open'`,
				id, b.Run, a.Intent).Scan(&intent); err != nil {
				return err
			}
			open, err := record.Decode[record.Object](intent)
			if err != nil {
				return err
			}
			sha, err := task.EvidenceDigest("budget_native/v1", []any{b.Head.Location, b.Run, a.Intent, "verification_dispatch_open", ports.JSONDocument(intent)})
			if err != nil || sha != a.Payload || record.Get[ports.OwnerID](doc, "owner") != b.Owner || record.Get[ports.ProductID](doc, "product_id") != a.Product ||
				record.Get[ports.SHA256](doc, "input_sha256") != a.Input {
				return record.Error(ports.ErrBindingChanged)
			}
			fields := []string{"source", "owner", "owner_epoch", "input_revision", "check_binding"}
			if kind == "review_call_started" {
				fields = []string{"source", "owner", "owner_epoch", "round", "member_id", "phase", "format_attempt", "config_sha256"}
			}
			for _, field := range fields {
				if !bytes.Equal(doc[field], open[field]) {
					return record.Error(ports.ErrBindingChanged)
				}
			}
		}
		return nil
	}
	if e.Step == ports.BudgetUnknown {
		return nil
	}
	if e.Step != ports.BudgetSettle || e.Result == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if e.Result.Effect != ports.EffectApplied {
		if kind == "review_round_aborted" && e.Result.Effect == ports.EffectRejected {
			return nil
		}
		if kind == "worker_dispatch_resolved" && a.Stage != ports.BudgetWorker ||
			kind == "verification_dispatch_resolved" && a.Stage != ports.BudgetChecks && a.Stage != ports.BudgetReviewCall ||
			kind == "review_group_interrupted" && a.Stage != ports.BudgetReview {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	}
	switch a.Stage {
	case ports.BudgetWorker:
		if kind != "worker_finished" {
			return record.Error(ports.ErrInvalidEvidence)
		}
	case ports.BudgetChecks, ports.BudgetGuardrail:
		return s.bindCheckDecision(ctx, tx, *e, a, kind, raw, doc)
	case ports.BudgetReview, ports.BudgetReviewCall:
		if record.Get[int](doc, "round") != a.Round || record.Get[ports.ProductID](doc, "product_id") != a.Product ||
			a.Stage == ports.BudgetReview && record.Get[ports.SHA256](doc, "config_sha256") != a.Config ||
			a.Stage == ports.BudgetReviewCall && (kind != "review_call_validated" || record.Get[string](doc, "member_id") != a.Member ||
				record.Get[ports.ReviewPhase](doc, "phase") != a.Phase || record.Get[int](doc, "format_attempt")+1 != a.FormatAttempt ||
				record.Get[string](doc, "protocol") != e.Result.CallStatus) ||
			a.Stage == ports.BudgetReview && kind != "review_result_recorded" {
			return record.Error(ports.ErrBindingChanged)
		}
	default:
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}

func (s *Local) bindCheckDecision(ctx context.Context, tx *sql.Tx, e ports.BudgetEvent, a ports.BudgetAction, kind, raw string, doc record.Object) error {
	id := e.Run.Head.Location.Local
	var detail string
	if err := tx.QueryRowContext(ctx, "SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND id=? AND kind=?", id, e.Run.Run, a.Intent, a.Stage).Scan(&detail); err != nil {
		return err
	}
	intent, err := record.Decode[record.Object](detail)
	if err != nil {
		return err
	}
	revision := record.Get[ports.Revision](intent, "input_revision")
	if kind == ports.VerificationDispositionEvent {
		d, err := record.Decode[ports.VerificationDisposition](raw)
		if err != nil || d.Run != e.Run.Run || d.Product != a.Product || d.Attempt != a.Attempt || d.InputRevision != revision ||
			d.RepairAuthorized != (d.Action == "worker_rework") || e.Result.Checks == nil || e.Result.Checks.Passed ||
			d.Dispatch != nil && *d.Dispatch != a.Intent || d.Guardrail != nil && *d.Guardrail != a.Intent ||
			(d.Dispatch != nil) != (a.Stage == ports.BudgetChecks) || (d.Guardrail != nil) != (a.Stage == ports.BudgetGuardrail) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		req := ports.VerificationDecision{Run: ports.RunBinding{Task: ports.TaskBinding{ID: id}, RunID: e.Run.Run, Attempt: a.Attempt},
			Input: ports.InputSnapshot{Digest: a.Input, Revision: revision}, Product: a.Product, Guardrail: a.Stage == ports.BudgetGuardrail}
		if !req.Guardrail {
			req.Dispatch = &ports.EventRef{TaskID: id, RunID: &e.Run.Run, ID: a.Intent, SourceInstance: s.instance}
		}
		var source ports.VerificationDisposition
		if err = s.verificationFailureEvidence(ctx, tx, req, &source); err != nil {
			return err
		}
		if a.Stage == ports.BudgetChecks {
			var ref ports.EventID
			if err = tx.QueryRowContext(ctx, `SELECT f.id FROM events f JOIN events r ON r.task_id=f.task_id AND r.run_id=f.run_id AND r.id>f.id
				AND r.kind='verification_dispatch_resolved' AND json_extract(r.detail_json,'$.dispatch_id')=? AND json_extract(r.detail_json,'$.passed')=0
				AND json_extract(r.detail_json,'$.failure') IS json_extract(f.detail_json,'$.failure') WHERE f.task_id=? AND f.run_id=? AND f.kind='checks_finished'
				AND f.id>? AND r.id<? AND json_extract(f.detail_json,'$.dispatch_id')=? AND json_extract(f.detail_json,'$.passed')=0
				AND json_extract(f.detail_json,'$.product_id')=? AND json_extract(f.detail_json,'$.input_sha256')=? AND json_extract(f.detail_json,'$.attempt')=?
				AND json_extract(f.detail_json,'$.input_revision')=? AND json_extract(f.detail_json,'$.failure') IS ?`,
				a.Intent, id, e.Run.Run, a.Intent, e.Receipt, a.Intent, a.Product, a.Input, a.Attempt, revision, e.Result.Checks.Failure).Scan(&ref); err != nil {
				return err
			}
		}
		if !record.Equal(source.Dispatch, d.Dispatch) || !record.Equal(source.Guardrail, d.Guardrail) || len(source.Issues) == 0 || len(source.Issues) != len(d.Issues) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		for i, issue := range source.Issues {
			issue.AutoReworks, issue.EnvironmentRechecks = d.Issues[i].AutoReworks, d.Issues[i].EnvironmentRechecks
			if !reflect.DeepEqual(issue, d.Issues[i]) {
				return record.Error(ports.ErrInvalidEvidence)
			}
		}
		return nil
	}
	if kind != "verification_dispatch_resolved" || a.Stage != ports.BudgetChecks || e.Result.Checks == nil || !e.Result.Checks.Passed {
		return record.Error(ports.ErrInvalidEvidence)
	}
	var end ports.EventID
	if err = tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='checks_finished'
		AND id>? AND id<? AND json_extract(detail_json,'$.dispatch_id')=?
		AND json_extract(detail_json,'$.attempt')=? AND json_extract(detail_json,'$.product_id')=?
		AND json_extract(detail_json,'$.input_sha256')=? AND json_extract(detail_json,'$.input_revision')=?
		AND json_extract(detail_json,'$.passed')=1 AND json_extract(detail_json,'$.failure') IS NULL`,
		id, e.Run.Run, a.Intent, e.Receipt, a.Intent, a.Attempt, a.Product, a.Input, revision).Scan(&end); err != nil {
		return err
	}
	t, err := s.task(ctx, tx, id)
	if err != nil {
		return err
	}
	batch, err := s.readNativeCheckBatch(ctx, tx, t.Spec, id, e.Run.Run, end)
	if err != nil {
		return err
	}
	if batch == nil || batch.dispatch.ID != a.Intent {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}

func (s *Local) issueRetry(ctx context.Context, tx *sql.Tx, r ports.BudgetRun, id ports.EventID, stage ports.BudgetStage) (ports.BudgetDelivery, error) {
	var out ports.BudgetDelivery
	var key, hash ports.SHA256
	err := tx.QueryRowContext(ctx, `SELECT delivery_key,request_sha FROM budget_delivery WHERE local_task=? AND run_id=? AND instance=?
		AND json_extract(request,'$.Action.Intent')=? AND json_extract(request,'$.Action.Stage')=?`, r.Head.Location.Local, r.Run, s.instance, id, stage).Scan(&key, &hash)
	if err != nil {
		return out, err
	}
	msg, err := s.budgetDelivery(ctx, tx, key, hash)
	if err != nil {
		return out, err
	}
	if msg.Event.Run != r || msg.Decision == nil || msg.Decision.Phase != "reserved" || msg.Decision.Permit == "" {
		return out, record.Error(ports.ErrBindingChanged)
	}
	return msg, nil
}

func (s *Local) journalDecision(ctx context.Context, tx *sql.Tx, e ports.BudgetEvent) (ports.BudgetDecision, error) {
	if e.Run.Head.Location.Site.Authority == ports.LocalAuthority && e.Run.Head.Location.Key.Parent == "" {
		return s.ApplyLocalBudgetEvidence(ctx, tx, e)
	}
	m, err := s.QueueBudgetEvidence(ctx, tx, e)
	if err != nil {
		return ports.BudgetDecision{}, err
	}
	if m.Decision == nil {
		return ports.BudgetDecision{}, nil
	}
	return *m.Decision, nil
}

func (s *Local) existingLedger(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID) (*ports.BudgetRun, error) {
	var hash, key ports.SHA256
	err := tx.QueryRowContext(ctx, `SELECT delivery_key,request_sha FROM budget_delivery WHERE local_task=? AND run_id=? AND instance=? AND json_extract(request,'$.Step')='prepare'`, id, run, s.instance).Scan(&key, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		head, err := s.localBudget(ctx, tx).LocalHead(id)
		if err != nil || head == nil {
			return nil, err
		}
		closed, err := s.localBudget(ctx, tx).ClosedExecution(head.Head, run)
		if err != nil {
			return nil, err
		}
		return &closed, nil
	}
	if err != nil {
		return nil, err
	}
	m, err := s.budgetDelivery(ctx, tx, key, hash)
	if err != nil {
		return nil, err
	}
	if m.Decision == nil || m.Decision.Phase != "prepared" || m.Event.Run.Run != run {
		return nil, record.Error(ports.ErrBusy)
	}
	return &m.Event.Run, nil
}

func (s *Local) verifyAggregateEvidence(ctx context.Context, tx *sql.Tx, e ports.BudgetEvent, doc record.Object, policy ports.BudgetPolicy) error {
	round, err := s.reservedBudgetIntent(ctx, tx, e)
	if err != nil {
		return err
	}
	id := record.Get[int64](doc, "group_id")
	if round.Stage != ports.BudgetReview || policy.Reviewer != round.Config || e.Result.ReviewID < 1 {
		return record.Error(ports.ErrBindingChanged)
	}
	if len(policy.Members) == 0 {
		if id != 0 || record.Get[int64](doc, "review_id") != e.Result.ReviewID {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	}
	if id < 1 || record.Get[int64](doc, "review_id") > 0 {
		return record.Error(ports.ErrBindingChanged)
	}
	g, err := s.group(ctx, tx, e.Run.Head.Location.Local, &id)
	if err != nil {
		return err
	}
	want := len(policy.Members)
	if policy.CrossReview {
		want *= 2
	}
	if g == nil || g.State != "completed" || g.Config.CrossReview != policy.CrossReview || g.Binding.Run.RunID != e.Run.Run || g.Binding.ConfigSHA != round.Config ||
		g.Binding.Product != round.Product || g.Binding.Round != round.Round || g.Verdict == nil || g.Verdict.Verdict != e.Result.Verdict || len(g.Members) != want {
		return record.Error(ports.ErrBindingChanged)
	}
	var material string
	if err = tx.QueryRowContext(ctx, "SELECT verdict_json FROM reviews WHERE task_id=? AND run_id=? AND id=? AND reviewer_kind='panel'", e.Run.Head.Location.Local, e.Run.Run, e.Result.ReviewID).Scan(&material); err != nil {
		return err
	}
	actual, err := decodeVerdict(&material)
	if err != nil || !reflect.DeepEqual(actual, g.Verdict) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	for _, member := range g.Members {
		if member.Binding.MemberID == nil || !member.Result.OK || member.FinishedAt == nil || member.StartedAt == nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		var matched bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM budget_delivery i JOIN budget_delivery o ON i.local_task=o.local_task AND i.run_id=o.run_id
			AND json_extract(i.decision,'$.Permit')=json_extract(o.request,'$.Permit')
			WHERE i.local_task=? AND i.run_id=? AND json_extract(i.request,'$.Action.RoundPermit')=? AND json_extract(i.request,'$.Action.Member')=?
			AND json_extract(i.request,'$.Action.Phase')=? AND json_extract(o.request,'$.Result.CallStatus')='valid' AND o.event_id<?)`,
			e.Run.Head.Location.Local, e.Run.Run, e.Permit, *member.Binding.MemberID, member.Binding.Phase, e.Receipt).Scan(&matched)
		if err != nil {
			return err
		}
		if !matched {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	return nil
}

// Only SettleVerificationExit emits a resolved dispatch carrying a host
// cleanup witness. A missing checks_finished or protocol event alone cannot
// prove that the provider did not run. Bind both the stage and the process.
func verifyBudgetExit(ctx context.Context, tx *sql.Tx, e ports.BudgetEvent, a ports.BudgetAction, d record.Object) error {
	epoch := record.Get[*ports.Epoch](d, "owner_epoch")
	if e.Result == nil || record.Get[ports.EventID](d, "dispatch_id") != a.Intent || record.Get[ports.Attempt](d, "attempt") != a.Attempt ||
		(a.Stage != ports.BudgetChecks && a.Stage != ports.BudgetReviewCall) || (record.Get[string](d, "source") == "reviewer") != (a.Stage == ports.BudgetReviewCall) ||
		record.Get[ports.OwnerID](d, "owner") != e.Run.Owner ||
		(a.Stage == ports.BudgetChecks && record.Get[string](d, "source") != "checks") ||
		(epoch != nil && *epoch != e.Run.OwnerEpoch) || (epoch == nil && e.Run.Head.Location.Site.Authority == ports.ClusterAuthority) {
		return record.Error(ports.ErrBindingChanged)
	}
	child := record.Get[*ports.ProcessIdentity](d, "child")
	host := record.Get[*ports.ProcessIdentity](d, "executor")
	var pid int
	var identity string
	if err := tx.QueryRowContext(ctx, "SELECT pid,pid_identity FROM runs WHERE task_id=? AND id=?", e.Run.Head.Location.Local, e.Run.Run).Scan(&pid, &identity); err != nil {
		return err
	}
	if host == nil || host.PID != pid || host.Birth != identity || (child == nil && e.Result.Effect != ports.EffectNotIssued) ||
		(child != nil && (child.PID <= 0 || child.Birth == "" || e.Result.Effect != ports.EffectRejected)) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	var prior bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND id>? AND id<?
        AND kind IN ('checks_finished','verification_dispatch_resolved','review_call_validated')
        AND json_extract(detail_json,'$.dispatch_id')=?)`, e.Run.Head.Location.Local, e.Run.Run, a.Intent, e.Receipt, a.Intent).Scan(&prior); err != nil {
		return err
	}
	if prior {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}

// An abort releases the parent's window only when no verdict was saved and
// every opened member effect has durable terminal evidence. A panel's own
// interruption record has group and round, not a provider state.
func (s *Local) verifyRoundAbort(ctx context.Context, tx *sql.Tx, e ports.BudgetEvent) error {
	id, run := e.Run.Head.Location.Local, e.Run.Run
	a, err := s.reservedBudgetIntent(ctx, tx, e)
	if errors.Is(err, sql.ErrNoRows) && (e.Run.Head.Location.Site.Authority != ports.LocalAuthority || e.Run.Head.Location.Key.Parent != "") {
		var intent ports.EventID
		if err = tx.QueryRowContext(ctx, "SELECT json_extract(detail_json,'$.dispatch_id') FROM events WHERE task_id=? AND run_id=? AND id=? AND kind='review_round_aborted'",
			id, run, e.Receipt).Scan(&intent); err != nil {
			return err
		}
		witness := e.Permit
		a, err = s.bindPendingIntent(ctx, tx, &e, intent)
		if err == nil && witness != e.Permit {
			return record.Error(ports.ErrBindingChanged)
		}
	}
	if err != nil {
		return err
	}
	if a.Stage != ports.BudgetReview {
		return record.Error(ports.ErrInvalidEvidence)
	}
	var conflict bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM reviews WHERE task_id=? AND run_id=? AND round=?) OR
       EXISTS(SELECT 1 FROM events i WHERE i.task_id=? AND i.run_id=? AND i.id>? AND i.id<? AND i.kind='verification_dispatch_open'
          AND json_extract(i.detail_json,'$.source')='reviewer' AND NOT EXISTS (
            SELECT 1 FROM events t WHERE t.task_id=i.task_id AND t.run_id=i.run_id AND t.id>i.id AND t.id<?
            AND json_extract(t.detail_json,'$.dispatch_id')=i.id AND (t.kind='review_call_validated' OR t.kind='verification_dispatch_resolved' AND json_type(t.detail_json,'$.exit_reason')='text')))`,
		id, run, a.Round, id, run, a.Intent, e.Receipt, e.Receipt).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return record.Error(ports.ErrExecutionUnknown)
	}
	var group int64
	err = tx.QueryRowContext(ctx, "SELECT id FROM review_groups WHERE task_id=? AND run_id=? AND round=?", id, run, a.Round).Scan(&group)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	g, err := s.group(ctx, tx, id, &group)
	if err != nil {
		return err
	}
	if g == nil || g.State != "incomplete" || g.Verdict != nil || g.Binding.Run.RunID != run || g.Binding.ConfigSHA != a.Config ||
		g.Binding.Round != a.Round || g.Binding.Product != a.Product {
		return record.Error(ports.ErrInvalidEvidence)
	}
	for _, m := range g.Members {
		if m.StartedAt != nil && m.FinishedAt == nil {
			return record.Error(ports.ErrExecutionUnknown)
		}
	}
	return nil
}

// PinnedExecutionBudget returns only the execution-side admission. The caller
// must still consult the authority before preparing another run.
func (s *Local) PinnedExecutionBudget(ctx context.Context, id ports.TaskID) (head *ports.BudgetHead, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		snap, e := s.preparationHead(ctx, tx, id)
		if e == nil && snap != nil {
			head = &snap.Head
		}
		return e
	})
	return
}

// PendingBudgetRuns drives recovery after a node or controller restart. A
// locally committed event remains pending until the original authority has
// returned the exact decision, even for an already-settled execution.
func (s *Local) PendingBudgetRuns(ctx context.Context, id ports.TaskID) (runs []ports.BudgetRun, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		keys, e := readRows(ctx, tx, func(row scanner) (pair [2]ports.SHA256, err error) {
			err = row.Scan(&pair[0], &pair[1])
			return
		}, `SELECT delivery_key,request_sha FROM budget_delivery WHERE instance=? AND decision IS NULL AND (?='' OR local_task=?) ORDER BY event_id`, s.instance, id, id)
		if e != nil {
			return e
		}
		seen := map[ports.BudgetRun]bool{}
		for _, pair := range keys {
			m, e := s.budgetDelivery(ctx, tx, pair[0], pair[1])
			if e != nil {
				return e
			}
			r := m.Event.Run
			if r.Head.Location.Site.Instance != s.instance || id != "" && r.Head.Location.Local != id {
				return record.Error(ports.ErrBindingChanged)
			}
			if !seen[r] {
				seen[r] = true
				runs = append(runs, r)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return runs, nil
}
