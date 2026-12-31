package budget

import (
	"encoding/json"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// FrozenTransfer is the authority read set, never transport input. The local
// writer re-reads the seal under its source lock. The cluster writer holds the
// matching immutable source receipt and policy lock.
type FrozenTransfer struct {
	Intent           ports.SHA256
	Preview, Current task.TakeoverSeal
	Old              ports.TaskRecord
	Change           contract.SuccessorChange
	Witness          task.SuccessorWitness
	ExpectedVersion  int64
	Transfer         ports.BudgetEvent
}

func reviewerDocument(cfg *ports.ReviewerConfig) any {
	if cfg == nil {
		return nil
	}
	return string(cfg.Document)
}

// FreezeTransfer persists both sides of the role delta and the execution
// evidence atomically with movement of the group's head. The caller may still
// roll back the enclosing task/graph transaction.
func (q BudgetQuery) FreezeTransfer(req FrozenTransfer) (ports.BudgetDecision, error) {
	var zero ports.BudgetDecision
	if err := task.RevalidateSource(req.Preview, req.Current); err != nil {
		return zero, err
	}
	var src task.TakeoverSource
	if json.Unmarshal(req.Current.Document, &src) != nil || src.Version != 1 || !contract.ValidSHA(req.Intent) {
		return zero, rejectBudget()
	}
	w, e := req.Witness, req.Transfer
	old := req.Old
	evidence := src.Evidence
	if e.Step != ports.BudgetAdvance || e.Next == nil || evidence.Location != e.Run.Head.Location ||
		evidence.Spec != old.Spec.Digest || old.Spec.Digest != e.Run.Head.Contract ||
		w.PolicySHA != evidence.Policy || w.Digest != evidence.Identity || !contract.ValidSHA(w.Digest) ||
		w.Contract.PreviousReviewer != evidence.Reviewer || old.Summary.Task.ID != evidence.Location.Key.Task {
		return zero, rejectBudget()
	}
	if err := w.MatchSource(src, old, e.Next.Location.Site); err != nil {
		return zero, err
	}
	derived, err := contract.FreezeSuccessor(old.Spec, old.Reviewer, req.Change, w.PolicySHA)
	if err != nil {
		return zero, err
	}
	if !reflect.DeepEqual(derived, w.Contract) || derived.Spec.Digest != e.Next.Contract ||
		derived.Reviewer != nil && e.NextReviewer != derived.Reviewer.Digest || derived.Reviewer == nil && e.NextReviewer != "" {
		return zero, rejectBudget()
	}
	digest, err := task.EvidenceDigest("execution_contract/v1", []any{req.Intent, req.Current.Digest, w.Digest, w.Contract.DiffSHA, e.Next, req.ExpectedVersion})
	if err != nil {
		return zero, err
	}
	if digest != e.Evidence {
		return zero, record.Error(ports.ErrBindingChanged)
	}
	b, err := q.ledger(e.Run.Head.Location, true)
	if err != nil {
		return zero, err
	}
	prior := b.key
	limits, err := task.SuccessorBudgetPolicy(old.Spec, old.Reviewer)
	if err != nil {
		return zero, err
	}
	if b.Head == e.Run.Head && (!reflect.DeepEqual(b.Policy, limits) || b.Cursor != evidence.Version.Budget || b.Version != req.ExpectedVersion || b.Policy.Reviewer != evidence.Reviewer) {
		return zero, record.Error(ports.ErrStaleRequest)
	}
	// Admission is a dry run. A pending increment belongs to the first
	// eligible preparation, never to the transfer itself.
	if b.Head == e.Run.Head && (b.Execution.Used >= b.Execution.Limit || b.Verification.Used >= b.Verification.Limit ||
		b.Review.Limit > 0 && b.Review.Used >= b.Review.Limit+b.Pending) {
		return zero, record.Error(ports.ErrBusy)
	}
	// A replacement can switch a slot to or from ACPX. Apply the new
	// adapter's format limit with the config digest, leaving the consumed
	// series and any approved extension on the original group.
	if b.Head == e.Run.Head && derived.Reviewer != nil {
		replacement, err := task.SuccessorBudgetPolicy(derived.Spec, derived.Reviewer)
		if err != nil {
			return zero, err
		}
		b.Policy.SingleFormat = replacement.SingleFormat
	}
	d, err := b.apply(e)
	if err != nil {
		return zero, err
	}
	if d.Head != *e.Next || d.Version != req.ExpectedVersion+1 {
		return zero, record.Error(ports.ErrBindingChanged)
	}
	next, err := bindingKey(d.Head.Location)
	if err != nil {
		return zero, err
	}
	diff, err := record.JSON(derived.Changes)
	if err != nil {
		return zero, err
	}
	proofs, err := record.JSON([]any{w.PolicySHA, w.HistorySHA, w.Author, w.Reviewers, w.History, w.Digest})
	if err != nil {
		return zero, err
	}
	n, err := q.Exec(`INSERT INTO budget_contract(binding_key,source_binding,intent_id,group_id,before_contract,before_reviewer,
        after_contract,after_reviewer,difference,source_doc,source_sha,identity_doc,digest,ledger_version)
        VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(binding_key) DO NOTHING`, next, prior, req.Intent, b.Group, string(old.Spec.Document),
		reviewerDocument(old.Reviewer), string(derived.Spec.Document), reviewerDocument(derived.Reviewer), diff, string(req.Current.Document),
		req.Current.Digest, proofs, digest, d.Version)
	if err != nil {
		return zero, err
	}
	if n == 0 {
		var stored string
		if err = q.Row("SELECT digest FROM budget_contract WHERE binding_key=? AND source_binding=? AND group_id=?", next, prior, b.Group).Scan(&stored); err != nil {
			return zero, err
		}
		if stored != string(digest) {
			return zero, record.Error(ports.ErrRequestConflict)
		}
	}
	return d, nil
}
