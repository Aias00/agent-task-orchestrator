package observer

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (o *Observer) dispatch(ctx context.Context) {
	read, cancel := context.WithTimeout(ctx, o.s.ReadTimeout)
	rows, err := o.d.Outbox.Pending(read)
	cancel()
	if err != nil {
		o.fault(ctx, "OUTBOX_READ_FAILED")
		return
	}
	for _, n := range rows {
		if ctx.Err() != nil {
			break
		}
		if n.State != ports.NoticePending && n.State != ports.NoticeClaimed {
			continue
		}
		if o.deliver(ctx, n) != nil {
			o.fault(ctx, "OUTBOX_DELIVERY_UNCONFIRMED")
		}
	}
}

func (o *Observer) deliver(ctx context.Context, n ports.Notification) error {
	read, cancel := context.WithTimeout(ctx, o.s.ReadTimeout)
	defer cancel()
	c, err := o.d.Outbox.Claim(read, n)
	if err != nil || c == nil {
		return err
	}
	n = c.Notice
	p, err := o.NotificationPolicy(read, &n.Repository.Key)
	if err != nil {
		return o.release(read, *c, err)
	}
	for _, key := range p.Muted {
		if key == n.Repository.Key {
			return o.dispose(read, *c, ports.NoticeMuted, "REPOSITORY_MUTED")
		}
	}
	if !p.Enabled {
		return o.dispose(read, *c, ports.NoticeMuted, "NOTIFICATIONS_DISABLED")
	}
	if n.Target == nil || !uuid.MatchString(*n.Target) {
		return o.dispose(read, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
	}

	var witness *ports.ParentNoticeWitness
	switch n.Kind {
	case ports.NoticeParent:
		var deferNotice bool
		witness, deferNotice, err = o.parentWitness(read, n)
		if err != nil || deferNotice {
			return o.release(read, *c, err)
		}
		if witness == nil {
			return o.dispose(read, *c, ports.NoticeCancelled, "PARENT_TASK_NOT_COMPLETED")
		}
	case ports.NoticeParentBlocked, ports.NoticeParentInput:
		if o.d.Role != LocalAuthority || n.Origin.Kind != "child_task" {
			return o.dispose(read, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
		}
		// The Store rechecks membership, origin and current exception inside Begin.
	case ports.NoticeCompletion, ports.NoticeFailure, ports.NoticeQuestion, ports.NoticeWatchdog:
		if n.Origin.Kind != "codex" || n.Origin.SessionID == nil || *n.Origin.SessionID != *n.Target {
			return o.dispose(read, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
		}
		if n.Kind == ports.NoticeQuestion && (!strings.HasPrefix(n.DedupeKey, "question:") || n.DedupeKey == "question:") {
			return o.dispose(read, *c, ports.NoticeCancelled, "QUESTION_NOT_OPEN")
		}
	default:
		return o.dispose(read, *c, ports.NoticeUnsupported, "UNSUPPORTED_NOTICE_KIND")
	}
	if o.d.Sender == nil || p.Sender.Available != nil && !*p.Sender.Available {
		return o.release(read, *c, nil)
	}
	if verifier, ok := o.d.Sender.(interface {
		VerifyTarget(context.Context, string) (bool, error)
	}); ok {
		valid, err := verifier.VerifyTarget(read, *n.Target)
		if err != nil {
			return o.release(read, *c, err)
		}
		if !valid {
			return o.dispose(read, *c, ports.NoticeUnsupported, "INVALID_NOTICE_TARGET")
		}
	}
	if n.Kind == ports.NoticeWatchdog {
		state, err := o.watchdogNoticeState(read, n)
		if err != nil || state == ports.NoticePending {
			return o.release(read, *c, err)
		}
		if state == ports.NoticeCancelled {
			return o.dispose(read, *c, state, "WATCHDOG_ALERT_INACTIVE")
		}
	}
	a, err := o.d.Outbox.Begin(read, *c, witness)
	if err != nil || a == nil {
		return err
	}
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
	ok, err := o.d.Outbox.Finish(finish, *a, *receipt)
	stop()
	if err != nil || !ok {
		o.count(ports.NoticeUnknown)
		return errUnavailable
	}
	o.count(ports.NoticeSent)
	return nil
}

func (o *Observer) release(ctx context.Context, c ports.NoticeClaim, cause error) error {
	_, err := o.d.Outbox.DisposeBeforeSend(ctx, c, ports.NoticePending, nil)
	if err != nil || cause != nil {
		return errUnavailable
	}
	return nil
}

func (o *Observer) dispose(ctx context.Context, c ports.NoticeClaim, state ports.NoticeState, code ports.ErrorCode) error {
	ok, err := o.d.Outbox.DisposeBeforeSend(ctx, c, state, &code)
	if ok && err == nil {
		o.count(state)
	}
	return err
}

func (o *Observer) parentWitness(ctx context.Context, n ports.Notification) (*ports.ParentNoticeWitness, bool, error) {
	if o.d.Role != LocalAuthority || n.Origin.Kind != "child_task" {
		return nil, false, nil
	}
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
	if p.Status == "reconciling" {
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
