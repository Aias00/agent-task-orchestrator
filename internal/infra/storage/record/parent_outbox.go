package record

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func SampleParentProgress(ctx context.Context, interval time.Duration, mode ports.NotificationMode, render ParentProgressRenderer, readers []ports.ParentActivityReader,
	run func(context.Context, bool, func(*Parent, time.Time, time.Time, func(*Parent) error) error) error) error {
	var samples []ports.MemberActivity
	if len(readers) > 0 && readers[0] != nil {
		var snapshot ports.ParentSnapshot
		var due bool
		if err := run(ctx, false, func(p *Parent, created, now time.Time, _ func(*Parent) error) error {
			if !created.IsZero() && p.ProgressDue(created, now, interval, mode) {
				snapshot, due = p.ParentSnapshot, true
			}
			return nil
		}); err != nil || !due {
			return err
		}
		samples = readers[0](ctx, snapshot)
	}
	return run(ctx, true, func(p *Parent, created, now time.Time, save func(*Parent) error) error {
		if created.IsZero() {
			return nil
		}
		plan := p.progressWindow(created, now, interval, mode)
		if !p.captureProgress(plan, created, now, render, samples) && plan.legacyReceipt == "" {
			return nil
		}
		return save(p)
	})
}
