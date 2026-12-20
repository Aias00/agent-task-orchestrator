// Package observer samples execution-host evidence and drains its local outbox.
package observer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type Role string

const (
	LocalAuthority Role = "local"
	NodeAuthority  Role = "node"
)

type TaskReader interface {
	Task(context.Context, ports.TaskID) (ports.TaskRecord, error)
	Tasks(context.Context, *ports.RepoKey) ([]ports.TaskRecord, error)
	Runs(context.Context, ports.TaskID) ([]ports.RunRecord, error)
	Events(context.Context, ports.TaskID, *ports.EventID, int) ([]ports.Event, error)
}

type ParentReader interface {
	ResolveMember(context.Context, ports.TaskID) (*ports.TaskBinding, error)
	Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error)
}

type HistoryReader interface {
	NoticeHistory(context.Context, ports.TaskID) ([]ports.Notification, error)
}

type ProcessReader interface {
	Inspect(context.Context, ports.ProcessIdentity) (ports.ProcessObservation, error)
}

type DiffReader interface {
	Diff(context.Context, ports.Worktree, bool) (ports.DiffView, error)
}

type Dependencies struct {
	Role           Role // Only the execution host may construct a writer. Mirrors consume projections.
	Lifetime       context.Context
	Locks          ports.HostLocks
	LockPath       string
	Process        ports.ProcessIdentity
	Rows           TaskReader
	Parents        ParentReader // Local parent read model, required for LocalAuthority.
	Outbox         ports.Outbox
	ParentOutbox   ports.Outbox
	ParentProgress func(context.Context) error
	BoardCodex     func(context.Context)
	ParentPolicy   func(context.Context, ports.Repository) (ports.NotificationPolicy, error)
	History        HistoryReader
	Watchdog       ports.WatchdogTx
	Inspect        ProcessReader
	Diff           DiffReader
	Activity       func(ports.TaskID, ports.RunID) *time.Time
	Policy         func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error)
	Sender         ports.NoticeSender // Explicit opt-in. A nil sender leaves authorized rows pending.
	// Fault receives only fixed codes. It must return promptly.
	Fault func(ports.ErrorCode)
}

type Schedule struct {
	Poll, Sample, ReadTimeout, SendTimeout time.Duration
}

type Observer struct {
	d                   Dependencies
	s                   Schedule
	completionClock     func() time.Time
	completionBatchSize int
	completionAfter     map[completionDestination]ports.NoticeID // Used by the dispatch loop.

	mu     sync.Mutex
	active *loop
	report ports.ObserverReport
}

type loop struct {
	cancel context.CancelFunc
	done   chan struct{}
}

var _ ports.ObserverControl = (*Observer)(nil)

var (
	errConfig      = errors.New("invalid observer configuration")
	errUnavailable = errors.New("observer dependency unavailable")
	errChanged     = errors.New("observer binding changed")
)

func New(d Dependencies, s Schedule) (*Observer, error) {
	for _, check := range []struct {
		invalid bool
		field   string
	}{
		{d.Role != LocalAuthority && d.Role != NodeAuthority, "role"},
		{d.Role == LocalAuthority && d.Parents == nil, "parent reader"},
		{d.ParentOutbox != nil && (d.Role != LocalAuthority || d.ParentPolicy == nil), "parent outbox policy"},
		{d.Lifetime == nil, "lifetime"},
		{d.Locks == nil, "locks"},
		{!filepath.IsAbs(d.LockPath), "lock path"},
		{d.Process.PID <= 0 || d.Process.Birth == "", "process identity"},
		{d.Rows == nil, "task reader"},
		{d.Outbox == nil, "outbox"},
		{d.History == nil, "history"},
		{d.Watchdog == nil, "watchdog"},
		{d.Inspect == nil, "process inspector"},
		{d.Diff == nil, "diff reader"},
		{d.Activity == nil, "activity sampler"},
		{d.Policy == nil, "policy"},
		{s.Poll <= 0, "poll interval"},
		{s.Sample <= 0, "sample interval"},
		{s.ReadTimeout <= 0, "read timeout"},
		{s.SendTimeout <= 0, "send timeout"},
	} {
		if check.invalid {
			return nil, fmt.Errorf("%w: %s", errConfig, check.field)
		}
	}
	return &Observer{d: d, s: s}, nil
}

func (o *Observer) Status() ports.ObserverReport {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.statusLocked()
}

