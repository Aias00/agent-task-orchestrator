package execution

import (
	"cmp"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type insightsKey struct {
	phase       ports.DisplayPhase
	responsible ports.ExecutionResponsible
}

type insightsCounts struct {
	matching, standalone, inbox int
}

// BoardInsights accumulates authorized matches from the same projected cards
// that drive the board. Readers feed it before applying root and member cursors.
type BoardInsights struct {
	seen    map[ports.TaskID]bool
	buckets map[insightsKey]insightsCounts
}

func (b *BoardInsights) Add(project *ports.ProjectID, card ports.ExecutionCard) {
	if b.seen == nil {
		b.seen = make(map[ports.TaskID]bool)
		b.buckets = make(map[insightsKey]insightsCounts)
	}
	if b.seen[card.TaskID] {
		return
	}
	b.seen[card.TaskID] = true
	key := insightsKey{card.DisplayPhase, card.Responsible}
	counts := b.buckets[key]
	counts.matching++
	if project == nil && card.Kind == ports.StandaloneTask {
		counts.standalone++
	}
	// Use the workbench inbox eligibility rule. A binding without a current,
	// answerable occurrence and manual acceptance are both outside that view.
	if card.DisplayPhase != ports.PhaseAwaitingAcceptance && card.AssignedToMe &&
		slices.Contains(card.AllowedActions, "answer") && slices.ContainsFunc(card.Questions, func(ref ports.ExecutionQuestionRef) bool {
		return ref.OccurrenceID != ""
	}) {
		counts.inbox++
	}
	b.buckets[key] = counts
}

func (b *BoardInsights) Result() *ports.ExecutionBoardInsights {
	out := &ports.ExecutionBoardInsights{
		Matching: []ports.ExecutionInsightsBucket{}, Standalone: []ports.ExecutionInsightsBucket{}, Inbox: []ports.ExecutionInsightsBucket{},
	}
	keys := make([]insightsKey, 0, len(b.buckets))
	for key := range b.buckets {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b insightsKey) int {
		return cmp.Or(cmp.Compare(a.phase, b.phase), cmp.Compare(a.responsible, b.responsible))
	})
	appendBucket := func(dst []ports.ExecutionInsightsBucket, key insightsKey, count int) []ports.ExecutionInsightsBucket {
		if count == 0 {
			return dst
		}
		return append(dst, ports.ExecutionInsightsBucket{DisplayPhase: key.phase, Responsible: key.responsible, Count: count})
	}
	for _, key := range keys {
		counts := b.buckets[key]
		out.Matching = appendBucket(out.Matching, key, counts.matching)
		out.Standalone = appendBucket(out.Standalone, key, counts.standalone)
		out.Inbox = appendBucket(out.Inbox, key, counts.inbox)
	}
	return out
}
