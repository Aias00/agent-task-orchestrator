package budget

import (
	"database/sql"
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
type FrozenTransfer = task.FrozenTransfer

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
	if evidence.Location.Key.Parent == "" {
		ancestor, err := q.PredecessorIdentity(evidence.Location)
		if err != nil {
			return zero, err
		}
		if err = w.MatchAncestors(ancestor); err != nil {
			return zero, err
		}
	}
	if b.Head == e.Run.Head && b.current.Run != "" {
		return zero, record.Error(ports.ErrBusy)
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
	if b.Head == e.Run.Head {
		if err := task.CheckTransferBudget(b.BudgetSnapshot); err != nil {
			return zero, err
		}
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
	proofs, err := record.JSON(w.IdentityArchive())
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

// PredecessorIdentity supplies the prefix for an independent task's history.
// FreezeTransfer repeats this read under the group lock. A missing transfer
// on a non-root binding cannot be treated as an empty participation history.
func (q BudgetQuery) PredecessorIdentity(loc ports.ExecutionLocation) (task.SuccessorIdentity, error) {
	var zero task.SuccessorIdentity
	if err := q.checkAuthority(loc); err != nil {
		return zero, err
	}
	key, err := bindingKey(loc)
	if err != nil {
		return zero, err
	}
	var location string
	var parent, doc, source, sha sql.NullString
	if err := q.Row(`SELECT m.location,m.predecessor,c.identity_doc,c.source_doc,c.source_sha FROM budget_member m
		LEFT JOIN budget_contract c ON c.binding_key=m.binding_key AND c.group_id=m.group_id AND c.source_binding=m.predecessor
		WHERE m.binding_key=?`, key).Scan(&location, &parent, &doc, &source, &sha); err != nil {
		return zero, err
	}
	bound, err := record.Decode[ports.ExecutionLocation](location)
	if err != nil || bound != loc {
		return zero, record.Error(ports.ErrBindingChanged)
	}
	if !parent.Valid {
		return zero, nil
	}
	// A plain graph rebuild changes the generation and integration base,
	// while preserving the most recent authorized role replacement.
	if loc.Key.Parent != "" && !doc.Valid && !source.Valid && !sha.Valid && loc.Key.Generation > 0 {
		previous := loc
		previous.Key.Generation--
		prior, err := bindingKey(previous)
		if err != nil || string(prior) != parent.String {
			return zero, record.Error(ports.ErrBindingChanged)
		}
		return q.PredecessorIdentity(previous)
	}
	seal := task.TakeoverSeal{Document: ports.JSONDocument(source.String), Digest: ports.SHA256(sha.String)}
	if err := task.RevalidateSource(seal, seal); err != nil {
		return zero, err
	}
	src, err := record.Decode[task.TakeoverSource](source.String)
	if err != nil {
		return zero, err
	}
	prior, err := bindingKey(src.Evidence.Location)
	if err != nil || string(prior) != parent.String || !task.ExecutionSuccessor(src.Evidence.Location, loc) {
		return zero, record.Error(ports.ErrBindingChanged)
	}
	saved, err := record.Decode[task.SuccessorIdentity](doc.String)
	if err != nil {
		return zero, err
	}
	digest, err := saved.Digest()
	if err != nil || digest != src.Evidence.Identity || saved.Subject.ID != src.Evidence.Location.Key.Task {
		return zero, record.Error(ports.ErrStateCorrupt)
	}
	return saved, nil
}

// IdleHead requires the exact current execution, including the node database
// incarnation. A predecessor is never a fresh source for a second chain.
func (q BudgetQuery) IdleHead(loc ports.ExecutionLocation) (*ports.BudgetSnapshot, error) {
	b, err := q.ledger(loc, false)
	if err != nil {
		return nil, err
	}
	if b.Head.Location != loc {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	if b.current.Run != "" || b.Open != 0 || b.Uncertain != 0 {
		return nil, record.Error(ports.ErrBusy)
	}
	return &b.BudgetSnapshot, nil
}

func (q BudgetQuery) PredecessorSeal(loc ports.ExecutionLocation) (seal task.TakeoverSeal, intent ports.SHA256, err error) {
	if err = q.checkAuthority(loc); err != nil {
		return
	}
	key, err := bindingKey(loc)
	if err != nil {
		return
	}
	var raw string
	err = q.Row(`SELECT c.source_doc,c.source_sha,c.intent_id FROM budget_contract c
 JOIN budget_member m ON m.binding_key=c.binding_key AND m.group_id=c.group_id AND m.predecessor=c.source_binding
 JOIN budget_group g ON g.group_id=m.group_id AND g.head_key=m.binding_key WHERE m.binding_key=?`, key).Scan(&raw, &seal.Digest, &intent)
	if err != nil {
		return
	}
	seal.Document = ports.JSONDocument(raw)
	if !contract.ValidSHA(intent) {
		err = rejectBudget()
		return
	}
	err = task.RevalidateSource(seal, seal)
	return
}
