package runtime

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// The current child's sampling gaps are kept independently of earlier launches.
// An exit witness can close only the coverage for its own launch.
type descendantSampler struct {
	next       time.Time
	saved      *ports.DescendantObservation
	processes  []ports.ProcessIdentity
	dispatched bool
	sampled    bool
	observed   bool
	gaps       []string
	pastGap    bool
	reaped     bool
}

func (s *descendantSampler) start() {
	s.pastGap = s.pastGap || s.dispatched && !s.reaped
	s.next, s.saved = time.Time{}, nil
	s.dispatched, s.sampled, s.observed, s.reaped = false, false, false, false
	s.gaps = nil
}

func (s *descendantSampler) gap(reason string) {
	if !slices.Contains(s.gaps, reason) {
		s.gaps = append(s.gaps, reason)
	}
}

func (r *execution) trackDescendants() bool {
	t := r.binding.Task
	return r.engine.ParentStopped != nil && t.ParentID != nil && t.Generation != nil
}

// Only the two read-only operations can produce a recoverable observation.
// Carry a fixed origin and cause, never a driver message or query arguments.
type stopReadFailure struct {
	source string
	cause  error
}

func (e *stopReadFailure) Error() string { return "STOP observation failed: " + e.source }
func (e *stopReadFailure) Unwrap() error { return e.cause }

func (r *execution) stopReadError(ctx context.Context, source string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if r.shuttingDown() {
		return context.Canceled
	}
	var api *ports.APIError
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.As(err, &api):
		if api.Code != ports.ErrBusy {
			return err
		}
		return &stopReadFailure{source, invalid(ports.ErrBusy)}
	case errors.Is(err, context.DeadlineExceeded):
		return &stopReadFailure{source, context.DeadlineExceeded}
	default:
		return err
	}
}

type stopObservation struct {
	source, cause           string
	firstSource, firstCause string
	failures                int
	recovered               bool
	confirmBy               time.Time // Nonzero only between the first read and its one confirmation.
}

func (r *execution) stopAndSample(ctx context.Context) (bool, error) {
	started := time.Now()
	r.children.Lock()
	var leader *ports.ProcessIdentity
	if r.group != nil && r.descendants.dispatched && !r.descendants.reaped {
		leader = &r.group.Leader
	}
	var confirmBy time.Time
	if prior := r.stopObservation; prior != nil {
		// Consume the confirmation even on STOP, lost ownership or failure.
		// A post-reap STOP check is independent of the retained diagnostic.
		confirmBy, prior.confirmBy = prior.confirmBy, time.Time{}
	}
	r.children.Unlock()

	// A confirmation must re-establish the same ledger and child ownership.
	// The two short reads together may not outlive the control/cleanup window.
	confirming := !confirmBy.IsZero()
	if confirming && (leader == nil || !started.Before(confirmBy)) {
		return false, invalid(ports.ErrExecutionUnknown)
	}
	stop, err := r.readStop(ctx, leader, confirmBy)
	var failure *stopReadFailure
	if errors.As(err, &failure) || confirming {
		// A registered launch gate is not evidence that the target ran.
		if leader == nil {
			return stop, invalid(ports.ErrExecutionUnknown)
		}
		if !r.noteStopRead(*leader, started, confirmBy, failure, err == nil && !stop) {
			return false, invalid(ports.ErrBindingChanged)
		}
	}
	if err == nil && !stop && r.trackDescendants() {
		r.sampleDescendants(ctx)
	}
	return stop, err
}

func (r *execution) noteStopRead(leader ports.ProcessIdentity, started, confirmBy time.Time, failure *stopReadFailure, running bool) bool {
	r.children.Lock()
	defer r.children.Unlock()
	if r.group == nil || r.group.Leader != leader || r.descendants.reaped {
		return false
	}
	if r.stopObservation == nil {
		r.stopObservation = &stopObservation{}
	}
	o := r.stopObservation
	if failure != nil {
		if confirmBy.IsZero() {
			o.confirmBy = started.Add(cleanupWindow)
		}
		o.source, o.cause = failure.source, "short_query_deadline"
		if codeOf(failure, "") == ports.ErrBusy {
			o.cause = "busy"
		} else if !confirmBy.IsZero() && !time.Now().Before(confirmBy) {
			o.cause = "confirmation_deadline"
		}
		if o.failures == 0 {
			o.firstSource, o.firstCause = o.source, o.cause
		}
		o.failures++
	}
	o.recovered = running
	return true
}

