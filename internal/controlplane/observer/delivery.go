package observer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (o *Observer) dispatch(ctx context.Context) {
	o.dispatchOutbox(ctx, o.d.Outbox, false)
	if o.d.ParentOutbox != nil {
		o.dispatchOutbox(ctx, o.d.ParentOutbox, true)
	}
}

// RunParentOutbox runs the authority-side Observer delivery loop on a controller.
func RunParentOutbox(ctx context.Context, outbox ports.Outbox, sender ports.NoticeSender,
	policy func(context.Context, ports.Repository) (ports.NotificationPolicy, error), progress func(context.Context) error, fault func(ports.ErrorCode),
) {
	o := &Observer{
		d:      Dependencies{ParentOutbox: outbox, ParentPolicy: policy, ParentProgress: progress, Sender: sender, Fault: fault},
		s:      Schedule{Poll: 2 * time.Second, ReadTimeout: 30 * time.Second, SendTimeout: 25 * time.Second},
		report: ports.ObserverReport{Counts: make(map[ports.NoticeState]int64)},
	}
	var workers sync.WaitGroup
	workers.Go(func() { periodic(ctx, time.Minute, o.sampleParents) })
	periodic(ctx, o.s.Poll, func(ctx context.Context) { o.dispatchOutbox(ctx, outbox, true) })
	workers.Wait()
}

func (o *Observer) dispatchOutbox(ctx context.Context, box ports.Outbox, parentAuthority bool) {
	read, cancel := context.WithTimeout(ctx, o.s.ReadTimeout)
	rows, err := box.Pending(read)
	cancel()
	if err != nil {
		o.fault(ctx, "OUTBOX_READ_FAILED")
		return
	}
	completions, _ := box.(ports.CompletionOutbox)
	if parentAuthority || o.d.Role != LocalAuthority {
		completions = nil
	}
	held := o.sweepCompletions(ctx, completions, rows)
	slots := make(queueSlots)
	now := time.Now()
	for _, n := range rows {
		if n.State == ports.NoticePending && n.Target != nil && n.Reason != nil && *n.Reason == ports.QueueOccupied {
			if age := now.Sub(n.UpdatedAt); age >= 0 && age < 30*time.Second {
				slots[strings.ToLower(*n.Target)] = true
			}
		}
	}
	for _, n := range rows {
		if ctx.Err() != nil {
			break
		}
		if held[n.ID] || n.State != ports.NoticePending && n.State != ports.NoticeClaimed {
			continue
		}
		if n.Target != nil && slots[strings.ToLower(*n.Target)] {
			continue
		}
		if o.deliverFrom(ctx, box, n, parentAuthority, slots, completions) != nil {
			o.fault(ctx, "OUTBOX_DELIVERY_UNCONFIRMED")
		}
	}
}

