package runtime

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type descendantSampler struct {
	next  time.Time
	saved *ports.DescendantObservation
}

func (r *execution) stopAndSample(ctx context.Context) (bool, error) {
	stop, err := r.stop(ctx)
	if err == nil && !stop && r.engine.ParentStopped != nil && r.binding.Task.ParentID != nil && r.binding.Task.Generation != nil {
		r.sampleDescendants(ctx)
	}
	return stop, err
}

func (r *execution) sampleDescendants(ctx context.Context) {
	ledger, ok := r.engine.Runs.(ports.DescendantObservations)
	observer, available := r.engine.Inspector.(interface {
		ObserveGoTestProcesses(context.Context, ports.ProcessIdentity, string) ([]ports.ProcessIdentity, bool)
	})
	if !ok || !available {
		return
	}
	r.children.Lock()
	defer r.children.Unlock()
	now := time.Now()
	if r.group == nil || now.Before(r.descendants.next) {
		return
	}
	r.descendants.next = now.Add(2 * time.Second)
	scan, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	observed, complete := observer.ObserveGoTestProcesses(scan, r.group.Leader, r.wt.Path)
	t := r.binding.Task
	sample := ports.DescendantObservation{Version: 1, Task: t.ID, Parent: *t.ParentID, Run: r.binding.RunID,
		Generation: *t.Generation, At: now.UTC(), Partial: !complete}
	previous := r.descendants.saved
	seen := make(map[ports.ProcessIdentity]bool)
	if previous != nil {
		sample.Partial = sample.Partial || previous.Partial
		for _, id := range previous.Processes {
			o, err := r.engine.Inspector.Inspect(scan, id)
			if err == nil && (o.Disposition == ports.ProcessAbsent || o.Disposition == ports.ProcessExited) {
				continue
			}
			seen[id] = true
			sample.Processes = append(sample.Processes, id)
		}
	}
	cancel()
	for _, id := range observed {
		if seen[id] {
			continue
		}
		if len(sample.Processes) == ports.MaxObservedDescendants {
			sample.Partial = true
			break
		}
		seen[id] = true
		sample.Processes = append(sample.Processes, id)
	}
	if previous != nil && sample.Partial == previous.Partial && slices.Equal(sample.Processes, previous.Processes) &&
		now.Sub(previous.At) < 30*time.Second {
		return
	}
	call, done := context.WithTimeout(ctx, 500*time.Millisecond)
	defer done()
	if ledger.SaveDescendantObservation(call, r.binding, r.group.Leader, r.wt.Path, sample) == nil {
		r.descendants.saved = &sample
	}
}
