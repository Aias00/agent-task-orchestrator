package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// legacyBudgetEvidence recognizes only native records with a complete
// dispatch/resolve/return chain. A source receipt without the branch witness
// cannot be classified by counting opens or by reading the last retry stage.
func (s *Local) legacyBudgetEvidence(ctx context.Context, tx *sql.Tx, run ports.RunRecord, head ports.BudgetHead, rows []nativeBudgetRow, policy ports.BudgetPolicy) error {
	var prepared bool
	for _, row := range rows {
		if row.kind == "run_prepared" {
			prepared = row.delivery.Valid
			break
		}
	}
	if prepared {
		return nil
	}
	for _, row := range rows {
		if row.delivery.Valid {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	if run.Binding.Owner == "" && !provenNoLaunch(run) || run.Launch == nil || !run.Launch.Claimed && !provenNoLaunch(run) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	group, err := task.BudgetGroupID(head.Location)
	if err != nil {
		return err
	}
	r := ports.BudgetRun{Head: head, Run: run.Binding.RunID, Owner: run.Binding.Owner, Kind: run.Kind,
		VerificationOnly: run.Kind == ports.RunRecheck || run.Preparation.ChecksOnly || run.Preparation.VerificationOnly}
	if provenNoLaunch(run) && r.Owner == "" {
		// A negative launch proof never installs an executor. The durable
		// launch reservation still names the admitting owner.
		r.Owner = run.Launch.Intent.Run.Owner
		if r.Owner == "" {
			r.Owner = ports.OwnerID(run.Launch.Intent.Launcher.Birth)
		}
	}
	if run.Binding.OwnerEpoch != nil {
		r.OwnerEpoch = *run.Binding.OwnerEpoch
	}
	var opened ports.BudgetAction
	var permit ports.SHA256
	var issued, resolved bool
	var negative ports.BudgetAction
	var negativeEffect ports.EffectState
	var failures int
	var checks checkInventory
	var repair ports.BudgetAction
	var reviews reviewInventory
	for i := range rows {
		n := &rows[i]
		err := func() error {
			var doc record.Object
			if json.Unmarshal([]byte(n.detail), &doc) != nil {
				return record.Error(ports.ErrInvalidEvidence)
			}
			ev := ports.BudgetEvent{Run: r, Receipt: n.id}
			var err error
			ev.Evidence, err = task.EvidenceDigest("budget_native/v1", []any{head.Location, r.Run, n.id, n.kind, ports.JSONDocument(n.detail)})
			if err != nil {
				return err
			}
			if n.kind == "run_prepared" {
				if r.OwnerEpoch == 0 {
					r.OwnerEpoch = ports.Epoch(n.id)
				}
				ev.Step, ev.Run = ports.BudgetPrepare, r
				if record.Get[int](doc, "review_budget") != run.Preparation.ReviewBudget || !task.BudgetRunValid(r) {
					return record.Error(ports.ErrInvalidEvidence)
				}
				n.recovered = &ev
				return nil
			}
			if provenNoLaunch(run) && (n.kind == "worker_dispatch_open" || n.kind == "verification_dispatch_open" || n.kind == "worker_started" || n.kind == "runtime_run_owner") {
				return record.Error(ports.ErrInvalidEvidence)
			}
			switch n.kind {
			case "verification_dispatch_open":
				if permit != "" {
					return record.Error(ports.ErrExecutionUnknown)
				}
				switch record.Get[string](doc, "source") {
				case "checks":
					if reviews.permit != "" {
						return record.Error(ports.ErrInvalidEvidence)
					}
					err = checks.open(group, &ev, n.kind, doc)
				case "reviewer":
					if checks.permit != "" {
						return record.Error(ports.ErrInvalidEvidence)
					}
					err = reviews.dispatch(group, &ev, doc, policy)
				default:
					return record.Error(ports.ErrInvalidEvidence)
				}
			case "verification_dispatch_resolved":
				switch record.Get[string](doc, "source") {
				case "checks":
					err = checks.resolve(&ev, doc)
				case "reviewer":
					err = reviews.resolve(&ev, doc)
				default:
					return record.Error(ports.ErrInvalidEvidence)
				}
			case "checks_finished":
				err = checks.finish(&ev, doc)
			case "guardrail_violation":
				if checks.permit != "" && checks.action.Stage == ports.BudgetChecks {
					// verifyProduct emits only attempt and violations. The open
					// batch binds the product until its own terminal disposition.
					product := record.Get[ports.ProductID](doc, "product_id")
					if product != "" && product != checks.action.Product ||
						record.Get[ports.Attempt](doc, "attempt") != checks.action.Attempt {
						return record.Error(ports.ErrBindingChanged)
					}
					return nil
				}
				if permit != "" || reviews.permit != "" {
					return record.Error(ports.ErrInvalidEvidence)
				}
				err = checks.open(group, &ev, n.kind, doc)
			case ports.VerificationRecheckEvent:
				w, err := record.Decode[ports.VerificationRecheckEvidence](n.detail)
				if err != nil || w.Run != ev.Run.Run || w.FailureEvent <= 0 || w.FailureEvent >= ev.Receipt || !ev.Run.VerificationOnly || len(w.Issues) == 0 {
					return record.Error(ports.ErrInvalidEvidence)
				}
				var raw string
				if err = tx.QueryRowContext(ctx, "SELECT detail_json FROM events WHERE id=? AND task_id=? AND kind=?", w.FailureEvent, head.Location.Local, ports.VerificationDispositionEvent).Scan(&raw); err != nil {
					return err
				}
				source, err := record.Decode[ports.VerificationDisposition](raw)
				if err != nil || source.Action != "host_recheck" || source.Product != w.Product || source.Run == ev.Run.Run {
					return record.Error(ports.ErrInvalidEvidence)
				}
				var keys []ports.VerificationIssueKey
				for _, issue := range source.Issues {
					if issue.Attribution == ports.VerificationHostEnvironment {
						keys = append(keys, issue.VerificationIssueKey)
					}
				}
				if !reflect.DeepEqual(keys, w.Issues) {
					return record.Error(ports.ErrInvalidEvidence)
				}
				w.Event = ev.Receipt
				ev.Step, ev.Recheck = ports.BudgetRecheck, &w
			case ports.VerificationDispositionEvent:
				origin := checks.action
				err = s.recoverDisposition(ctx, tx, &checks, run, &ev, policy, n.detail)
				if err != nil {
					return err
				}
				repair = ports.BudgetAction{}
				if ev.Result.Checks.RepairEligible {
					repair.RepairPermit, err = task.EvidenceDigest("budget_repair/v1", []any{group, ev.Permit, ev.Receipt, ev.Evidence, ev.Result.Checks.Issues})
					if err != nil {
						return err
					}
					repair.RepairReceipt, repair.RepairProduct = ev.Receipt, origin.Product
				}
			case "review_result_recorded":
				err = s.recoverReview(ctx, tx, &reviews, &ev, doc, policy)
			case "question_answered":
				err = reviews.approval(ctx, tx, &ev, doc)
			case "review_group_interrupted", "review_failed", "run_settled":
				if n.kind == "run_settled" {
					if reviews.permit == "" {
						return nil
					}
					// ACPX emits neither a panel closure nor review_failed.
					// The resolved single dispatch and the native terminal
					// format error must agree. An unknown delivery stays open.
					if len(policy.Members) != 0 || !slices.Contains(policy.SingleFormat, "") || len(reviews.calls) != 1 ||
						reviews.calls[0].Resolved == 0 || reviews.calls[0].FormatAttempt != 1 || reviews.calls[0].Config != policy.Reviewer ||
						run.Reason == nil || *run.Reason != "INVALID_PROTOCOL" || run.Child != nil || n.id <= reviews.calls[0].Resolved ||
						reviews.calls[0].Member != "" || reviews.calls[0].Phase != ports.ReviewInitial ||
						run.Outcome == nil || record.Get[string](doc, "outcome") != *run.Outcome {
						return record.Error(ports.ErrExecutionUnknown)
					}
					ev.Step, ev.Permit = ports.BudgetSettle, reviews.permit
					ev.Result = &ports.BudgetResult{Receipt: n.id, Effect: ports.EffectRejected, Evidence: ev.Evidence, PriorCalls: reviews.calls}
					reviews.permit, reviews.calls = "", nil
					break
				}
				if n.kind == "review_failed" && len(policy.Members) > 0 {
					// Panel format exhaustion is followed by a group closure.
					if reviews.permit == "" || len(reviews.calls) == 0 || reviews.calls[len(reviews.calls)-1].Resolved == 0 {
						return record.Error(ports.ErrExecutionUnknown)
					}
					return nil
				}
				if reviews.permit == "" || len(reviews.calls) == 0 || reviews.calls[len(reviews.calls)-1].Resolved == 0 ||
					reviews.calls[len(reviews.calls)-1].Resolved >= n.id || record.Get[int](doc, "round") != reviews.action.Round {
					return record.Error(ports.ErrExecutionUnknown)
				}
				if n.kind == "review_group_interrupted" {
					id := record.Get[int64](doc, "group_id")
					if id < 1 {
						return record.Error(ports.ErrInvalidEvidence)
					}
					g, err := s.group(ctx, tx, head.Location.Local, &id)
					if err != nil {
						return err
					}
					if g == nil || g.Binding.Run.RunID != r.Run || g.Binding.Round != reviews.action.Round || g.Binding.Product != reviews.action.Product ||
						g.Binding.ConfigSHA != policy.Reviewer || g.State != "incomplete" || g.Verdict != nil {
						return record.Error(ports.ErrInvalidEvidence)
					}
					for _, m := range g.Members {
						if m.StartedAt != nil && m.FinishedAt == nil {
							return record.Error(ports.ErrExecutionUnknown)
						}
					}
					for _, c := range reviews.calls {
						if !slices.ContainsFunc(g.Members, func(m ports.ReviewReceipt) bool {
							return m.Binding.MemberID != nil && *m.Binding.MemberID == c.Member && m.Binding.Phase == c.Phase &&
								m.Binding.ConfigSHA == c.Config && m.StartedAt != nil && m.FinishedAt != nil
						}) {
							return record.Error(ports.ErrInvalidEvidence)
						}
					}
				} else {
					if record.Get[string](doc, "code") != "INVALID_PROTOCOL" || len(reviews.calls) != 3 || record.Get[int](doc, "format_attempts") != 3 || len(policy.Members) != 0 {
						return record.Error(ports.ErrInvalidEvidence)
					}
					for i, c := range reviews.calls {
						if c.FormatAttempt != i+1 || c.Config != policy.Reviewer || c.Member != "" || c.Phase != ports.ReviewInitial {
							return record.Error(ports.ErrInvalidEvidence)
						}
					}
				}
				ev.Step, ev.Permit = ports.BudgetSettle, reviews.permit
				ev.Result = &ports.BudgetResult{Receipt: n.id, Effect: ports.EffectRejected, Evidence: ev.Evidence, PriorCalls: reviews.calls}
				reviews.permit, reviews.calls = "", nil
			case "review_round", "review_dispatch_open":
				return record.Error(ports.ErrInvalidEvidence)
			case "worker_dispatch_open":
				negative = ports.BudgetAction{}
				if checks.permit != "" || reviews.permit != "" || permit != "" || record.Get[ports.SHA256](doc, "spec_sha256") != run.Launch.Intent.Spec {
					return record.Error(ports.ErrInvalidEvidence)
				}
				opened = ports.BudgetAction{Stage: ports.BudgetWorker, RepairPermit: repair.RepairPermit, RepairReceipt: repair.RepairReceipt, RepairProduct: repair.RepairProduct, Attempt: record.Get[ports.Attempt](doc, "attempt"), Intent: n.id,
					Input: record.Get[ports.SHA256](doc, "input_sha256"), Payload: ev.Evidence}
				if !contract.ValidSHA(opened.Input) {
					return record.Error(ports.ErrInvalidEvidence)
				}
				permit, err = task.BudgetPermit(group, r, opened)
				if err != nil {
					return err
				}
				ev.Step, ev.Action = ports.BudgetReserve, opened
			case "worker_started":
				if permit == "" || issued || resolved || record.Get[ports.EventID](doc, "dispatch_id") != opened.Intent ||
					record.Get[ports.Attempt](doc, "attempt") != opened.Attempt {
					return record.Error(ports.ErrInvalidEvidence)
				}
				issued = true
				ev.Step, ev.Permit = ports.BudgetIssue, permit
			case "worker_dispatch_resolved":
				effect := record.Get[ports.EffectState](doc, "state")
				if permit == "" || resolved || record.Get[ports.EventID](doc, "dispatch_id") != opened.Intent ||
					effect != ports.EffectApplied && effect != ports.EffectNotIssued && effect != ports.EffectRejected {
					return record.Error(ports.ErrInvalidEvidence)
				}
				if effect != ports.EffectNotIssued {
					repair = ports.BudgetAction{}
				}
				if effect == ports.EffectApplied {
					if !issued {
						return record.Error(ports.ErrInvalidEvidence)
					}
					resolved = true
					return nil
				}
				ev.Step, ev.Permit = ports.BudgetSettle, permit
				ev.Result = &ports.BudgetResult{Effect: effect, Receipt: n.id, Evidence: ev.Evidence}
				negative, negativeEffect = opened, effect
				issued, permit = false, ""
			case "worker_finished":
				if permit == "" && negative.Intent > 0 {
					if record.Get[ports.EventID](doc, "dispatch_id") != negative.Intent ||
						record.Get[ports.Attempt](doc, "attempt") != negative.Attempt ||
						record.Get[ports.WorkerStatus](doc, "status") == ports.WorkerCompleted || negativeEffect != ports.EffectNotIssued && negativeEffect != ports.EffectRejected {
						return record.Error(ports.ErrInvalidEvidence)
					}
					negative = ports.BudgetAction{}
					return nil
				}
				if !issued || !resolved || permit == "" || record.Get[ports.EventID](doc, "dispatch_id") != opened.Intent ||
					record.Get[ports.Attempt](doc, "attempt") != opened.Attempt || !record.Get[bool](doc, "reported") {
					return record.Error(ports.ErrInvalidEvidence)
				}
				result := ports.BudgetResult{Effect: ports.EffectApplied, Worker: record.Get[ports.WorkerStatus](doc, "status"), Receipt: n.id, Evidence: ev.Evidence}
				if result.Worker == ports.WorkerFailed {
					// Older worker_finished events can precede input delivery
					// failure or a transport-classification exit. Require the
					// subsequent branch receipt at this exact attempt.
					var branch bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND id>?
                        AND kind='worker_failure_counted' AND json_extract(detail_json,'$.dispatch_id')=?
                        AND json_extract(detail_json,'$.attempt')=? AND json_extract(detail_json,'$.execution_failures')=?)`,
						head.Location.Local, r.Run, n.id, opened.Intent, opened.Attempt, failures+1).Scan(&branch); err != nil {
						return err
					}
					if !branch {
						return record.Error(ports.ErrInvalidEvidence)
					}
					failures++
				}
				ev.Step, ev.Permit, ev.Result = ports.BudgetSettle, permit, &result
				issued, resolved, permit = false, false, ""
			default:
				return nil
			}
			if err != nil {
				return err
			}
			// Intermediate native rows are hashed into the inventory but do
			// not represent a separate risk or a terminal receipt.
			if ev.Step != "" {
				n.recovered = &ev
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	if checks.permit != "" || reviews.permit != "" || permit != "" || issued || resolved {
		return record.Error(ports.ErrExecutionUnknown)
	}
	if len(run.Stage) > 0 {
		var stage struct {
			Used *int `json:"execution_failures"`
		}
		if json.Unmarshal(run.Stage, &stage) != nil || stage.Used != nil && *stage.Used != failures {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	return nil
}
