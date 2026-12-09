package chatbot

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

const (
	chatHistoryTurns = 5
	chatHistoryAge   = 7 * 24 * time.Hour
)

func (r *runtime) Admit(ctx context.Context, host webhook.ChatHost, m webhook.ChatMessage, routes webhook.ChatRoutes, now time.Time) (bool, error) {
	scope, err := r.Scope(m, routes)
	if err != nil {
		return false, err
	}
	policy := webhook.ChatTurnAdmission{Scope: scope, FollowSince: now.Add(-chatHistoryAge),
		LegacyParent: !(r.chat.operations && isOperationCommand(m.Material))}
	if m.Threaded {
		policy.Summary = summarize(m.ID, m.Material, m.Direct)
	}
	return host.AdmitTurn(ctx, policy)
}

func (w chatWorker) chatHistory(ctx context.Context, c webhook.ChatTurnRecord) ([]chatLine, error) {
	history, err := w.host.RecentTurns(ctx, c, c.AdmittedAt.Add(-chatHistoryAge), chatHistoryTurns)
	if err != nil {
		return nil, err
	}
	slices.Reverse(history)
	lines := make([]chatLine, 0, 2*len(history))
	for _, t := range history {
		if !isOperationCommand(t.Prompt) {
			lines = append(lines, chatLine{"user", t.Prompt}, chatLine{"assistant", t.Answer})
		}
	}
	return lines, nil
}
