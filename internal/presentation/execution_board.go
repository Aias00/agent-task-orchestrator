package presentation

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ProjectExecutionBoard consumes a persisted reader result. Counts and cursors
// cover the full authorized view, so a member page never changes the totals.
func ProjectExecutionBoard(snapshot ports.ExecutionBoardSnapshot) ports.ExecutionBoardPage {
	page := ports.ExecutionBoardPage{
		Sequence: snapshot.Sequence, NextCursor: snapshot.NextCursor, AssignedCount: snapshot.AssignedCount,
		Filters: snapshot.Filters, MissingSources: append([]ports.ActionItemGap{}, snapshot.MissingSources...),
		Groups: make([]ports.ExecutionBoardGroup, 0, len(snapshot.Groups)),
	}
	for _, source := range snapshot.Groups {
		root := source.Root.TaskID
		group := ports.ExecutionBoardGroup{
			ProjectID: source.ProjectID, Root: ProjectExecutionPhase(root, source.Root), Summary: source.Summary,
			Members: make([]ports.ExecutionCard, 0, len(source.Members)), NextMemberCursor: source.NextMemberCursor,
			MissingSources: append([]ports.ActionItemGap{}, source.MissingSources...),
		}
		for _, member := range source.Members {
			group.Members = append(group.Members, ProjectExecutionPhase(root, member))
		}
		if source.FinalAcceptance != nil {
			final := ProjectExecutionPhase(root, *source.FinalAcceptance)
			group.FinalAcceptance = &final
		}
		page.Groups = append(page.Groups, group)
	}
	return page
}

// ExecutionChildProgress counts current checkpoint passes for the authorized
// ordinary members of the frozen plan. Feed the full member set before any
// presentation filter or member pagination.
func ExecutionChildProgress(definition ports.ParentDefinition, visible []ports.ExecutionPhaseFacts) (passed, total int) {
	frozen := make(map[string]bool, len(definition.Children))
	for _, child := range definition.Children {
		frozen[child.Name] = true
	}
	counted := make(map[ports.TaskID]bool, len(visible))
	for _, member := range visible {
		if member.Kind != ports.ChildTask || member.ChildKey == "__final__" || member.TaskID == "" ||
			counted[member.TaskID] || !frozen[member.ChildKey] {
			continue
		}
		delete(frozen, member.ChildKey)
		counted[member.TaskID] = true
		total++
		if executionMemberPassed(member) {
			passed++
		}
	}
	return passed, total
}

// MatchesExecutionBoardCard shares the phase and personal-answer selectors
// with readers applying authorized board filters. Search is applied by the
// reader against the permitted task metadata.
func MatchesExecutionBoardCard(query ports.ExecutionBoardQuery, card ports.ExecutionCard) bool {
	return (query.DisplayPhase == "" || query.DisplayPhase == card.DisplayPhase) &&
		(query.Responsible == "" || query.Responsible == card.Responsible) &&
		(query.Node == nil || card.Node != nil && *query.Node == *card.Node) &&
		(!query.AssignedToMe || card.AssignedToMe)
}

// ExecutionTechnicalContract extracts required host criteria and whether an
// independent reviewer applies from the frozen contract. Callers attach only
// effective, authority-validated proof summaries (including reviewer config).
func ExecutionTechnicalContract(spec ports.FrozenSpec) *ports.ExecutionTechnicalFacts {
	facts := &ports.ExecutionTechnicalFacts{ReviewerConfigured: spec.Reviewer != nil}
	for _, c := range spec.Contract.Acceptance {
		if c.Kind == ports.CommandCriterion {
			facts.CommandCriteria = append(facts.CommandCriteria, c.ID)
		}
	}
	return facts
}
