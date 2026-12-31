package budget

import (
	"math"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type pendingGrant struct {
	Source      ports.SHA256
	Question    ports.RequestID
	Answer      ports.EventID
	Series      ports.SHA256
	Used, Limit int
	Digest      ports.SHA256
}

type reviewChange struct {
	Run     ports.BudgetRun
	Product ports.ProductID
	Verdict ports.EventID
	Config  ports.SHA256
}

// Only an exhausted, bound verdict series can produce a grant. Inherited
// questions refer to the source execution even after it leaves the head.
func (b *BudgetTx) approve(e ports.BudgetEvent) error {
	grant := e.Grant
	if err := b.checkRun(e.Run); err != nil && (b.current.Run != "" || b.closed != e.Run || e.Receipt <= b.watermark) {
		return err
	}
	if grant == nil || grant.Kind != ports.ReviewBudgetQuestion || grant.Question == "" || grant.Actor == "" ||
		grant.LastVerdict <= 0 || grant.AnswerEvent <= grant.LastVerdict || !contract.ValidProduct(grant.Product) ||
		b.pending != nil || b.Open != 0 || b.Review.Used != b.Review.Limit || b.Review.Limit <= 0 ||
		b.lastChange == nil || b.lastChange.Run.Head != e.Run.Head || b.lastChange.Run.Run != e.Run.Run && grant.VerdictRun != b.lastChange.Run.Run ||
		grant.VerdictRun != "" && grant.VerdictRun != b.lastChange.Run.Run || b.lastChange.Product != grant.Product ||
		b.lastChange.Verdict != grant.LastVerdict || b.lastChange.Config != b.Policy.Reviewer {
		return record.Error(ports.ErrInvalidEvidence)
	}
	n, err := task.ReviewBudget(grant.Answer)
	if err != nil || b.Review.Used > math.MaxInt-n {
		return record.Error(ports.ErrInvalidEvidence)
	}
	doc, err := record.JSON(grant)
	if err != nil {
		return err
	}
	sha := record.Digest([]byte(doc))
	err = b.change(`INSERT INTO budget_grant(group_id,source_binding,question_id,answer_ref,series,original_limit,
        used_at_grant,increment,effective_limit,approval) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		b.Group, b.key, grant.Question, grant.AnswerEvent, b.Review.Series, b.Review.Limit, b.Review.Used, n, b.Review.Used+n, doc)
	if err != nil {
		return err
	}
	b.pending = &pendingGrant{b.key, grant.Question, grant.AnswerEvent, b.Review.Series, b.Review.Used, b.Review.Limit, sha}
	b.Pending, b.PendingQuestion = n, grant.Question
	return nil
}

func (b *BudgetTx) applyApproval(key ports.SHA256, d *ports.BudgetDecision) error {
	g := b.pending
	if g == nil || b.Pending <= 0 || b.PendingQuestion != g.Question || b.Review.Series != g.Series || b.Review.Used != g.Used || b.Review.Limit != g.Limit {
		return record.Error(ports.ErrBindingChanged)
	}
	var raw string
	if err := b.Row(`SELECT approval FROM budget_grant WHERE group_id=? AND source_binding=? AND question_id=?
        AND answer_ref=? AND series=? AND original_limit=? AND used_at_grant=? AND increment=? AND applied_event IS NULL`,
		b.Group, g.Source, g.Question, g.Answer, g.Series, g.Limit, g.Used, b.Pending).Scan(&raw); err != nil {
		return err
	}
	if record.Digest([]byte(raw)) != g.Digest {
		return record.Error(ports.ErrStateCorrupt)
	}
	if err := b.change(`UPDATE budget_grant SET applied_event=? WHERE group_id=? AND source_binding=?
        AND question_id=? AND answer_ref=? AND applied_event IS NULL`, key, b.Group, g.Source, g.Question, g.Answer); err != nil {
		return err
	}
	b.Review.Limit = g.Used + b.Pending
	b.Approved += b.Pending
	d.GrantApplied = g.Question
	b.pending, b.Pending, b.PendingQuestion = nil, 0, ""
	return nil
}

// Preparation applies at most one pre-existing decision. It has no action
// permit and consumes no failure or review allowance.
func (b *BudgetTx) prepare(e ports.BudgetEvent, key ports.SHA256, d *ports.BudgetDecision) error {
	if !task.BudgetRunValid(e.Run) || b.Open != 0 || b.activeRound != "" {
		return record.Error(ports.ErrBindingChanged)
	}
	if !b.importing && (e.ExpectedCursor != b.Cursor || e.Receipt <= b.watermark || b.current.Run != "" && e.Run.OwnerEpoch <= b.current.OwnerEpoch) {
		return record.Error(ports.ErrBindingChanged)
	}
	b.repair = nil
	preparation, err := record.JSON(e)
	if err != nil {
		return err
	}
	var grant any
	if b.pending != nil && !e.Run.VerificationOnly {
		if err = b.applyApproval(key, d); err != nil {
			return err
		}
		grant = string(d.GrantApplied)
		if err = b.storeWindow("review", "", b.Review, key); err != nil {
			return err
		}
	}
	if err = b.change(`INSERT INTO budget_preparation(group_id,binding_key,run_id,prepare_id,preparation,applied_grant)
        VALUES(?,?,?,?,?,?)`, b.Group, b.key, e.Run.Run, key, preparation, grant); err != nil {
		return err
	}
	b.current, b.closed = e.Run, ports.BudgetRun{}
	d.Phase = "prepared"
	return nil
}

// VerifyPreparation projects the only allowed change from the frozen read
// set. A valid request hash authenticates the input, not the returned windows.
// Recompute the decision also when reading a saved acknowledgement after a
// restart, without depending on the authority's current (possibly newer) head.
func VerifyPreparation(admit *ports.BudgetAdmission, e ports.BudgetEvent, d ports.BudgetDecision) error {
	if admit == nil || e.Step != ports.BudgetPrepare || admit.Head != e.Run.Head || admit.Cursor != e.ExpectedCursor ||
		admit.Open != 0 || admit.Uncertain != 0 || admit.Pending < 0 || (admit.Pending == 0) != (admit.PendingQuestion == "") {
		return record.Error(ports.ErrBindingChanged)
	}
	var b BudgetTx
	b.BudgetSnapshot = admit.BudgetSnapshot
	var err error
	b.key, err = bindingKey(b.Head.Location)
	if err != nil {
		return err
	}
	key, err := b.requestKey(e)
	if err != nil {
		return err
	}
	want := ports.BudgetDecision{Run: e.Run, Phase: "prepared"}
	want.RequestSHA, err = task.EvidenceDigest("budget_request/v1", e)
	if err != nil {
		return err
	}
	b.Version++
	b.Cursor, err = contract.Digest([]any{"budget_cursor/v1", b.Cursor, key, want.RequestSHA, b.Version})
	if err != nil {
		return err
	}
	if b.Pending > 0 && !e.Run.VerificationOnly {
		if b.Review.Used != b.Review.Limit || b.Review.Limit <= 0 || b.Pending > math.MaxInt-b.Review.Limit || b.Pending > math.MaxInt-b.Approved {
			return record.Error(ports.ErrInvalidEvidence)
		}
		want.GrantApplied = b.PendingQuestion
		b.Review.Limit += b.Pending
		b.Approved += b.Pending
		b.Pending, b.PendingQuestion = 0, ""
	}
	want.BudgetSnapshot = b.BudgetSnapshot
	if !reflect.DeepEqual(d, want) {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}
