package parent

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// StallGraph is built from one checkpoint. It holds only readable references.
// The complete checkpoint is kept by the authority for its final version fence.
type StallGraph struct {
	Root    task.StallFacts
	Members []task.StallFacts
}

func StallGraphFacts(ctx context.Context, a ports.Authorizer, c ports.Caller, p ports.ParentSnapshot) StallGraph {
	revision := ports.Revision(p.Epoch)
	g := StallGraph{Root: task.StallFacts{StallEvidence: task.StallEvidence{
		Binding: task.StallBinding{Task: p.Task.ID, ParentGraph: true, Revision: &revision},
		State:   p.Status,
	}}}
	g.Root.StopRequested = p.Stop && p.Status != "stopped"
	visible := map[ports.TaskID]bool{}
	members := append(slices.Clone(p.Children), p.Final)
	for _, ch := range members {
		if MemberEvidenceAllowed(ctx, a, c, ch) {
			visible[ch.Task.ID] = true
		}
	}
	for _, ch := range members {
		if !visible[ch.Task.ID] {
			continue
		}
		m := memberStallFacts(p, ch, visible)
		g.Members = append(g.Members, m)
	}
	checkpoint, err := json.Marshal(struct {
		Epoch   ports.Epoch
		State   ports.TaskState
		Stop    bool
		Members []task.StallFacts
	}{p.Epoch, p.Status, p.Stop, g.Members})
	if err != nil {
		g.Root.Missing = append(g.Root.Missing, task.StallGap{Scope: "binding", Reason: "graph_revision_unavailable", Critical: true})
	}
	if err == nil {
		g.Root.Binding.GraphRevision = contract.SHA256(checkpoint)
	}
	for i := range g.Members {
		m := &g.Members[i]
		m.Binding.GraphRevision = g.Root.Binding.GraphRevision
		for _, gap := range m.Missing {
			if gap.Critical {
				g.Root.Missing = append(g.Root.Missing, task.StallGap{Scope: gap.Scope, Reason: gap.Reason, Critical: true, Ref: &task.StallEvidenceRef{StallBinding: m.Binding, Source: "parent_checkpoint"}})
			}
		}
		g.Root.Refs = append(g.Root.Refs, task.StallEvidenceRef{StallBinding: m.Binding, Source: "parent_checkpoint"})
	}
	return g
}

func memberStallFacts(p ports.ParentSnapshot, ch ports.ChildSnapshot, visible map[ports.TaskID]bool) task.StallFacts {
	revision := ports.Revision(p.Epoch)
	var f task.StallFacts
	f.Binding = task.StallBinding{Task: p.Task.ID, Child: ch.Task.ID, Generation: &ch.Generation, Revision: &revision, Undispatched: ch.RunID == nil}
	if !ports.Equal(ch.Task.Generation, &ch.Generation) {
		f.Missing = append(f.Missing, task.StallGap{Scope: "binding", Reason: "checkpoint_generation_mismatch", Critical: true})
	}
	if ch.RunID != nil {
		f.Binding.Run = *ch.RunID
	}
	f.State = ports.TaskState(ch.State)
	var checkpoint struct {
		Current *task.StallRevalidation `json:"revalidation"`
		Last    *task.StallRevalidation `json:"last_revalidation"`
		Reason  ports.ErrorCode         `json:"error"`
		Hold    json.RawMessage         `json:"dependency_hold"`
	}
	if len(ch.Document) > 0 && json.Unmarshal(ch.Document, &checkpoint) != nil {
		f.Missing = append(f.Missing, task.StallGap{Scope: "binding", Reason: "checkpoint_unreadable", Critical: true})
		return f
	}
	f.Reason = checkpoint.Reason
	f.Revalidation, f.LastRevalidation = checkpoint.Current, checkpoint.Last
	def := task.FinalDefinition(p.Definition)
	for _, d := range p.Definition.Children {
		if d.Name == ch.Task.ChildName {
			def = d
			break
		}
	}
	for _, r := range []*task.StallRevalidation{f.Revalidation, f.LastRevalidation} {
		if r != nil && def.Spec.Contract.MaxAttempts > 0 {
			r.MaxAttempts = &def.Spec.Contract.MaxAttempts
		}
	}
	// Blocked members do not occupy a slot and may keep their local
	// pause even after the graph settles. Only graph resume clears Stop.
	f.StopRequested = p.Stop
	if staleStallPin(f) {
		if f.Reason == "" {
			f.Reason = ports.ErrProductChanged
		}
		f.Revalidation = nil
		return f
	}
	if ch.Artifact != nil && len(f.Missing) == 0 && artifactMatches(ch, *ch.Artifact) {
		f.RetainedProduct = ch.Artifact.ProductID
		for _, other := range append(slices.Clone(p.Children), p.Final) {
			if visible[other.Task.ID] && other.State != "invalidated" && other.State != "invalidating" && other.State != "resetting" && other.Task.ID != ch.Task.ID && slices.ContainsFunc(DependencyEvidence(p, other), func(row ports.DependencyExplanation) bool {
				return row.TaskID == ch.Task.ID && row.Reason != "dependency_unobserved" && row.Reason != ""
			}) {
				f.AffectedDependents = append(f.AffectedDependents, other.Task.ID)
			}
		}
	} else if ch.Artifact != nil || f.Revalidation != nil {
		f.Missing = append(f.Missing, task.StallGap{Scope: "product", Reason: "invalid_checkpoint_pin", Critical: true})
	}
	f.DependencyHold = len(checkpoint.Hold) > 0 && string(checkpoint.Hold) != "null"
	for _, dep := range DependencyEvidence(p, ch) {
		if dep.Reason == "" || dep.Reason == "dependency_unobserved" && !f.DependencyHold {
			continue
		}
		if ch.RunID == nil || f.DependencyHold {
			f.DependencyHold = true
			if visible[dep.TaskID] {
				f.WaitingFor = append(f.WaitingFor, dep)
			}
		}
	}
	return f
}

