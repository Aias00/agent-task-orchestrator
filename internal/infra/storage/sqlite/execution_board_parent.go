package sqlite

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func applyBoardPhase(anchor record.BoardPhase, f *ports.ExecutionPhaseFacts) {
	card := execution.ProjectExecutionPhase(f.TaskID, *f)
	if anchor.Matches(*f, card.DisplayPhase) {
		at := record.Time(anchor.At)
		f.PhaseSince = &at
	}
}

func boardApplyParentPhase(parent *record.Parent, f *ports.ExecutionPhaseFacts) {
	applyBoardPhase(parent.BoardPhases[f.TaskID], f)
}

// trackParentBoardPhases compares authoritative checkpoint facts. Entries with
// no previous timestamp remain unknown until an actual checkpoint transition.
func trackParentBoardPhases(p *record.Parent, before *record.Parent, at float64) {
	var previous map[ports.TaskID]ports.ExecutionPhaseFacts
	p.BoardPhases = make(map[ports.TaskID]record.BoardPhase)
	if before != nil {
		previous = parentBoardFacts(before.ParentSnapshot)
	}
	for id, f := range parentBoardFacts(p.ParentSnapshot) {
		phase := execution.ProjectExecutionPhase(id, f).DisplayPhase
		if phase == ports.PhaseUnknown {
			continue
		}
		if before != nil {
			if prior := before.BoardPhases[id]; prior.Matches(f, phase) {
				p.BoardPhases[id] = prior
				continue
			}
			if prior, ok := previous[id]; ok && record.NewBoardPhase(prior, execution.ProjectExecutionPhase(id, prior).DisplayPhase, at).Matches(f, phase) {
				continue
			}
		}
		p.BoardPhases[id] = record.NewBoardPhase(f, phase, at)
	}
}

func parentBoardFacts(p ports.ParentSnapshot) map[ports.TaskID]ports.ExecutionPhaseFacts {
	out := map[ports.TaskID]ports.ExecutionPhaseFacts{p.Task.ID: execution.ParentExecutionPhaseFacts(p)}
	byKey := make(map[string]ports.ExecutionPhaseFacts)
	definitions := boardDefinitions(p.Definition)
	for _, member := range append(slices.Clone(p.Children), p.Final) {
		f := boardMemberFacts(p, member, definitions[member.Task.ChildName])
		byKey[f.ChildKey] = f
	}
	for _, d := range append(slices.Clone(p.Definition.Children), task.FinalDefinition(p.Definition)) {
		if f, ok := byKey[d.Name]; ok {
			boardDependencies(&f, d, byKey, byKey)
			out[f.TaskID] = f
		}
	}
	return out
}

func boardDefinitions(p ports.ParentDefinition) map[string]ports.ChildDefinition {
	definitions := make(map[string]ports.ChildDefinition, len(p.Children)+1)
	for _, d := range p.Children {
		definitions[d.Name] = d
	}
	definitions[record.Final] = task.FinalDefinition(p)
	return definitions
}

func boardMemberFacts(p ports.ParentSnapshot, ch ports.ChildSnapshot, d ports.ChildDefinition) ports.ExecutionPhaseFacts {
	authorized := false
	if key := record.ConflictKey(p.Task.ID, ch); key != "" && record.RepairAllowed(p.Task.ID) {
		fields := record.Get[record.Object](record.Object{"child": ch.Document}, "child")
		current := record.CurrentConflictRepair(p.Task.ID, ch, fields)
		digest := task.ConflictRepairAuthorization(p.Definition.Spec.Contract, d.Spec.Contract)
		authorized = digest != "" && current.Authorization == digest
	}
	return execution.MemberExecutionPhaseFacts(p, ch, authorized)
}
