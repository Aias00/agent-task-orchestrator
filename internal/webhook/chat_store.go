package webhook

import (
	"context"
	"slices"
	"time"
)

const (
	chatHistoryTurns = 5
	chatHistoryAge   = 7 * 24 * time.Hour
)

func (h chatHost) admitChat(ctx context.Context, m message, routes projectGroup, now time.Time) (bool, error) {
	scope, err := h.cfg.chat.scope(m, routes)
	if err != nil {
		return false, err
	}
	policy := chatAdmissionPolicy{Scope: scope, FollowSince: now.Add(-chatHistoryAge),
		LegacyParent: !(h.cfg.chat.isOperation(m.material))}
	if m.threaded {
		policy.Summary = summarize(m.id, m.material, m.direct)
	}
	return h.admitTurn(ctx, m, routes, now, policy)
}

func (w chatWorker) chatHistory(ctx context.Context, c chatTurnRecord) ([]chatLine, error) {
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