// JoinStallMember is called after validating the observed run and generation.
// Never attach current pins, decisions or dependency holds to a historical run.
func (g StallGraph) JoinStallMember(f *task.StallFacts) {
	if f.Historical {
		return
	}
	for _, m := range g.Members {
		if m.Binding.Child != f.Binding.Child {
			continue
		}
		f.Binding.GraphRevision = m.Binding.GraphRevision
		if m.Binding.GraphRevision == "" {
			f.Missing = append(f.Missing, task.StallGap{Scope: "binding", Reason: "graph_revision_unavailable", Critical: true})
		}
		f.Refs = append(f.Refs, task.StallEvidenceRef{StallBinding: m.Binding, Source: "parent_checkpoint"})
		f.Missing = append(f.Missing, m.Missing...)
		f.Revalidation, f.LastRevalidation = m.Revalidation, m.LastRevalidation
		f.RetainedProduct, f.AffectedDependents = m.RetainedProduct, m.AffectedDependents
		f.DependencyHold, f.WaitingFor = m.DependencyHold, m.WaitingFor
		f.StopRequested = f.StopRequested || m.StopRequested
		if f.StopRequested {
			f.Question = nil
		}
		if m.State == "unknown" && f.Uncertainty == "" {
			f.Uncertainty = ports.ErrExecutionUnknown
		}
		if m.State != f.State || m.Reason != "" && m.Reason != f.Reason || m.Revalidation != nil || m.DependencyHold {
			if (task.UnknownActionState(string(f.State), &f.Reason) || f.State == "reconciling") && f.Uncertainty == "" {
				f.Uncertainty = ports.ErrExecutionUnknown
			}
			f.State, f.Reason = m.State, m.Reason
			f.Question = nil
		}
		// A settled pause may be observed while the graph is already retiring
		// its artifact or admitting another execution. The rounds remain history.
		stale := staleStallPin(m)
		if stale {
			f.Binding.Product = ""
			f.DependencyHold = false
			f.WaitingFor = nil
		}
		if stale || m.State != "blocked" && m.State != "failed" || task.NeedsManualAcceptance(string(m.State), &m.Reason) {
			f.Verification, f.Diagnostic = nil, nil
			f.FailureEvent = 0
			f.RepairEligible = false
		}
		return
	}
}

// UndispatchedStall resolves an unadmitted dependency from the graph itself.
// Do not query a stale task row on a node from an earlier generation.
func (g StallGraph) UndispatchedStall(ch *ports.ChildSnapshot, run *ports.RunID) (task.StallFacts, bool) {
	if ch == nil || run != nil || ch.RunID != nil {
		return task.StallFacts{}, false
	}
	for _, m := range g.Members {
		if m.Binding.Child == ch.Task.ID {
			return m, true
		}
	}
	return task.StallFacts{}, false
}

func (g StallGraph) CanRead(id ports.TaskID) bool {
	return slices.ContainsFunc(g.Members, func(m task.StallFacts) bool { return m.Binding.Child == id })
}

func staleStallPin(m task.StallFacts) bool {
	return m.State == "invalidating" || m.State == "invalidated" || m.State == "resetting" || m.Reason == ports.ErrProductChanged
}

func (g StallGraph) Goal(p ports.ParentSnapshot, ch *ports.ChildSnapshot) string {
	if ch == nil {
		return p.Definition.Spec.Contract.Objective
	}
	if !g.CanRead(ch.Task.ID) {
		return ""
	}
	for _, child := range p.Definition.Children {
		if child.Name == ch.Task.ChildName {
			return child.Spec.Contract.Objective
		}
	}
	if ch.Task.ID == p.Final.Task.ID {
		return task.FinalDefinition(p.Definition).Spec.Contract.Objective
	}
	return ""
}