func (o *Observer) deliverFrom(ctx context.Context, box ports.Outbox, n ports.Notification, parentAuthority bool, slots queueSlots, completions ports.CompletionOutbox) error {
	read, cancel := context.WithTimeout(ctx, o.s.ReadTimeout)
	defer cancel()
	c, err := box.Claim(read, n)
	if err != nil || c == nil {
		return err
	}
	n = c.Notice
	p, err := o.currentNoticePolicy(read, n, parentAuthority)
	if err != nil {
		return o.release(read, box, *c, err)
	}
	if reason := noticeMuteReason(p, n); reason != "" {
		return o.dispose(read, box, *c, ports.NoticeMuted, reason)
	}
	if n.Target == nil || !uuid.MatchString(*n.Target) {
		return o.dispose(read, box, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
	}

	var witness *ports.ParentNoticeWitness
	switch n.Kind {
	case ports.NoticeParent:
		if parentAuthority || o.d.Role != LocalAuthority || n.Origin.Kind != "child_task" {
			return o.dispose(read, box, *c, ports.NoticeCancelled, "PARENT_TASK_NOT_COMPLETED")
		}
		var deferNotice bool
		witness, deferNotice, err = o.parentWitness(read, n)
		if err != nil || deferNotice {
			return o.release(read, box, *c, err)
		}
		if witness == nil {
			// Revalidate an apparently stale completion at the owning store.
			_, err = box.Begin(read, *c, nil)
			return err
		}
	case ports.NoticeParentBlocked, ports.NoticeParentInput, ports.NoticeParentUnknown, ports.NoticeParentFollowUp:
		if parentAuthority {
			if n.Origin.Kind != "codex" || n.Origin.SessionID == nil || *n.Origin.SessionID != *n.Target {
				return o.dispose(read, box, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
			}
		} else if o.d.Role != LocalAuthority || n.Origin.Kind != "child_task" || n.Kind == ports.NoticeParentUnknown || n.Kind == ports.NoticeParentFollowUp {
			return o.dispose(read, box, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
		}
		// The Store rechecks membership, origin and current exception inside Begin.
	case ports.NoticeProgress, ports.NoticeCompletion, ports.NoticeCompletionSummary, ports.NoticeStopped, ports.NoticeFailure, ports.NoticeQuestion, ports.NoticeWatchdog, ports.NoticeFollowUp:
		if n.Origin.Kind != "codex" || n.Origin.SessionID == nil || *n.Origin.SessionID != *n.Target {
			return o.dispose(read, box, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
		}
		if n.Kind == ports.NoticeQuestion && (!strings.HasPrefix(n.DedupeKey, "question:") || n.DedupeKey == "question:") {
			return o.dispose(read, box, *c, ports.NoticeCancelled, "QUESTION_NOT_OPEN")
		}
	default:
		return o.dispose(read, box, *c, ports.NoticeUnsupported, "UNSUPPORTED_NOTICE_KIND")
	}
	// ParentOutbox revalidates the bound child alert at Begin. The parent has
	// no standalone worker process or local watchdog row of its own.
	parentStall := parentAuthority && n.Kind == ports.NoticeWatchdog && strings.HasPrefix(n.DedupeKey, "parent-stall:")
	if deliverable, err := o.checkDeliverable(read, box, *c, p, !parentStall && p.Mode == ports.NotificationQuiet); !deliverable {
		return err
	}
	verifier, canVerify := o.d.Sender.(interface {
		VerifyTarget(context.Context, string) (bool, error)
	})
	if canVerify {
		valid, err := verifier.VerifyTarget(read, *n.Target)
		if err != nil {
			var capability *ports.APIError
			if (n.Kind == ports.NoticeFailure || n.Kind == ports.NoticeWatchdog || n.Kind == ports.NoticeFollowUp || n.Kind == ports.NoticeParentFollowUp) &&
				errors.As(err, &capability) && capability.Code == ports.ErrUnsupportedCapability {
				return o.dispose(read, box, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
			}
			return o.release(read, box, *c, err)
		}
		if !valid {
			return o.dispose(read, box, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
		}
	}
	release, reachability, err := slots.acquire(read, o.d.Sender, *n.Target)
	if err != nil {
		return o.release(read, box, *c, err)
	}
	if reachability == ports.ControllerQueueOccupied {
		_, err := box.DisposeBeforeSend(read, *c, ports.NoticePending, new(ports.QueueOccupied))
		return err
	}
	defer release()
	p, err = o.currentNoticePolicy(read, n, parentAuthority)
	if err != nil {
		return o.release(read, box, *c, err)
	}
	if completions != nil && n.Kind == ports.NoticeCompletion {
		cutoff := completionCutoff(o.completionTime(), p)
		if completionExpired(n, cutoff) {
			batch, err := completions.ExpireCompletions(read, n.Repository, *n.Target, cutoff, "", c, noticeMuteReason(p, n) == "", o.completionBatchSize)
			if err != nil {
				return o.release(read, box, *c, err)
			}
			o.countExpiredCompletions(len(batch.Expired))
			if len(batch.Preserved) == 0 {
				return nil
			}
		}
	}
	if reason := noticeMuteReason(p, n); reason != "" {
		return o.dispose(read, box, *c, ports.NoticeMuted, reason)
	}
	if deliverable, err := o.checkDeliverable(read, box, *c, p, !parentStall); !deliverable {
		return err
	}
	c.ProgressModeSource = p.ModeSource
	c.Mode, c.StallInterval = p.Mode, p.StallInterval
	// Use the live verification and the lease held through Send. A diagnostic
	// from an earlier observation cannot authorize a queue attempt.
	c.ControllerWakeup = p.ControllerWakeup && canVerify && reachability == ports.ControllerCanAttempt
	a, err := box.Begin(read, *c, witness)
	if err != nil || a == nil {
		return err
	}
	slots.attempted(o.d.Sender, *n.Target)
	// Begin is the point of no return. Cancellation and any ambiguous result
	// leave the durable attempt unknown and outside Pending, across restarts.
	send, stop := context.WithTimeout(ctx, o.s.SendTimeout)
	receipt, err := o.d.Sender.Send(send, *a)
	stop()
	if err != nil || !validReceipt(*a, receipt) {
		o.count(ports.NoticeUnknown)
		return errUnavailable
	}
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), o.s.ReadTimeout)
	ok, err := box.Finish(finish, *a, *receipt)
	stop()
	if err != nil || !ok {
		o.count(ports.NoticeUnknown)
		return errUnavailable
	}
	o.count(ports.NoticeSent)
	return nil
}

func (o *Observer) checkDeliverable(ctx context.Context, box ports.Outbox, claim ports.NoticeClaim, policy ports.NotificationPolicy, checkWatchdog bool) (bool, error) {
	n := claim.Notice
	if expiredProgress(n, policy) {
		return false, o.dispose(ctx, box, claim, ports.NoticeCancelled, "PROGRESS_WINDOW_EXPIRED")
	}
	if checkWatchdog && n.Kind == ports.NoticeProgress && ports.ProgressMilestone(n.DedupeKey) != "" && o.d.Watchdog != nil {
		subject, _ := ports.ProgressSubject(n.DedupeKey, time.Now())
		if subject != string(n.TaskID) { // ParentOutbox checks its checkpoint in Begin.
			current, err := o.currentProgress(ctx, n, ports.RunID(subject), policy)
			if err != nil {
				return false, o.release(ctx, box, claim, err)
			}
			if !current {
				return false, o.dispose(ctx, box, claim, ports.NoticeCancelled, "PROGRESS_CHECKPOINT_CHANGED")
			}
		}
	}
	if n.Kind == ports.NoticeWatchdog && checkWatchdog {
		state, err := o.watchdogNoticeState(ctx, n, policy)
		if state != ports.NoticeClaimed || err != nil {
			return false, o.disposeWatchdog(ctx, box, claim, state, err)
		}
	}
	if o.d.Sender == nil || policy.Sender.Available != nil && !*policy.Sender.Available {
		return false, o.release(ctx, box, claim, nil)
	}
	return true, nil
}

func (o *Observer) currentProgress(ctx context.Context, n ports.Notification, run ports.RunID, policy ports.NotificationPolicy) (bool, error) {
	sample, _, err := o.d.Watchdog.ReadWatchdog(ctx, n.TaskID)
	if err != nil || sample == nil {
		return false, err
	}
	d := readSampleDetail(sample)
	if d.SampleError || d.Status != "running" || d.Phase != ports.RunRunning || !sameID(runID(sample.Run), &run) {
		return false, nil
	}
	// Dispatch may run before the next sample, including after a restart.
	row, active, err := o.progressTarget(ctx, n.TaskID)
	if err != nil || row.Stop || row.Summary.State != "running" || row.Revision != sample.Revision || row.Revision != d.Revision ||
		active == nil || active.State != ports.RunRunning || active.Binding.RunID != run || !sameID(row.Summary.Task.Generation, d.Generation) {
		return false, err
	}
	var stage stageFacts
	if json.Unmarshal(active.Stage, &stage) != nil || stage.Run != "" && stage.Run != run || stage.ID != d.Stage || stage.Turn != d.Attempt {
		return false, nil
	}
	_, checkpoint, legacy := d.Milestone(n.TaskID, run, policy.ModeSource == ports.NotificationLegacyDefault)
	key := ports.ProgressMilestone(n.DedupeKey)
	return checkpoint != "" && (checkpoint == key || legacy == key), nil
}

func (o *Observer) progressTarget(ctx context.Context, id ports.TaskID) (ports.TaskRecord, *ports.RunRecord, error) {
	if snapshot, ok := o.d.Rows.(watchdogTargetReader); ok {
		return snapshot.WatchdogTarget(ctx, id)
	}
	row, err := o.d.Rows.Task(ctx, id)
	if err != nil {
		return row, nil, err
	}
	runs, err := o.d.Rows.Runs(ctx, id)
	if err != nil || len(runs) == 0 {
		return row, nil, err
	}
	return row, &runs[0], nil
}

func (o *Observer) currentNoticePolicy(ctx context.Context, n ports.Notification, parentAuthority bool) (ports.NotificationPolicy, error) {
	if parentAuthority {
		return o.d.ParentPolicy(ctx, n.Repository)
	}
	return o.NotificationPolicy(ctx, &n.Repository.Key)
}

func noticeMuteReason(p ports.NotificationPolicy, n ports.Notification) ports.ErrorCode {
	for _, key := range p.Muted {
		if key == n.Repository.Key {
			return "REPOSITORY_MUTED"
		}
	}
	if !p.Enabled {
		return "NOTIFICATIONS_DISABLED"
	}
	switch n.Kind {
	case ports.NoticeProgress:
		if p.Mode == ports.NotificationQuiet || p.Mode == ports.NotificationNormal && ports.ProgressMilestone(n.DedupeKey) == "" {
			return ports.NotificationModeSuppressed
		}
	case ports.NoticeParentUnknown:
		if p.Mode == ports.NotificationQuiet {
			return ports.NotificationModeSuppressed
		}
	case ports.NoticeParentFollowUp:
		if p.Mode == ports.NotificationQuiet && n.RelatedKind == ports.NoticeParentUnknown {
			return ports.NotificationModeSuppressed
		}
	case ports.NoticeWatchdog:
		if strings.HasPrefix(n.DedupeKey, "parent-stall:") && p.Mode == ports.NotificationQuiet {
			return ports.NotificationModeSuppressed
		}
	}
	return ""
}

func expiredProgress(n ports.Notification, p ports.NotificationPolicy) bool {
	if n.Kind != ports.NoticeProgress {
		return false
	}
	subject, interval := ports.ProgressSubject(n.DedupeKey, time.Now())
	return subject == "" || interval != p.ProgressInterval
}

func (o *Observer) disposeWatchdog(ctx context.Context, box ports.Outbox, c ports.NoticeClaim, state ports.NoticeState, err error) error {
	switch {
	case err != nil || state == ports.NoticePending:
		return o.release(ctx, box, c, err)
	case state == ports.NoticeMuted:
		return o.dispose(ctx, box, c, state, ports.NotificationModeSuppressed)
	default:
		return o.dispose(ctx, box, c, state, "WATCHDOG_ALERT_INACTIVE")
	}
}

func (o *Observer) release(ctx context.Context, box ports.Outbox, c ports.NoticeClaim, cause error) error {
	_, err := box.DisposeBeforeSend(ctx, c, ports.NoticePending, nil)
	if err != nil || cause != nil {
		return errUnavailable
	}
	return nil
}

func (o *Observer) dispose(ctx context.Context, box ports.Outbox, c ports.NoticeClaim, state ports.NoticeState, code ports.ErrorCode) error {
	ok, err := box.DisposeBeforeSend(ctx, c, state, &code)
	if ok && err == nil {
		o.count(state)
	}
	return err
}

func (o *Observer) parentWitness(ctx context.Context, n ports.Notification) (*ports.ParentNoticeWitness, bool, error) {
	member, err := o.d.Parents.ResolveMember(ctx, n.TaskID)
	if err != nil || member == nil || member.ParentID == nil || member.ID != n.TaskID {
		return nil, false, err
	}
	p, err := o.d.Parents.Parent(ctx, *member.ParentID)
	if err != nil {
		return nil, false, err
	}
	var source struct {
		Backend string    `json:"backend"`
		Mirror  bool      `json:"cluster_mirror"`
		Origin  []*string `json:"origin"`
		Product struct {
			Commit ports.GitOID `json:"commit"`
		} `json:"product"`
	}
	if json.Unmarshal(p.Document, &source) != nil {
		return nil, false, errUnavailable
	}
	if p.Task.ID != *member.ParentID || source.Backend != "local" || source.Mirror || p.Stop ||
		p.Final.Task.ID != n.TaskID || len(source.Origin) != 2 || source.Origin[0] == nil ||
		*source.Origin[0] != "codex" || source.Origin[1] == nil || *source.Origin[1] != *n.Target {
		return nil, false, nil
	}
	if p.Status == "notifying" || p.Status == "reconciling" {
		return nil, true, nil
	}
	commit := source.Product.Commit
	if p.Status != "completed" || p.Final.State != "passed" || p.Final.Artifact == nil ||
		commit == "" || p.Final.Artifact.Commit != commit ||
		n.DedupeKey != "task-completed:"+string(p.Task.ID)+":"+string(commit) {
		return nil, false, nil
	}
	final, err := o.d.Rows.Task(ctx, n.TaskID)
	if err != nil {
		return nil, false, err
	}
	if final.Stop {
		return nil, false, nil
	}
	if final.Summary.State != "completed" {
		return nil, true, nil
	}
	return &ports.ParentNoticeWitness{ParentID: p.Task.ID, FinalID: n.TaskID, Commit: commit, Epoch: p.Epoch, Target: *n.Target}, false, nil
}