func (o *Observer) statusLocked() ports.ObserverReport {
	v := o.report
	v.Process = copyPtr(v.Process)
	v.Heartbeat = copyPtr(v.Heartbeat)
	v.StartedAt = copyPtr(v.StartedAt)
	v.Counts = make(map[ports.NoticeState]int64, len(o.report.Counts))
	for k, n := range o.report.Counts {
		v.Counts[k] = n
	}
	v.Current = v.Process != nil && v.Heartbeat != nil && time.Since(*v.Heartbeat) <= max(15*time.Second, 3*o.s.Poll)
	return v
}

func copyPtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (o *Observer) StartObserver(ctx context.Context) (ports.ObserverReport, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return o.statusLocked(), err
	}
	if o.active != nil {
		return o.statusLocked(), nil
	}
	lifetime, cancel := context.WithCancel(o.d.Lifetime)
	acquire, stop := context.WithTimeout(ctx, o.s.ReadTimeout)
	defer stop()
	lease, err := o.d.Locks.Acquire(acquire, o.d.LockPath, true)
	if err != nil || lease == nil {
		cancel()
		return o.statusLocked(), errUnavailable
	}
	if err := lifetime.Err(); err != nil {
		cancel()
		_ = lease.Release()
		return o.statusLocked(), err
	}
	l := &loop{cancel: cancel, done: make(chan struct{})}
	o.active = l
	now := time.Now()
	o.report = ports.ObserverReport{Process: copyPtr(&o.d.Process), Heartbeat: &now, StartedAt: &now, Counts: make(map[ports.NoticeState]int64)}
	go o.serve(lifetime, l, lease, now)
	return o.statusLocked(), nil
}

func (o *Observer) StopObserver(ctx context.Context) (ports.ObserverReport, error) {
	o.mu.Lock()
	l := o.active
	if l != nil {
		l.cancel()
	}
	o.mu.Unlock()
	if l != nil {
		select {
		case <-l.done:
		case <-ctx.Done():
			return o.Status(), ctx.Err()
		}
	}
	return o.Status(), nil
}

func (o *Observer) NotificationPolicy(ctx context.Context, repo *ports.RepoKey) (ports.NotificationPolicy, error) {
	p, err := o.d.Policy(ctx, repo)
	if err != nil {
		return ports.NotificationPolicy{}, errUnavailable
	}
	// Paths and adapter diagnostics can include private configuration.
	p.Sender.Path = nil
	p.Sender.Detail = ""
	p.Sender.Version = nil
	if o.d.Sender == nil {
		available := false
		p.Sender.Available = &available
	}
	p.Muted = slices.Clone(p.Muted)
	return p, nil
}

func (o *Observer) serve(ctx context.Context, l *loop, lease ports.FileLease, started time.Time) {
	defer l.cancel()
	var workers sync.WaitGroup
	if o.d.ParentProgress != nil {
		workers.Go(func() { periodic(ctx, time.Minute, o.sampleParents) })
	}
	workers.Go(func() { periodic(ctx, o.s.Poll, o.dispatch) })
	if o.d.BoardCodex != nil {
		workers.Go(func() { periodic(ctx, o.s.Poll, o.d.BoardCodex) })
	}
	workers.Go(func() { periodic(ctx, o.s.Sample, func(ctx context.Context) { o.sample(ctx, started) }) })
	periodic(ctx, o.s.Poll, func(context.Context) {
		now := time.Now()
		o.mu.Lock()
		o.report.Heartbeat = &now
		o.mu.Unlock()
	})
	workers.Wait()
	if lease.Release() != nil && o.d.Fault != nil {
		o.d.Fault("OBSERVER_LOCK_RELEASE_FAILED")
	}
	o.mu.Lock()
	o.report.Process = nil
	o.active = nil
	close(l.done)
	o.mu.Unlock()
}

func (o *Observer) sampleParents(ctx context.Context) {
	if err := o.d.ParentProgress(ctx); err != nil {
		o.fault(ctx, "PARENT_PROGRESS_UNAVAILABLE")
	}
}

func periodic(ctx context.Context, interval time.Duration, work func(context.Context)) {
	for ctx.Err() == nil {
		work(ctx)
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (o *Observer) fault(ctx context.Context, code ports.ErrorCode) {
	if o.d.Fault != nil && ctx.Err() == nil {
		o.d.Fault(code)
	}
}

func (o *Observer) count(state ports.NoticeState) {
	o.mu.Lock()
	o.report.Counts[state]++
	o.mu.Unlock()
}
