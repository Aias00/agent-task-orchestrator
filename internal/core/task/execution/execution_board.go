package execution

import (
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ProjectExecutionBoard consumes a persisted reader result. Counts and cursors
// cover the full authorized view, so a member page never changes the totals.
func ProjectExecutionBoard(snapshot ports.ExecutionBoardSnapshot) ports.ExecutionBoardPage {
	page := ports.ExecutionBoardPage{
		ViewDigest: snapshot.ViewDigest, Sequence: snapshot.Sequence, NextCursor: snapshot.NextCursor, AssignedCount: snapshot.AssignedCount,
		Filters: snapshot.Filters, MissingSources: append([]ports.ActionItemGap{}, snapshot.MissingSources...),
		Insights: snapshot.Insights,
		Groups:   make([]ports.ExecutionBoardGroup, 0, len(snapshot.Groups)),
	}
	for _, source := range snapshot.Groups {
		root := source.Root.TaskID
		group := ports.ExecutionBoardGroup{
			ProjectID: source.ProjectID, Root: ProjectExecutionPhase(root, source.Root), RootMatched: source.RootMatched, Summary: source.Summary,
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

// MatchesExecutionBoardCard searches only the caller-visible card by the same
// fields on both authorities, before pagination.
func MatchesExecutionBoardCard(query ports.ExecutionBoardQuery, card ports.ExecutionCard) bool {
	return (query.DisplayPhase == "" || query.DisplayPhase == card.DisplayPhase) &&
		(query.Responsible == "" || query.Responsible == card.Responsible) &&
		(query.Node == nil || card.Node != nil && *query.Node == *card.Node) &&
		(!query.AssignedToMe || card.AssignedToMe) && matchesBoardSearch(query.Search, card)
}

// ExecutionWorkerStarts totals only a complete count of the visible members.
func ExecutionWorkerStarts(members []ports.ExecutionPhaseFacts) *int {
	total := 0
	for _, member := range members {
		if member.WorkerStarts == nil {
			return nil
		}
		total += *member.WorkerStarts
	}
	return &total
}

func matchesBoardSearch(search string, card ports.ExecutionCard) bool {
	if search == "" {
		return true
	}
	var run string
	if card.RunID != nil {
		run = string(*card.RunID)
	}
	values := []string{string(card.TaskID), card.Title, card.ChildKey, run, string(card.ProductID), string(card.RawReason), string(card.Reason)}
	kind, term, qualified := strings.Cut(search, ":")
	if qualified {
		switch kind {
		case "task":
			values = values[:3]
		case "run":
			values = values[3:4]
		case "product":
			values = values[4:5]
		case "error":
			values = values[5:]
		default:
			term = search
		}
		search = strings.TrimSpace(term)
	}
	return search != "" && slices.ContainsFunc(values, func(value string) bool {
		return strings.Contains(strings.ToLower(value), search)
	})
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
