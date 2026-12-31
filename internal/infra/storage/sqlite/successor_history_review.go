package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Pre-ledger review installations have no logical round-open receipt. Use
// the first real review dispatch, preserve every resolved format attempt,
// and require a final matching reviews row. A panel's intermediate findings
// cannot terminate a round or increment the continuation.
type reviewInventory struct {
	action          ports.BudgetAction
	permit          ports.SHA256
	calls           []ports.HistoricalReviewCall
	previousVerdict ports.EventID
	verdictRun      ports.RunID
	product         ports.ProductID
}

func (r *reviewInventory) dispatch(group ports.SHA256, ev *ports.BudgetEvent, doc record.Object, policy ports.BudgetPolicy) error {
	attempt := record.Get[ports.Attempt](doc, "attempt")
	round := record.Get[int](doc, "round")
	product := record.Get[ports.ProductID](doc, "product_id")
	input := record.Get[ports.SHA256](doc, "input_sha256")
	if r.permit == "" {
		if policy.Reviewer == "" || round < 1 || !contract.ValidProduct(product) || !contract.ValidSHA(input) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		r.action = ports.BudgetAction{Stage: ports.BudgetReview, Intent: ev.Receipt, Attempt: attempt, Product: product,
			Input: input, Payload: ev.Evidence, Round: round, Config: policy.Reviewer}
		var err error
		r.permit, err = task.BudgetPermit(group, ev.Run, r.action)
		if err != nil {
			return err
		}
		ev.Step, ev.Action = ports.BudgetReserve, r.action
	}
	if attempt != r.action.Attempt || round != r.action.Round || product != r.action.Product || input != r.action.Input ||
		len(r.calls) > 0 && r.calls[len(r.calls)-1].Resolved == 0 || !contract.ValidSHA(record.Get[ports.SHA256](doc, "prompt_sha256")) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	r.calls = append(r.calls, ports.HistoricalReviewCall{Open: ev.Receipt, Member: record.Get[string](doc, "member_id"),
		Phase: record.Get[ports.ReviewPhase](doc, "phase"), Config: record.Get[ports.SHA256](doc, "config_sha256"),
		FormatAttempt: record.Get[int](doc, "format_attempt") + 1, Evidence: ev.Evidence})
	return nil
}

func (r *reviewInventory) resolve(ev *ports.BudgetEvent, doc record.Object) error {
	if len(r.calls) == 0 {
		return record.Error(ports.ErrInvalidEvidence)
	}
	call := &r.calls[len(r.calls)-1]
	if call.Resolved != 0 || record.Get[ports.EventID](doc, "dispatch_id") != call.Open ||
		record.Get[ports.Attempt](doc, "attempt") != r.action.Attempt || record.Get[int](doc, "round") != r.action.Round ||
		record.Get[ports.ReviewPhase](doc, "phase") != call.Phase || record.Get[string](doc, "member_id") != call.Member {
		return record.Error(ports.ErrInvalidEvidence)
	}
	call.Resolved = ev.Receipt
	digest, err := task.EvidenceDigest("historical_review_call/v1", []any{call.Evidence, ev.Evidence})
	if err != nil {
		return err
	}
	call.Evidence = digest
	if len(r.calls) == 1 {
		ev.Step, ev.Permit = ports.BudgetIssue, r.permit
	}
	return nil
}

