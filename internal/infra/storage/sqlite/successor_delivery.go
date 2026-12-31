package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.BudgetExecutionJournal = (*Local)(nil)

// QueueBudgetEvidence is called by an execution evidence writer inside the
// same transaction as its intention or terminal observation. The host supplies
// a typed branch receipt, the store binds it to the actual row and instance.
func (s *Local) QueueBudgetEvidence(ctx context.Context, tx *sql.Tx, e ports.BudgetEvent) (ports.BudgetDelivery, error) {
	var out ports.BudgetDelivery
	r := e.Run
	loc := r.Head.Location
	if !task.BudgetRunValid(r) || loc.Site.Instance != s.instance || e.Receipt < 1 || e.Step == ports.BudgetAdvance {
		return out, record.Error(ports.ErrBindingChanged)
	}
	var kind, raw string
	if err := tx.QueryRowContext(ctx, `SELECT kind,detail_json FROM events WHERE task_id=? AND (run_id=? OR (?=? AND run_id IS NULL)) AND id=?`,
		loc.Local, r.Run, e.Step, ports.BudgetNewReview, e.Receipt).Scan(&kind, &raw); err != nil {
		return out, err
	}
	if e.Step == ports.BudgetNewReview && kind != "task_input_stored" || e.Step == ports.BudgetPrepare && kind != "run_prepared" || e.Step == ports.BudgetApprove && kind != "question_answered" ||
		e.Step == ports.BudgetIssue && kind != "worker_started" && kind != "budget_issue_witness" && kind != "checks_started" &&
			kind != "review_round_started" && kind != "review_call_started" ||
		e.Step == ports.BudgetUnknown && kind != "budget_effect_unknown" ||
		e.Step == ports.BudgetReserve && kind != string(e.Action.Stage) &&
			!(kind == "verification_dispatch_open" && e.Action.Stage == ports.BudgetReviewCall) {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	evidence, err := task.EvidenceDigest("budget_native/v1", []any{loc, r.Run, e.Receipt, kind, ports.JSONDocument(raw)})
	if err != nil {
		return out, err
	}
	if e.Evidence != "" && evidence != e.Evidence {
		return out, record.Error(ports.ErrBindingChanged)
	}
	e.Evidence = evidence
	if e.Step == ports.BudgetReserve && e.Action.Payload == "" {
		e.Action.Payload = evidence
	}
	if e.Result != nil {
		receipt := *e.Result
		if receipt.Evidence != "" && receipt.Evidence != evidence {
			return out, record.Error(ports.ErrBindingChanged)
		}
		receipt.Evidence = evidence
		e.Result = &receipt
	}
	if e.Grant != nil {
		g := *e.Grant
		if g.Evidence != "" && g.Evidence != evidence {
			return out, record.Error(ports.ErrBindingChanged)
		}
		g.Evidence = evidence
		e.Grant = &g
		var request ports.RequestID
		if err := tx.QueryRowContext(ctx, "SELECT json_extract(detail_json,'$.request_id') FROM events WHERE id=?", g.AnswerEvent).Scan(&request); err != nil {
			return out, err
		}
		if request != g.Question {
			return out, record.Error(ports.ErrBindingChanged)
		}
		source, err := question(ctx, tx, request)
		if err != nil {
			return out, err
		}
		if source.TaskID != loc.Local {
			return out, record.Error(ports.ErrBindingChanged)
		}
		if err = checkApproval(ctx, tx, source, e, nil); err != nil {
			return out, err
		}
	}
	if e.Step == ports.BudgetSettle && e.Result == nil {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	if err = s.bindBudgetEvidence(ctx, tx, kind, raw, &e); err != nil {
		return out, err
	}
	if err = s.validateBudgetRow(ctx, tx, kind, raw, e); err != nil {
		return out, err
	}
	if !task.BudgetEventValid(e) {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	execution, err := task.EvidenceDigest("budget_execution/v1", loc)
	if err != nil {
		return out, err
	}
	key, err := task.EvidenceDigest("budget_delivery/v1", []any{execution, r.Run, e.Receipt})
	if err != nil {
		return out, err
	}
	doc, err := record.JSON(e)
	if err != nil {
		return out, err
	}
	hash := record.Digest([]byte(doc))
	_, err = tx.ExecContext(ctx, `INSERT INTO budget_delivery(delivery_key,execution_key,local_task,run_id,instance,event_id,event_sha,request_sha,request)
        VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(delivery_key) DO NOTHING`, key, execution, loc.Local, r.Run, s.instance, e.Receipt, evidence, hash, doc)
	if err != nil {
		return out, err
	}
	return s.budgetDelivery(ctx, tx, key, hash)
}

func (s *Local) budgetDelivery(ctx context.Context, tx *sql.Tx, key, want ports.SHA256) (ports.BudgetDelivery, error) {
	var out ports.BudgetDelivery
	var request string
	var saved string
	var response, hash sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT request_sha,request,decision,decision_sha FROM budget_delivery
        WHERE delivery_key=? AND instance=?`, key, s.instance).Scan(&saved, &request, &response, &hash); err != nil {
		return out, err
	}
	if string(want) != saved {
		return out, record.Error(ports.ErrRequestConflict)
	}
	if record.Digest([]byte(request)) != want || response.Valid != hash.Valid {
		return out, record.Error(ports.ErrStateCorrupt)
	}
	e, err := record.Decode[ports.BudgetEvent](request)
	if err != nil {
		return out, err
	}
	out.Key, out.Event = key, e
	if response.Valid {
		if string(record.Digest([]byte(response.String))) != hash.String {
			return out, record.Error(ports.ErrStateCorrupt)
		}
		d, err := record.Decode[ports.BudgetDecision](response.String)
		if err == nil {
			err = verifyAuthorityDecision(e, d)
		}
		if err != nil {
			return out, err
		}
		out.Decision = &d
	}
	return out, nil
}

func (s *Local) PendingBudgetEvents(ctx context.Context, r ports.BudgetRun) (out []ports.BudgetDelivery, err error) {
	if !task.BudgetRunValid(r) || r.Head.Location.Site.Instance != s.instance {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		type rowKey struct{ Key, Doc ports.SHA256 }
		keys, err := readRows(ctx, tx, func(row scanner) (k rowKey, err error) {
			err = row.Scan(&k.Key, &k.Doc)
			return
		}, `SELECT delivery_key,request_sha FROM budget_delivery WHERE local_task=? AND instance=?
            AND run_id=? AND decision IS NULL ORDER BY event_id`, r.Head.Location.Local, s.instance, r.Run)
		if err != nil {
			return err
		}
		for _, key := range keys {
			pending, err := s.budgetDelivery(ctx, tx, key.Key, key.Doc)
			if err != nil {
				return err
			}
			if pending.Event.Run != r {
				return record.Error(ports.ErrBindingChanged)
			}
			out = append(out, pending)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Local) ConfirmBudgetEvent(ctx context.Context, m ports.BudgetDelivery, d ports.BudgetDecision) error {
	return s.write(ctx, func(tx *sql.Tx) error { return s.confirmBudgetEvent(ctx, tx, m, d) })
}

func (s *Local) confirmBudgetEvent(ctx context.Context, tx *sql.Tx, m ports.BudgetDelivery, d ports.BudgetDecision) error {
	req, err := record.JSON(m.Event)
	if err != nil {
		return err
	}
	if err = verifyAuthorityDecision(m.Event, d); err != nil {
		return err
	}
	if m.Event.Step == ports.BudgetPrepare {
		var raw string
		e := m.Event
		if err = tx.QueryRowContext(ctx, "SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='run_prepared' AND id=?",
			e.Run.Head.Location.Local, e.Run.Run, e.Receipt).Scan(&raw); err != nil {
			return err
		}
		mode, err := record.Decode[ports.RunPreparationMode](raw)
		if err != nil {
			return err
		}
		if err = budget.VerifyPreparation(mode.Admission, e, d); err != nil {
			return err
		}
	}
	if m.Event.Step != ports.BudgetPrepare && m.Event.Step != ports.BudgetApprove && m.Event.Step != ports.BudgetNewReview {
		var prepared string
		if err = tx.QueryRowContext(ctx, `SELECT decision FROM budget_delivery WHERE local_task=? AND run_id=? AND instance=? AND json_extract(request,'$.Step')='prepare' AND decision IS NOT NULL`, m.Event.Run.Head.Location.Local, m.Event.Run.Run, s.instance).Scan(&prepared); err != nil {
			return err
		}
		baseline, err := record.Decode[ports.BudgetDecision](prepared)
		if err != nil || baseline.Run != m.Event.Run || baseline.Group != d.Group || baseline.Version >= d.Version || baseline.Head != d.Head {
			return record.Error(ports.ErrBindingChanged)
		}
	}
	if d.Head != m.Event.Run.Head || d.Run != m.Event.Run || !contract.ValidSHA(d.Cursor) || d.Version <= 0 || !contract.ValidSHA(d.Group) ||
		m.Event.Permit != "" && d.Permit != m.Event.Permit {
		return record.Error(ports.ErrBindingChanged)
	}
	prior, err := s.budgetDelivery(ctx, tx, m.Key, record.Digest([]byte(req)))
	if err != nil {
		return err
	}
	doc, err := record.JSON(d)
	if err != nil {
		return err
	}
	if prior.Decision != nil {
		saved, err := record.JSON(prior.Decision)
		if err != nil {
			return err
		}
		if saved != doc {
			return record.Error(ports.ErrRequestConflict)
		}
		return nil
	}
	return affectedRow(tx, ctx, ports.ErrBindingChanged, `UPDATE budget_delivery SET decision=?,decision_sha=? WHERE delivery_key=?
        AND instance=? AND decision IS NULL`, doc, record.Digest([]byte(doc)), m.Key, s.instance)
}

// ApplyLocalBudgetEvidence joins the business receipt and its budget in the
// caller's immediate transaction. There is no intermediate dispatch permission.
func (s *Local) ApplyLocalBudgetEvidence(ctx context.Context, tx *sql.Tx, e ports.BudgetEvent) (ports.BudgetDecision, error) {
	var zero ports.BudgetDecision
	delivery, err := s.QueueBudgetEvidence(ctx, tx, e)
	if err != nil {
		return zero, err
	}
	q := BudgetQuery(ctx, tx)
	q.Workflow = new(bool)
	decision, err := q.ApplyBudgetEvent(delivery.Event)
	if err != nil {
		return zero, err
	}
	if err = s.confirmBudgetEvent(ctx, tx, delivery, decision); err != nil {
		return zero, err
	}
	return decision, nil
}

// ClaimBudgetEffect is the one-shot execution-side CAS. The caller holds the
// owner/control fence. Even an exact replay of the issued authority receipt
// cannot issue a second provider call. Recovery needs a terminal witness.
func (s *Local) ClaimBudgetEffect(ctx context.Context, owner ports.RunBinding, m ports.BudgetDelivery) (bool, error) {
	e := m.Event
	loc := e.Run.Head.Location
	if (owner.OwnerEpoch == nil && loc.Site.Authority == ports.ClusterAuthority) ||
		(owner.Task.Generation == nil) != (loc.Key.Parent == "") || e.Step != ports.BudgetIssue || owner.Owner != e.Run.Owner || owner.RunID != e.Run.Run ||
		owner.Task.ID != loc.Local || owner.Task.Generation != nil && *owner.Task.Generation != loc.Key.Generation ||
		owner.OwnerEpoch != nil && *owner.OwnerEpoch != e.Run.OwnerEpoch || loc.Site.Instance != s.instance {
		return false, record.Error(ports.ErrBindingChanged)
	}
	doc, err := record.JSON(e)
	if err != nil {
		return false, err
	}
	claimed := false
	err = s.write(ctx, func(tx *sql.Tx) error {
		entry, err := s.budgetDelivery(ctx, tx, m.Key, record.Digest([]byte(doc)))
		if err != nil {
			return err
		}
		if entry.Decision == nil || entry.Decision.Phase != "issued" || entry.Decision.Permit != e.Permit ||
			entry.Decision.Head != e.Run.Head {
			return record.Error(ports.ErrBindingChanged)
		}
		t, _, err := s.owned(ctx, tx, owner, false)
		if err != nil {
			return err
		}
		if t.Spec.Digest != e.Run.Head.Contract {
			return record.Error(ports.ErrBindingChanged)
		}
		if loc.Site.Authority == ports.LocalAuthority && loc.Key.Parent == "" {
			q := BudgetQuery(ctx, tx)
			q.Workflow = new(bool)
			ok, err := q.IssuedBudgetPermit(e.Run, e.Permit)
			if err != nil || !ok {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE budget_delivery SET dispatch_claim=?
            WHERE delivery_key=? AND decision IS NOT NULL AND dispatch_claim IS NULL
            AND NOT EXISTS (SELECT 1 FROM budget_delivery tail WHERE tail.local_task=? AND tail.instance=? AND tail.run_id=?
            AND tail.event_id>? AND json_extract(tail.request,'$.Permit')=? AND json_extract(tail.request,'$.Step') IN ('unknown','settle'))`,
			e.Permit, m.Key, loc.Local, s.instance, e.Run.Run, e.Receipt, e.Permit)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		claimed = n == 1
		return err
	})
	return claimed && err == nil, err
}

