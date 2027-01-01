package budget

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// MemberChange joins the workflow checkpoint transaction. A failed transfer,
// graph write, or CAS rolls back both the historical seed and the new head.
type MemberChange struct {
	Transfer task.FrozenTransfer
	Seed     *ports.BudgetHistory
}

func (m *MemberChange) Intent() ports.SHA256 {
	if m == nil {
		return ""
	}
	return m.Transfer.Intent
}

func (q BudgetQuery) GraphBudgets(before, after record.Parent, m *MemberChange) error {
	bad := record.Error(ports.ErrBindingChanged)
	if m != nil {
		t := m.Transfer
		if len(after.Graph) != len(before.Graph)+1 || t.Transfer.Next == nil {
			return bad
		}
		rev := after.Graph[len(before.Graph)]
		d := rev.Successor
		var source task.TakeoverSource
		if d == nil || json.Unmarshal(t.Current.Document, &source) != nil {
			return bad
		}
		old, err := before.Child(rev.Receipt.Child)
		if err != nil {
			return err
		}
		child, err := after.Child(rev.Receipt.Child)
		if err != nil {
			return err
		}
		if d.Prior != t.Transfer.Run.Head || d.Intent != t.Intent || d.Source != t.Current.Digest || d.Difference != t.Witness.Contract.DiffSHA || d.Policy != t.Witness.PolicySHA || d.Head != *t.Transfer.Next ||
			rev.Actor != t.Witness.IdentityArchive().Operator || rev.Request.Epoch != before.Epoch || source.Evidence.Version.ControlEpoch != before.Epoch ||
			source.Evidence.Version.GraphRevision != ports.Revision(len(before.Graph)) || source.Evidence.Version.Dependencies != rev.Receipt.Impact ||
			old.Generation != rev.Request.Generation || !ports.Equal(old.RunID, rev.Request.Run) || child.Generation != old.Generation+1 || child.RunID != nil || child.Artifact != nil || child.Approval != nil ||
			!sameMemberJSON(d.Agent, t.Change.Agent) || !sameMemberJSON(d.Reviewer, t.Change.Reviewer) {
			return bad
		}
		if m.Seed != nil {
			seeded, err := q.SeedBudget(*m.Seed)
			if err != nil {
				return err
			}
			if seeded.Head != t.Transfer.Run.Head || seeded.Version != t.ExpectedVersion || seeded.Group != d.Group {
				return bad
			}
		}
		result, err := q.FreezeTransfer(t)
		if err != nil {
			return err
		}
		if result.Head != d.Head || result.Group != d.Group || result.Version != d.Version {
			return bad
		}
	}
	// Advance existing consumer groups in the same transaction that retires
	// their old generation. The integration base is not known yet. Only a
	// later manifest transition may bind the template to that exact base.
	overlays := map[string]*ports.GraphSuccessor{}
	for _, rev := range before.Graph {
		if rev.Successor != nil {
			overlays[rev.Receipt.Child] = rev.Successor
		}
	}
	for _, name := range slices.Sorted(maps.Keys(overlays)) {
		d := overlays[name]
		if m != nil && m.Transfer.Transfer.Run.Head.Location.Key.Child == name {
			continue
		}
		old, err := before.Child(name)
		if err != nil {
			return err
		}
		child, err := after.Child(name)
		if err != nil {
			return err
		}
		advance := child.Generation != old.Generation
		bind := child.Manifest != nil && child.Manifest.Base != "" && (old.Manifest == nil || old.Manifest.Base == "")
		if !advance && !bind {
			continue
		}
		if child.RunID != nil || advance && child.Generation != old.Generation+1 {
			return bad
		}
		var def ports.FrozenSpec
		for _, item := range after.Definition.Children {
			if item.Name == name {
				def = item.Spec
				break
			}
		}
		if def.Digest != d.Replacement {
			return bad
		}
		loc := d.Head.Location
		loc.Key.Generation = old.Generation
		ledger, err := q.ledger(loc, true)
		if err != nil {
			return err
		}
		if ledger.Head.Location != loc || ledger.Group != d.Group || ledger.Open != 0 || ledger.Uncertain != 0 || ledger.current.Run != "" {
			return bad
		}
		prior := ledger.Head
		next := prior
		next.Fence++
		next.Location.Key.Generation = child.Generation
		next.Contract = def.Digest
		if bind {
			frozen, err := contract.RebaseTask(def, child.Manifest.Base, "")
			if err != nil {
				return err
			}
			next.Contract = frozen.Digest
			if !advance && prior.Contract == next.Contract {
				continue
			}
			if !advance && (prior.Contract != def.Digest || ledger.closed.Run != "" || ledger.watermark != 0) {
				return bad
			}
		}
		proof, err := task.EvidenceDigest("member_rebuild/v1", []any{d.Intent, prior, next, child.Manifest})
		if err != nil {
			return err
		}
		ev := ports.BudgetEvent{Step: ports.BudgetAdvance, Run: ports.BudgetRun{Head: prior}, Next: &next, NextReviewer: ledger.Policy.Reviewer, Receipt: ledger.watermark + 1, Evidence: proof}
		if _, err = ledger.applyEvent(ev, !advance); err != nil {
			return err
		}
	}
	return nil
}

func sameMemberJSON(a, b ports.JSONDocument) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	x, e := contract.CanonicalJSON(a)
	y, f := contract.CanonicalJSON(b)
	return e == nil && f == nil && string(x) == string(y)
}
