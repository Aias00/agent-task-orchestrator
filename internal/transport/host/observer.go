package host

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

const observerPoll = 2 * time.Second

type observerState struct {
	StartedAt float64                     `json:"started_at"`
	State     string                      `json:"state"`
	Database  string                      `json:"database"`
	PID       int                         `json:"pid"`
	Birth     string                      `json:"pid_identity"`
	Heartbeat float64                     `json:"heartbeat"`
	Counts    map[ports.NoticeState]int64 `json:"notification_counts,omitempty"`
}

func (l Layout) observerPath() string {
	return filepath.Join(l.StateRoot, "observer.json")
}

func currentObserverSample(report ports.ObserverReport, at *time.Time) bool {
	return report.Current && report.StartedAt != nil && at != nil && !at.Before(*report.StartedAt)
}

func (l Layout) ObserverStatus(ctx context.Context) (ports.ObserverReport, error) {
	var report ports.ObserverReport
	raw, err := os.ReadFile(l.observerPath())
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	var state observerState
	if json.Unmarshal(raw, &state) != nil || state.Database != l.TasksDB || state.PID <= 1 || state.Birth == "" || state.Heartbeat <= 0 {
		return report, nil
	}
	process := ports.ProcessIdentity{PID: state.PID, Birth: state.Birth}
	obs, err := (platform.Inspector{}).Inspect(ctx, process)
	if err != nil || obs.Disposition != ports.ProcessLive || obs.Identity != process {
		return report, err
	}
	beat := time.Unix(0, int64(state.Heartbeat*1e9))
	age := time.Since(beat)
	var started *time.Time
	if state.StartedAt > 0 {
		t := time.Unix(0, int64(state.StartedAt*1e9))
		started = &t
	}
	return ports.ObserverReport{StartedAt: started, Process: &process, Heartbeat: &beat, Current: age >= 0 && age <= 15*time.Second, Counts: state.Counts}, nil
}

func publishObserver(l Layout, r ports.ObserverReport) error {
	if r.Process == nil || r.Heartbeat == nil || r.StartedAt == nil {
		return contract.Error(ports.ErrInvalidEvidence, nil)
	}
	f, err := os.CreateTemp(l.StateRoot, "observer-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	state := observerState{StartedAt: float64(r.StartedAt.UnixNano()) / 1e9, State: "watching", Database: l.TasksDB, PID: r.Process.PID, Birth: r.Process.Birth, Heartbeat: float64(r.Heartbeat.UnixNano()) / 1e9, Counts: r.Counts}
	err = json.NewEncoder(f).Encode(state)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), l.observerPath())
}

func (l Layout) StartObserver(ctx context.Context) (ports.ObserverReport, error) {
	current, err := l.ObserverStatus(ctx)
	if err != nil || current.Process != nil {
		return current, err
	}
	exe, err := os.Executable()
	if err != nil {
		return current, err
	}
	cmd := exec.Command(exe, "system", "observer-serve")
	cmd.Env = observerEnvironment()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return current, err
	}
	terminated := make(chan error, 1)
	go func() { terminated <- cmd.Wait() }()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-wait.Done():
			return current, wait.Err()
		case err := <-terminated:
			report, readErr := l.ObserverStatus(ctx)
			if readErr == nil && report.Current {
				return report, nil
			}
			return report, fmt.Errorf("observer exited before publishing readiness: %v", err)
		case <-tick.C:
			report, err := l.ObserverStatus(wait)
			if err == nil && report.Current {
				return report, nil
			}
		}
	}
}

func (l Layout) StopObserver(ctx context.Context) (ports.ObserverReport, error) {
	report, err := l.ObserverStatus(ctx)
	if err != nil || report.Process == nil {
		return report, err
	}
	inspector := platform.Inspector{}
	group := ports.ProcessGroup{Leader: *report.Process, PGID: report.Process.PID}
	disposition, err := inspector.StopOwnedGroup(ctx, group, 3*time.Second)
	if err != nil {
		return report, err
	}
	switch disposition {
	case ports.ProcessAbsent, ports.ProcessExited, ports.ProcessOther:
		return l.ObserverStatus(ctx)
	default:
		return report, contract.Error(ports.ErrCleanupBlocked, nil)
	}
}

func (s *Services) ServeObserver(ctx context.Context) error {
	return s.ServeObserverWithNotifications(ctx, nil)
}