// A prepared run with an unconfirmed receipt cannot claim a launch. An
// ordinary run has no journal entry and follows its existing continuation.
func loadBudgetPreparation(ctx context.Context, tx *sql.Tx, r *ports.RunRecord) error {
	var raw, request string
	var want string
	var response, receipt sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT d.request,d.request_sha,d.decision,d.decision_sha,e.detail_json
        FROM budget_delivery d JOIN events e ON e.id=d.event_id AND e.task_id=d.local_task AND e.run_id=d.run_id
        WHERE d.local_task=? AND d.run_id=? AND e.kind='run_prepared'`, r.Binding.Task.ID, r.Binding.RunID).
		Scan(&request, &want, &response, &receipt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		var required bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM budget_delivery WHERE local_task=? AND run_id=?)
          OR EXISTS(SELECT 1 FROM budget_preparation p JOIN budget_member m ON m.binding_key=p.binding_key WHERE m.task_id=? AND p.run_id=?)`,
			r.Binding.Task.ID, r.Binding.RunID, r.Binding.Task.ID, r.Binding.RunID).Scan(&required); err != nil {
			return err
		}
		if required || r.Preparation != nil && r.Preparation.Admission != nil {
			if r.Preparation == nil {
				r.Preparation = &ports.RunPreparationMode{}
			}
			r.Preparation.RetryPending = true
		}
		return nil
	}
	if err != nil {
		return err
	}
	if record.Digest([]byte(request)) != ports.SHA256(want) || r.Preparation == nil {
		return record.Error(ports.ErrStateCorrupt)
	}
	req, err := record.Decode[ports.BudgetEvent](request)
	if err != nil {
		return err
	}
	b := req.Run
	proof, err := task.EvidenceDigest("budget_native/v1", []any{b.Head.Location, r.Binding.RunID, req.Receipt, "run_prepared", ports.JSONDocument(raw)})
	if err != nil || req.Step != ports.BudgetPrepare || proof != req.Evidence || b.Head.Location.Local != r.Binding.Task.ID ||
		r.Binding.RunID != b.Run || b.Kind != r.Kind {
		return record.Error(ports.ErrBindingChanged)
	}
	if !response.Valid || !receipt.Valid {
		r.Preparation.RetryPending = true
		return nil
	}
	if string(record.Digest([]byte(response.String))) != receipt.String {
		return record.Error(ports.ErrStateCorrupt)
	}
	d, err := record.Decode[ports.BudgetDecision](response.String)
	if err != nil || verifyAuthorityDecision(req, d) != nil || d.Head != b.Head || d.Run != b || d.Phase != "prepared" || d.Open != 0 || !contract.ValidSHA(d.Cursor) {
		return record.Error(ports.ErrBindingChanged)
	}
	p := r.Preparation
	if err = budget.VerifyPreparation(p.Admission, req, d); err != nil {
		return err
	}
	if b.Owner != r.Binding.Owner || r.Binding.OwnerEpoch != nil && b.OwnerEpoch != *r.Binding.OwnerEpoch ||
		r.Binding.OwnerEpoch == nil && b.OwnerEpoch != ports.Epoch(req.Receipt) ||
		r.Binding.Task.Generation != nil && !record.Equal(r.Binding.Task.Generation, p.Generation) ||
		(p.Generation == nil) != (b.Head.Location.Key.Parent == "") || p.Generation != nil && *p.Generation != b.Head.Location.Key.Generation || b.VerificationOnly != (p.ChecksOnly || p.VerificationOnly || r.Kind == ports.RunRecheck) {
		return record.Error(ports.ErrBindingChanged)
	}
	// Local launch records lacking a cluster epoch are fenced by the
	// immutable preparation event. Propagate that epoch into the host's
	// effective execution binding only after the authority acknowledges it.
	if b.Head.Location.Site.Authority == ports.ClusterAuthority && r.Binding.OwnerEpoch == nil {
		if b.OwnerEpoch != ports.Epoch(req.Receipt) {
			return record.Error(ports.ErrBindingChanged)
		}
		r.Binding.OwnerEpoch = &b.OwnerEpoch
	}
	r.Preparation.RetryAuthority = &d
	return nil
}

