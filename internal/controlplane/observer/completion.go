package observer

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (o *Observer) completionTime() time.Time {
	if o.completionClock != nil {
		return o.completionClock()
	}
	return time.Now()
}

func completionCutoff(now time.Time, p ports.NotificationPolicy) time.Time {
	ttl := p.CompletionTTL
	if ttl <= 0 {
		ttl = ports.DefaultCompletionTTL
	}
	return now.Add(-ttl)
}

func completionExpired(n ports.Notification, cutoff time.Time) bool {
	return !n.CreatedAt.IsZero() && !n.CreatedAt.After(cutoff)
}

type completionDestination struct {
	repo   ports.Repository
	target string
}

func (o *Observer) sweepCompletions(ctx context.Context, box ports.CompletionOutbox, rows []ports.Notification) map[ports.NoticeID]bool {
	if box == nil {
		return nil
	}
	groups := make(map[completionDestination][]ports.Notification)
	for _, n := range rows {
		if n.Kind != ports.NoticeCompletion && n.Kind != ports.NoticeCompletionSummary ||
			n.Origin.Kind != "codex" || n.Target == nil ||
			n.Origin.SessionID == nil || *n.Origin.SessionID != *n.Target || !uuid.MatchString(*n.Target) {
			continue
		}
		dest := completionDestination{n.Repository, strings.ToLower(*n.Target)}
		groups[dest] = append(groups[dest], n)
	}
	now := o.completionTime()
	next := make(map[completionDestination]ports.NoticeID)
	held := make(map[ports.NoticeID]bool)
	for dest, group := range groups {
		if ctx.Err() != nil {
			break
		}
		after := o.completionAfter[dest]
		read, cancel := context.WithTimeout(ctx, o.s.ReadTimeout)
		p, err := o.currentNoticePolicy(read, group[0], false)
		cancel()
		if err != nil {
			o.fault(ctx, "COMPLETION_EXPIRATION_FAILED")
			next[dest] = after
			for _, n := range group {
				held[n.ID] = true
			}
			continue
		}
		cutoff := completionCutoff(now, p)
		if after == "" && !slices.ContainsFunc(group, func(n ports.Notification) bool {
			return n.Kind == ports.NoticeCompletionSummary || completionExpired(n, cutoff)
		}) {
			continue
		}
		write, cancel := context.WithTimeout(ctx, o.s.ReadTimeout)
		batch, err := box.ExpireCompletions(write, dest.repo, dest.target, cutoff, after, nil, noticeMuteReason(p, group[0]) == "", o.completionBatchSize)
		cancel()
		if err != nil {
			o.fault(ctx, "COMPLETION_EXPIRATION_FAILED")
			next[dest] = after
		} else if batch.Next != "" {
			next[dest] = batch.Next
		}
		for _, n := range group {
			if n.Kind == ports.NoticeCompletionSummary {
				held[n.ID] = err != nil || batch.Next != ""
			} else if completionExpired(n, cutoff) {
				held[n.ID] = !slices.Contains(batch.Preserved, n.ID)
			}
		}
		o.countExpiredCompletions(len(batch.Expired))
	}
	o.completionAfter = next
	return held
}

func (o *Observer) countExpiredCompletions(count int) {
	if count > 0 {
		o.mu.Lock()
		o.report.Counts[ports.NoticeCancelled] += int64(count)
		o.mu.Unlock()
	}
}
