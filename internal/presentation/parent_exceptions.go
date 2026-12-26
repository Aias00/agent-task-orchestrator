package presentation

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// BuildUnifiedParentReport implements "unified reporting, per-item decisions":
//   - Filters items strictly by the recipient's visibility predicate first so
//     counts and summaries never leak hidden members.
//   - Groups same-cause member alerts into one concise summary with evidence
//     links to cut notification noise.
//   - Strictly preserves every distinct occurrence_id as its own decision entry;
//     answering one item never cancels or resolves sibling items.
func BuildUnifiedParentReport(
	parentID ports.TaskID,
	generation *ports.Generation,
	items []ports.ParentDecisionItem,
	allowed func(ports.ParentDecisionItem) bool,
) ports.UnifiedParentReport {
	out := ports.UnifiedParentReport{
		ParentTaskID: parentID,
		Generation:   generation,
	}
	type groupKey struct {
		cause    string
		category string
	}
	groups := map[groupKey]*ports.UnifiedExceptionGroup{}
	var order []groupKey

	for _, item := range items {
		if allowed != nil && !allowed(item) {
			continue
		}
		out.VisibleItems++
		key := groupKey{cause: item.CauseCode, category: item.Category}
		g, ok := groups[key]
		if !ok {
			g = &ports.UnifiedExceptionGroup{
				CauseCode: item.CauseCode,
				Category:  item.Category,
			}
			groups[key] = g
			order = append(order, key)
		}
		g.VisibleCount++
		g.Decisions = append(g.Decisions, item)
		if item.ExecutionUnknown {
			g.ExecutionUnknown = true
		}
		if item.ActionTaken != "" && !slices.Contains(g.ActionsTaken, item.ActionTaken) {
			g.ActionsTaken = append(g.ActionsTaken, item.ActionTaken)
		}
		if item.EvidencePath != "" && !slices.Contains(g.EvidenceLinks, item.EvidencePath) {
			g.EvidenceLinks = append(g.EvidenceLinks, item.EvidencePath)
		}
	}

	for _, key := range order {
		g := groups[key]
		if g.VisibleCount == 1 {
			g.Summary = g.Decisions[0].Summary
		} else {
			names := make([]string, 0, len(g.Decisions))
			for _, d := range g.Decisions {
				if d.ChildKey != "" {
					names = append(names, d.ChildKey)
				} else {
					names = append(names, string(d.TaskID))
				}
			}
			g.Summary = fmt.Sprintf("%d visible items share %s (%s); decide each occurrence independently.", g.VisibleCount, g.CauseCode, strings.Join(names, ", "))
		}
		out.Groups = append(out.Groups, *g)
	}
	return out
}

// DeduplicateRecipientReports merges duplicate cross-channel reports ONLY when
// event_key, task_id, task generation, and destination all match. Matching
// cause_code alone never cancels a pending item or merges distinct generations
// or destinations.
func DeduplicateRecipientReports(reports []ports.RecipientReport) []ports.RecipientReport {
	type dedupeKey struct {
		eventKey    string
		taskID      ports.TaskID
		hasGen      bool
		generation  ports.Generation
		destination string
	}
	seen := map[dedupeKey]bool{}
	out := make([]ports.RecipientReport, 0, len(reports))
	for _, r := range reports {
		if r.EventKey == "" || r.TaskID == "" || r.Destination == "" {
			// Cannot prove event + task + destination identity -> preserve safely.
			out = append(out, r)
			continue
		}
		k := dedupeKey{
			eventKey:    r.EventKey,
			taskID:      r.TaskID,
			destination: r.Destination,
		}
		if r.Generation != nil {
			k.hasGen = true
			k.generation = *r.Generation
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	return out
}