// validateBudgetRow prevents a branch status supplied alongside a receipt
// from overriding the host's actual outcome. Distinguish a returned worker
// failure from one that reached the retry switch in the execution loop.
func (s *Local) validateBudgetRow(ctx context.Context, tx *sql.Tx, kind, raw string, e ports.BudgetEvent) error {
	if kind == "review_round_aborted" {
		if e.Step != ports.BudgetSettle || e.Result == nil || e.Result.Effect != ports.EffectRejected {
			return record.Error(ports.ErrInvalidEvidence)
		}
		return s.verifyRoundAbort(ctx, tx, e)
	}
	if e.Step != ports.BudgetSettle && e.Step != ports.BudgetReserve {
		return nil
	}
	doc, err := record.Decode[record.Object](raw)
	if err != nil {
		return err
	}
	if e.Step == ports.BudgetReserve {
		a := e.Action
		if a.Stage == ports.BudgetReviewCall && kind == "verification_dispatch_open" && record.Get[string](doc, "source") != "reviewer" {
			return record.Error(ports.ErrBindingChanged)
		}
		if record.Get[ports.Attempt](doc, "attempt") != a.Attempt {
			return record.Error(ports.ErrInvalidEvidence)
		}
		switch a.Stage {
		case ports.BudgetWorker:
			if record.Get[ports.SHA256](doc, "spec_sha256") != e.Run.Head.Contract || record.Get[ports.SHA256](doc, "input_sha256") != a.Input {
				return record.Error(ports.ErrBindingChanged)
			}
		case ports.BudgetReview, ports.BudgetReviewCall, ports.BudgetChecks, ports.BudgetGuardrail:
			if record.Get[ports.ProductID](doc, "product_id") != a.Product || record.Get[ports.SHA256](doc, "input_sha256") != a.Input {
				return record.Error(ports.ErrBindingChanged)
			}
			if a.Stage == ports.BudgetReview || a.Stage == ports.BudgetReviewCall {
				expected := a.Config
				if a.Stage == ports.BudgetReviewCall && a.Member != "" {
					effective, err := s.task(ctx, tx, e.Run.Head.Location.Local)
					if err != nil {
						return err
					}
					if effective.Reviewer == nil || effective.Reviewer.Digest != a.Config {
						return record.Error(ports.ErrBindingChanged)
					}
					i := slices.IndexFunc(effective.Reviewer.Members, func(m ports.ReviewMemberConfig) bool { return m.ID == a.Member })
					if i < 0 {
						return record.Error(ports.ErrBindingChanged)
					}
					_, expected, err = s.effectiveReviewMember(effective.Reviewer, i, a.Member)
					if err != nil {
						return err
					}
				}
				if record.Get[int](doc, "round") != a.Round || record.Get[ports.SHA256](doc, "config_sha256") != expected ||
					a.Stage == ports.BudgetReviewCall && (record.Get[string](doc, "member_id") != a.Member ||
						record.Get[ports.ReviewPhase](doc, "phase") != a.Phase || record.Get[int](doc, "format_attempt")+1 != a.FormatAttempt) {
					return record.Error(ports.ErrBindingChanged)
				}
			}
		}
		return nil
	}
	result := e.Result
	if result == nil || result.PriorCalls != nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if result.Effect != ports.EffectApplied {
		if kind == "verification_dispatch_resolved" && doc["exit_reason"] != nil {
			// bindBudgetEvidence verified the native exit against the exact
			// intent, including a reservation still waiting for its receipt.
			return nil
		}
		// Cleared effects always require a definitive, matching observation.
		if record.Get[ports.EffectState](doc, "state") != result.Effect || (kind != "worker_dispatch_resolved" && kind != "budget_effect_reconciled" &&
			kind != "verification_dispatch_resolved" && kind != "review_group_interrupted" && kind != "review_round_aborted") {
			return record.Error(ports.ErrInvalidEvidence)
		}
		return nil
	}
	switch kind {
	case "worker_finished":
		dispatch := record.Get[ports.EventID](doc, "dispatch_id")
		attempt := record.Get[ports.Attempt](doc, "attempt")
		if dispatch <= 0 || attempt < 1 || record.Get[ports.WorkerStatus](doc, "status") != result.Worker ||
			result.WorkerError != record.Get[ports.ErrorCode](doc, "budget_error") {
			return record.Error(ports.ErrInvalidEvidence)
		}
		var applied bool
		var branches int
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=?1 AND run_id=?2 AND id>?3 AND id<?4
        AND kind='worker_dispatch_resolved' AND json_extract(detail_json,'$.dispatch_id')=?3 AND json_extract(detail_json,'$.state')=?5),
        (SELECT count(*) FROM events WHERE task_id=?1 AND run_id=?2 AND id>?4 AND kind='worker_failure_counted'
        AND json_extract(detail_json,'$.dispatch_id')=?3 AND json_extract(detail_json,'$.attempt')=?6
        AND json_extract(detail_json,'$.execution_failures')>0)`, e.Run.Head.Location.Local, e.Run.Run, dispatch, e.Receipt, ports.EffectApplied, attempt).Scan(&applied, &branches)
		if err != nil {
			return err
		}
		charged := result.Worker == ports.WorkerFailed && result.WorkerError == ""
		if !applied || branches > 1 || charged != (branches == 1) || charged && !record.Get[bool](doc, "reported") {
			return record.Error(ports.ErrInvalidEvidence)
		}
	case "checks_finished", "verification_dispatch_resolved", ports.VerificationDispositionEvent:
		if result.Checks == nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if kind == ports.VerificationDispositionEvent {
			d, err := record.Decode[ports.VerificationDisposition](raw)
			if err != nil || d.Run != e.Run.Run || d.RepairAuthorized != result.Checks.RepairEligible || d.Attempt < 1 || result.Checks.Passed ||
				result.Checks.Failure == nil && !reflect.DeepEqual(d.Issues, result.Checks.Issues) || len(d.Issues) == 0 {
				return record.Error(ports.ErrInvalidEvidence)
			}
		} else if record.Get[*bool](doc, "passed") == nil || result.Checks.Passed != record.Get[bool](doc, "passed") ||
			!record.Equal(result.Checks.Failure, record.Get[*ports.ErrorCode](doc, "failure")) {
			return record.Error(ports.ErrInvalidEvidence)
		}
	case "review_result_recorded":
		var config ports.SHA256
		if err = tx.QueryRowContext(ctx, "SELECT reviewer_sha256 FROM reviews WHERE id=? AND run_id=? AND task_id=?",
			result.ReviewID, e.Run.Run, e.Run.Head.Location.Local).Scan(&config); err != nil {
			return err
		}
		effective, err := s.task(ctx, tx, e.Run.Head.Location.Local)
		if err != nil {
			return err
		}
		if effective.Reviewer == nil || effective.Reviewer.Digest != config {
			return record.Error(ports.ErrBindingChanged)
		}
		policy, err := task.SuccessorBudgetPolicy(effective.Spec, effective.Reviewer)
		if err != nil {
			return err
		}
		native := nativeBudgetRow{kind: kind, detail: raw, recovered: &e}
		if err = s.validateBudgetOutcome(ctx, tx, e.Run.Run, e.Run.Head.Location.Local, native, e, effective.Spec, policy); err != nil {
			return err
		}
		return s.verifyAggregateEvidence(ctx, tx, e, doc, policy)
	case "review_call_validated":
		if result.CallStatus == "" || record.Get[string](doc, "protocol") != result.CallStatus {
			return record.Error(ports.ErrInvalidEvidence)
		}
	default:
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}