func (r *execution) descendantDispatch(id ports.ProcessIdentity) {
	r.children.Lock()
	defer r.children.Unlock()
	if r.group != nil && r.group.Leader == id {
		r.descendants.dispatched = true
	}
}

func (r *execution) sampleDescendants(ctx context.Context) {
	r.children.Lock()
	s := &r.descendants
	now := time.Now()
	if r.group == nil || !s.dispatched || s.reaped || now.Before(s.next) {
		r.children.Unlock()
		return
	}
	s.next = now.Add(2 * time.Second)
	leader := r.group.Leader
	wtPath := r.wt.Path
	priorProcesses := slices.Clone(s.processes)
	r.children.Unlock()

	scan, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	observer, available := r.engine.Inspector.(interface {
		ObserveGoTestProcesses(context.Context, ports.ProcessIdentity, string) ([]ports.ProcessIdentity, []string)
	})
	var observed []ports.ProcessIdentity
	var gaps []string
	if available {
		observed, gaps = observer.ObserveGoTestProcesses(scan, leader, wtPath)
	}
	var stillAlive map[ports.ProcessIdentity]bool
	if len(priorProcesses) > 0 && !(available && len(gaps) == 1 && gaps[0] == ports.DescendantLaunchGatePending) {
		stillAlive = make(map[ports.ProcessIdentity]bool, len(priorProcesses))
		for _, id := range priorProcesses {
			o, err := r.engine.Inspector.Inspect(scan, id)
			if err == nil && o.Identity == id && (o.Disposition == ports.ProcessAbsent || o.Disposition == ports.ProcessExited || o.Disposition == ports.ProcessOther) {
				continue
			}
			stillAlive[id] = true
		}
	}

	r.children.Lock()
	defer r.children.Unlock()
	s = &r.descendants
	if r.group == nil || r.group.Leader != leader || s.reaped {
		return
	}
	if available {
		if len(gaps) == 1 && gaps[0] == ports.DescendantLaunchGatePending {
			s.next = now.Add(100 * time.Millisecond)
			return
		}
		s.sampled = s.sampled || len(gaps) == 0
		for _, gap := range gaps {
			s.gap(gap)
		}
	} else {
		s.gap("process_observer_unavailable")
	}
	s.observed = s.observed || len(observed) != 0
	keep := make([]ports.ProcessIdentity, 0, len(s.processes))
	for _, id := range s.processes {
		if stillAlive != nil && !stillAlive[id] {
			continue
		}
		keep = append(keep, id)
	}
	for _, id := range observed {
		if slices.Contains(keep, id) {
			continue
		}
		if len(keep) == ports.MaxObservedDescendants {
			s.gap("retained_identity_limit")
			break
		}
		keep = append(keep, id)
	}
	s.processes = keep
	r.saveDescendants(ctx, now, false, false)
}

func (r *execution) descendantReaped(ctx context.Context, id ports.ProcessIdentity, noForks bool) {
	r.children.Lock()
	defer r.children.Unlock()
	s := &r.descendants
	if r.group == nil || r.group.Leader != id || !s.dispatched || s.reaped {
		return
	}
	noForks = noForks && !s.observed
	if !s.sampled {
		s.gap("live_sample_missing")
	}
	s.reaped = true
	r.saveDescendants(ctx, time.Now(), true, noForks)
	s.pastGap = s.pastGap || len(s.gaps) > 0 && !noForks
}

func (r *execution) saveDescendants(ctx context.Context, at time.Time, reaped, noForks bool) {
	ledger, ok := r.engine.Runs.(ports.DescendantObservations)
	if !ok {
		return
	}
	s := &r.descendants
	t := r.binding.Task
	sample := ports.DescendantObservation{Version: 2, Task: t.ID, Parent: *t.ParentID, Run: r.binding.RunID,
		Generation: *t.Generation, Leader: &r.group.Leader, At: at.UTC(),
		Partial: s.pastGap || len(s.gaps) > 0 && !noForks, Reaped: reaped, NoForks: noForks,
		Gaps: slices.Clone(s.gaps), Processes: s.processes}
	if previous := s.saved; !reaped && previous != nil && slices.Equal(sample.Gaps, previous.Gaps) &&
		slices.Equal(sample.Processes, previous.Processes) && at.Sub(previous.At) < 30*time.Second {
		return
	}
	call, done := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
	defer done()
	if ledger.SaveDescendantObservation(call, r.binding, r.group.Leader, r.wt.Path, sample) == nil {
		s.saved = &sample
	}
}