func (s *Local) recoverReview(ctx context.Context, tx *sql.Tx, r *reviewInventory, ev *ports.BudgetEvent, doc record.Object,
	policy ports.BudgetPolicy) error {
	a := r.action
	if r.permit == "" || record.Get[ports.ProductID](doc, "product_id") != a.Product || record.Get[int](doc, "round") != a.Round ||
		record.Get[ports.Attempt](doc, "attempt") != a.Attempt {
		return record.Error(ports.ErrInvalidEvidence)
	}
	id := record.Get[int64](doc, "review_id")
	var material string
	if len(policy.Members) > 0 {
		groupID := record.Get[int64](doc, "group_id")
		if groupID < 1 || id != 0 {
			return record.Error(ports.ErrInvalidEvidence)
		}
		g, err := s.group(ctx, tx, ev.Run.Head.Location.Local, &groupID)
		if err != nil {
			return err
		}
		if g == nil || g.State != "completed" || g.Binding.Product != a.Product || g.Binding.Run.RunID != ev.Run.Run ||
			g.Binding.Round != a.Round || g.Binding.ConfigSHA != a.Config || g.Config.CrossReview != policy.CrossReview || g.Verdict == nil ||
			g.Verdict.Verdict != record.Get[string](doc, "verdict") {
			return record.Error(ports.ErrInvalidEvidence)
		}
		for _, m := range g.Members {
			if m.Binding.MemberID == nil || !m.Result.OK || m.StartedAt == nil || m.FinishedAt == nil {
				return record.Error(ports.ErrInvalidEvidence)
			}
			seen := false
			for _, c := range r.calls {
				if c.Member == *m.Binding.MemberID && c.Phase == m.Binding.Phase {
					if c.Config != m.Binding.ConfigSHA {
						return record.Error(ports.ErrBindingChanged)
					}
					seen = true
				}
			}
			if !seen {
				return record.Error(ports.ErrInvalidEvidence)
			}
		}
		slots := len(policy.Members)
		if policy.CrossReview {
			slots *= 2
		}
		if len(g.Members) != slots {
			return record.Error(ports.ErrInvalidEvidence)
		}
		err = tx.QueryRowContext(ctx, `SELECT id,verdict_json FROM reviews WHERE task_id=? AND run_id=? AND round=? AND product_id=? AND reviewer_sha256=? AND reviewer_kind='panel'`,
			ev.Run.Head.Location.Local, ev.Run.Run, a.Round, a.Product, a.Config).Scan(&id, &material)
		if err != nil {
			return err
		}
		verdict, err := decodeVerdict(&material)
		if err != nil || verdict == nil || verdict.Verdict != g.Verdict.Verdict {
			return record.Error(ports.ErrInvalidEvidence)
		}
	} else if id < 1 || record.Get[int64](doc, "group_id") > 0 {
		return record.Error(ports.ErrInvalidEvidence)
	}
	ev.Step, ev.Permit = ports.BudgetSettle, r.permit
	ev.Result = &ports.BudgetResult{Effect: ports.EffectApplied, Receipt: ev.Receipt, Evidence: ev.Evidence, ReviewID: id,
		Verdict: record.Get[string](doc, "verdict"), PriorCalls: r.calls}
	r.previousVerdict, r.product, r.verdictRun = ev.Receipt, a.Product, ev.Run.Run
	r.permit, r.calls = "", nil
	return nil
}

func (r *reviewInventory) approval(ctx context.Context, tx *sql.Tx, ev *ports.BudgetEvent, doc record.Object) error {
	id := record.Get[ports.RequestID](doc, "request_id")
	q, err := question(ctx, tx, id)
	if err != nil {
		return err
	}
	if q.Kind != ports.ReviewBudgetQuestion {
		return nil
	}
	if r.previousVerdict == 0 {
		var raw string
		if err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='run_prepared'`, q.TaskID, ev.Run.Run).Scan(&raw); err != nil {
			return err
		}
		mode, err := record.Decode[ports.RunPreparationMode](raw)
		c := mode.ReviewContinuation
		if err != nil || c == nil || c.Used < 1 || c.RunID == "" || !contract.ValidProduct(c.ProductID) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if err = tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='review_result_recorded'
			AND json_extract(detail_json,'$.product_id')=? AND json_extract(detail_json,'$.verdict')='request_changes' AND id<? ORDER BY id DESC LIMIT 1`,
			q.TaskID, c.RunID, c.ProductID, ev.Receipt).Scan(&r.previousVerdict); err != nil {
			return err
		}
		r.product, r.verdictRun = c.ProductID, c.RunID
	}
	if q.Decision == nil || q.Answer == nil || r.previousVerdict == 0 || r.permit != "" {
		return record.Error(ports.ErrInvalidEvidence)
	}
	ev.Step = ports.BudgetApprove
	ev.Grant = &ports.BudgetApproval{Question: q.ID, Kind: q.Kind, Answer: *q.Answer, Actor: q.Decision.Actor, AnswerEvent: ev.Receipt,
		Product: r.product, LastVerdict: r.previousVerdict, VerdictRun: r.verdictRun, Evidence: ev.Evidence}
	// The enclosing import or delivery checks the source approval against
	// its own generation, including the pre-replacement archive if needed.
	return nil
}