func (s *Services) ServeObserverWithNotifications(ctx context.Context, poll func(context.Context)) error {
	if s.Local == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	layout := s.Layout
	var progress func(context.Context) error
	var parents observer.ParentReader
	var parentOutbox ports.Outbox
	role := observer.NodeAuthority
	if !s.App.NodeStore {
		if s.Parents == nil {
			return contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		parents, role = s.Parents, observer.LocalAuthority
		render := func(p ports.ParentSnapshot, now time.Time) string {
			if p.Task.Owner != "@local" {
				return ""
			}
			return parentProgressBody(p, now)
		}
		progress = layout.parentProgressSampler(s.Parents, render, s.Queries.parentActivity)
		parentOutbox = record.ParentOutbox{Store: s.Parents, Render: render}
	}
	inspector := platform.Inspector{}
	process, err := inspector.Identify(ctx, os.Getpid())
	if err != nil {
		return err
	}
	sender := codexNoticeSender{layout: layout}
	var sampled chan struct{}
	if s.Controller != nil {
		upstream := poll
		sampled = make(chan struct{})
		poll = func(call context.Context) {
			select {
			case <-sampled:
			case <-call.Done():
				return
			}
			if err := s.pollDeploymentOrigins(call, sender); err != nil && call.Err() == nil {
				fmt.Fprintln(os.Stderr, "ATO submission notification: delivery unconfirmed")
			}
			if upstream != nil {
				upstream(call)
			}
		}

	}
	settings, err := readSettings(layout)
	if err != nil {
		return err
	}
	sampleInterval := time.Minute
	if settings.SampleSeconds >= 1 && settings.SampleSeconds <= 3600 {
		sampleInterval = time.Duration(settings.SampleSeconds) * time.Second
	}
	// Keep the external launch/stop boundary serialized through the state
	// publication, including removal before another Observer can publish.
	publication, err := (platform.Locks{}).Acquire(ctx, filepath.Join(layout.StateRoot, "observer-publish.lock"), true)
	if err != nil {
		return err
	}
	defer publication.Release()
	o, err := observer.New(observer.Dependencies{
		Role: role, Lifetime: ctx, Locks: platform.Locks{},
		LockPath: filepath.Join(layout.StateRoot, "observer.lock"), Process: process, Rows: s.Local,
		Parents: parents, ParentProgress: progress, BoardCodex: poll, Outbox: sqlite.LocalOutbox{Local: s.Local, Parents: s.Parents},
		ParentOutbox: parentOutbox, ParentPolicy: layout.ParentNotificationPolicy, History: s.Local, Watchdog: s.Local, Inspect: inspector, Diff: s.Queries.Git,
		Activity: func(task ports.TaskID, run ports.RunID) *time.Time {
			return runtime.ActivityAt(layout.RuntimeRoot, task, run)
		},
		Policy: func(ctx context.Context, key *ports.RepoKey) (ports.NotificationPolicy, error) {
			cfg, err := readSettings(layout)
			policy := cfg.noticePolicy()
			if key != nil && len(cfg.MutedRepos) > 0 {
				rows, readErr := s.Local.Tasks(ctx, key)
				if readErr != nil {
					return policy, readErr
				}
				for _, row := range rows {
					if cfg.muted(row.Summary.Task.Repository.Root) {
						policy.Muted = append(policy.Muted, *key)
						break
					}
				}
			}
			return policy, err
		}, Sender: sender,
	}, observer.Schedule{Poll: observerPoll, Sample: sampleInterval, ReadTimeout: 2 * time.Minute, SendTimeout: 25 * time.Second})
	if err != nil {
		return err
	}
	if sampled != nil {
		sampleCtx, cancel := context.WithCancel(ctx)
		// Keep observations current even if a channel blocks its own poll.
		observe := func() {
			read, stop := context.WithTimeout(sampleCtx, 20*time.Second)
			defer stop()
			if err := s.observeDesktopDecisions(read); err != nil && sampleCtx.Err() == nil {
				fmt.Fprintln(os.Stderr, "ATO local observation:", contract.PublicError(err).Code)
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			observe()
			close(sampled)
			tick := time.NewTicker(25 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-sampleCtx.Done():
					return
				case <-tick.C:
					observe()
				}
			}
		}()
		defer func() { cancel(); <-done }()
	}
	if _, err := o.StartObserver(ctx); err != nil {
		return err
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = o.StopObserver(stop)
		_ = os.Remove(layout.observerPath())
	}()
	if s.Controller != nil {
		delivery, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			layout.ClusterParentObserver(s.Controller, func(code ports.ErrorCode) {
				if delivery.Err() == nil {
					fmt.Fprintln(os.Stderr, "ATO workflow notification:", code)
				}
			})(delivery)
		}()
		defer func() { cancel(); <-done }()
	}
	if role == observer.LocalAuthority {
		dispatch, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			poll := time.NewTicker(observerPoll)
			defer poll.Stop()
			for {
				select {
				case <-dispatch.Done():
					return
				case <-poll.C:
					if err := s.App.DispatchFollowups(dispatch); err != nil && dispatch.Err() == nil {
						fmt.Fprintln(os.Stderr, "ATO follow-up admission:", err)
					}
				}
			}
		}()
		defer func() { cancel(); <-done }()
	}
	tick := time.NewTicker(observerPoll)
	defer tick.Stop()
	for {
		if err := publishObserver(layout, o.Status()); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func observerEnvironment() []string {
	env := []string{}
	for _, key := range []string{"HOME", "ATO_HOME", "CODEX_HOME", "PATH", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR",
		"ATO_QUEUE_BIN", "CTASK_QUEUE_BIN", "ATO_CODEX_BIN", "CTASK_CODEX_BIN"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// Resolve the Codex queue at the delivery boundary so an outage before Begin
// can recover without restarting the Observer or blocking parent scheduling.
type codexNoticeSender struct{ layout Layout }

func (s codexNoticeSender) VerifyTarget(ctx context.Context, target string) (bool, error) {
	queue, err := queueSender(s.layout)
	if err != nil || queue == nil {
		return false, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return queue.VerifyTarget(ctx, target)
}

// Local, cluster-parent and board observers sharing a Codex home must not
// both observe an empty thread and then each enqueue a message.
func (s codexNoticeSender) AcquireQueueSlot(ctx context.Context, target string) (ports.FileLease, error) {
	target = strings.ToLower(target)
	if !submissionUUID.MatchString(target) {
		return nil, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	home := privateHome("CODEX_HOME", ".codex")
	slot, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lock, err := (platform.Locks{}).Acquire(slot, filepath.Join(home, "ato-queue-"+target+".lock"), true)
	if err != nil {
		return nil, err
	}
	inspector := platform.Inspector{}
	adapter := provider.Adapter{Exec: platform.Executor{Inspector: inspector}, Inspector: inspector}
	binary := adapter.ResolveExecutable(ports.ProviderCodex)
	empty, err := adapter.CodexQueueEmpty(slot, ports.ExecRequest{
		Role: ports.ProcessProbe, Argv: []string{binary, "app-server", "--listen", "stdio://"},
		Directory: s.layout.StateRoot, Env: append(queueEnvironment(), "CODEX_HOME="+home), NewSession: true,
	}, target)
	if err != nil || !empty {
		_ = lock.Release()
		return nil, err
	}
	return lock, nil
}

func (s codexNoticeSender) Send(ctx context.Context, attempt ports.NoticeAttempt) (*ports.QueueReceipt, error) {
	queue, err := queueSender(s.layout)
	if err != nil || queue == nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return queue.Send(ctx, attempt)
}

func queueSender(layout Layout) (*observer.QueueSender, error) {
	cfg, err := readSettings(layout)
	if err != nil {
		return nil, err
	}
	binary, err := queueBinary(cfg.QueueBin)
	if err != nil || binary == "" {
		return nil, err
	}
	return observer.NewQueueSender(observer.QueueConfig{
		Exec: platform.Executor{Inspector: platform.Inspector{}}, Binary: binary, Directory: layout.StateRoot,
		CodexHome: privateHome("CODEX_HOME", ".codex"), Environment: queueEnvironment(), VerifySession: verifyCodexSession,
	})
}

func queueEnvironment() []string {
	env := []string{}
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func queueBinary(configured string) (string, error) {
	for _, candidate := range []string{configured, os.Getenv("ATO_QUEUE_BIN"), os.Getenv("CTASK_QUEUE_BIN")} {
		if candidate == "" {
			continue
		}
		path, err := exec.LookPath(candidate)
		if err != nil {
			return "", err
		}
		return filepath.Abs(path)
	}
	return (provider.Adapter{}).ResolveExecutable(ports.ProviderCodex), nil
}

func (cfg settings) noticePolicy() ports.NotificationPolicy {
	mode, source := ports.NotificationNormal, ports.NotificationLegacyDefault
	if len(cfg.NotificationMode) != 0 {
		var configured ports.NotificationMode
		_ = json.Unmarshal(cfg.NotificationMode, &configured)
		switch configured {
		case ports.NotificationQuiet, ports.NotificationNormal, ports.NotificationVerbose:
			mode, source = configured, "settings"
		default:
			mode, source = ports.NotificationVerbose, "invalid_settings"
		}
	}
	var minutes int64 = 10
	if len(cfg.ProgressMinutes) != 0 {
		if err := json.Unmarshal(cfg.ProgressMinutes, &minutes); err != nil {
			minutes = 0
		}
	}
	// Invalid intervals suppress progress without changing the selected mode.
	var interval time.Duration
	if minutes > 0 && minutes <= math.MaxInt64/int64(time.Minute) {
		interval = time.Duration(minutes) * time.Minute
	}
	stall := int64(30)
	if len(cfg.StallMinutes) != 0 {
		var configured int64
		if json.Unmarshal(cfg.StallMinutes, &configured) == nil && configured > 0 && configured <= math.MaxInt64/int64(time.Minute) {
			stall = configured
		}
	}
	completionTTL := ports.DefaultCompletionTTL
	var hours int64
	if json.Unmarshal(cfg.CompletionHours, &hours) == nil && hours > 0 && hours <= math.MaxInt64/int64(time.Hour) {
		completionTTL = time.Duration(hours) * time.Hour
	}
	return ports.NotificationPolicy{Mode: mode, ModeSource: source, ControllerWakeup: cfg.ControllerWakeup,
		Enabled: cfg.Notifications == nil || *cfg.Notifications, ProgressInterval: interval,
		StallInterval: time.Duration(stall) * time.Minute, CompletionTTL: completionTTL}
}

func (l Layout) ParentNotificationPolicy(_ context.Context, repo ports.Repository) (ports.NotificationPolicy, error) {
	cfg, err := readSettings(l)
	policy := cfg.noticePolicy()
	if cfg.muted(repo.Root) {
		policy.Muted = append(policy.Muted, repo.Key)
	}
	return policy, err
}

func (l Layout) parentProgressSampler(store record.ParentProgressStore, render record.ParentProgressRenderer, readers ...ports.ParentActivityReader) func(context.Context) error {
	return func(ctx context.Context) error {
		cfg, err := readSettings(l)
		if err != nil {
			return err
		}
		policy := cfg.noticePolicy()
		var firstErr error
		if follow, ok := store.(record.ParentFollowThroughSampler); ok && policy.Enabled && policy.StallInterval > 0 {
			firstErr = sampleParentFollowThrough(ctx, follow, policy.StallInterval)
		}
		if !policy.ProgressEnabled() {
			return firstErr
		}
		var sample ports.ParentActivityReader
		if policy.Mode != ports.NotificationNormal && len(readers) > 0 && readers[0] != nil {
			// A slow or unreachable node must not delay checkpoint-only
			// summaries for the rest of the due parents in this round.
			until := time.Now().Add(10 * time.Second)
			sample = func(ctx context.Context, parent ports.ParentSnapshot) []ports.MemberActivity {
				call, cancel := context.WithDeadline(ctx, until)
				defer cancel()
				if call.Err() != nil {
					return nil
				}
				return readers[0](call, parent)
			}
		}
		var cursor *ports.TaskID
		for {
			ids, err := store.ActiveParents(ctx, cursor, 100)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if err := store.SampleParentProgress(ctx, id, policy.ProgressInterval, policy.Mode, render, sample); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			if len(ids) < 100 {
				return firstErr
			}
			cursor = &ids[len(ids)-1]
		}
	}
}

func sampleParentFollowThrough(ctx context.Context, store record.ParentFollowThroughSampler, interval time.Duration) error {
	var cursor *ports.TaskID
	var firstErr error
	for {
		ids, err := store.FollowThroughParents(ctx, cursor)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := store.SampleParentFollowThrough(ctx, id, interval); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if len(ids) < 100 {
			return firstErr
		}
		cursor = &ids[len(ids)-1]
	}
}

// ClusterParentObserver attaches delivery to the designated controller host.
// The authority commits and fences attempts even if the controller exits.
func (l Layout) ClusterParentObserver(store interface {
	record.ParentNoticeStore
	record.ParentProgressStore
}, fault func(ports.ErrorCode), readers ...ports.ParentActivityReader) func(context.Context) {
	return func(ctx context.Context) {
		observer.RunParentOutbox(ctx, record.ParentOutbox{Store: store, Render: parentProgressBody}, codexNoticeSender{layout: l}, l.ParentNotificationPolicy, l.parentProgressSampler(store, parentProgressBody, readers...), fault)
	}
}

// Store-side grants require parent read access (across all frozen placements)
// for cluster progress. This message exposes only bounded status evidence.
func parentProgressBody(p ports.ParentSnapshot, now time.Time) string {
	allowed := func(a ports.ActionHint) bool {
		return a.Operation == ports.OpStatus || a.Operation == ports.OpEvidence
	}
	overview := presentation.OverviewAt(p, allowed, now)
	return "ATO parent " + string(p.Task.ID) + " · " + presentation.ParentSummaryText(overview)
}
