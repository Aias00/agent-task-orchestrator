package record

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type wakeupFenceKey struct{}

// NeedsFollowThrough requests the same transaction-local decision and run
// checks as status. The opt-in is scoped to one Begin, never stored on a claim.
func (n ParentNotification) NeedsFollowThrough(ctx context.Context) bool {
	if n.Attempt != "" {
		return false
	}
	switch n.Notice.Kind {
	case ports.NoticeParentFollowUp:
		return true
	case ports.NoticeParentBlocked, ports.NoticeParentUnknown:
		return ctx.Value(wakeupFenceKey{}) == n.Notice.ID
	}
	return false
}

// WakeupMember restricts extra question reads to the member at this send
// fence. Legacy sampling, receipt handling and text delivery need no overlay.
func (p Parent) WakeupMember(ctx context.Context) ports.TaskID {
	id, ok := ctx.Value(wakeupFenceKey{}).(ports.NoticeID)
	if !ok {
		return ""
	}
	n := p.Notifications[id]
	if !n.NeedsFollowThrough(ctx) {
		return ""
	}
	return n.MemberID
}

// CheckClusterAnswers uses the same run, generation and control epoch for
// both ledgers. A blocked member may still need an action-policy approval
// even when the original notification carried no decision evidence.
func (p *Parent) CheckClusterAnswers(ctx context.Context, id ports.NoticeID, closed func(ParentNotification, ports.RequestID) (bool, *time.Time, error)) error {
	n := p.Notifications[id]
	if id == "" || n.NeedsFollowThrough(ctx) {
		if err := p.CheckFollowThroughAnswers(closed); err != nil {
			return err
		}
	}
	if member := p.WakeupMember(ctx); member != "" && member == n.MemberID {
		o := p.boundDecisionObservation(n.Member, n.RunID, n.Generation)
		for _, q := range o.Questions {
			resolved, _, err := closed(n, q)
			if err != nil {
				return err
			}
			if !resolved {
				if p.FollowThroughFacts == nil {
					p.FollowThroughFacts = make(map[ports.TaskID]FollowThroughFacts)
				}
				facts := p.FollowThroughFacts[member]
				facts.OpenQuestion = true
				p.FollowThroughFacts[member] = facts
				break
			}
		}
	}
	return p.CheckNoticeAnswers(id, func(n ParentNotification, q ports.RequestID) (bool, error) {
		found, _, err := closed(n, q)
		return found, err
	})
}

// The wire type is an allowlist. Neither the notification nor the handling
// record itself is a public message. A hint only asks for a fresh status read.
type wakePayload struct {
	TaskID         ports.TaskID      `json:"task_id"`
	ParentID       *ports.TaskID     `json:"parent_task_id,omitempty"`
	ChildID        *ports.TaskID     `json:"child_task_id,omitempty"`
	Occurrence     string            `json:"occurrence_id"`
	RunID          *ports.RunID      `json:"run_id,omitempty"`
	Generation     *ports.Generation `json:"generation,omitempty"`
	Epoch          *ports.Epoch      `json:"control_epoch,omitempty"`
	Reason         string            `json:"reason"`
	ActionRequired string            `json:"action_required"`
}

// ControllerWakeup is called under the outbox send fence with an occurrence
// selected by that authority. Empty means to use the existing notice verbatim.
func ControllerWakeup(f ports.NoticeFollowThrough, kind ports.NoticeKind) string {
	phase := FollowThroughPhase(f)
	if phase == "" || f.Resolution != nil || !contract.ValidSHA(ports.SHA256(f.ID)) ||
		!contract.ValidID(string(f.TaskID), "task") || (f.RunID == nil && f.Since == nil) ||
		(f.RunID != nil && !contract.ValidID(string(*f.RunID), "run")) {
		return ""
	}
	// Never forward free-form blocker codes. These classifications come
	// from the validated notice kind or the current reminder phase.
	var reason string
	switch kind {
	case ports.NoticeFailure, ports.NoticeWatchdog, ports.NoticeParentBlocked, ports.NoticeParentUnknown:
		reason = string(kind)
	case ports.NoticeFollowUp, ports.NoticeParentFollowUp:
		reason = phase
	default:
		return ""
	}
	payload := wakePayload{TaskID: f.TaskID, Occurrence: f.ID, RunID: f.RunID, Generation: f.Generation,
		Epoch: f.Epoch, Reason: reason, ActionRequired: "refresh_status"}
	if f.ParentID != nil {
		if !contract.ValidID(string(*f.ParentID), "task") || f.Epoch == nil || *f.Epoch < 0 {
			return ""
		}
		if *f.ParentID != f.TaskID {
			if f.Generation == nil || *f.Generation < 0 {
				return ""
			}
			payload.ParentID, payload.ChildID = f.ParentID, &f.TaskID
		}
	}
	raw, err := json.Marshal(struct {
		Version int         `json:"version"`
		Type    string      `json:"type"`
		Payload wakePayload `json:"payload"`
	}{Version: 1, Type: "controller.wakeup", Payload: payload})
	if err != nil {
		return ""
	}
	return string(raw)
}

// MemberWakeup matches the exact member including the final stage. A parent
// notice must be the initial delivery selected by followThrough. Only the
// local execution outbox binds its own signal outside the parent ledger.
func (p Parent) MemberWakeup(kind ports.NoticeKind, member ports.TaskID, run *ports.RunID, generation ports.Generation, source ports.NoticeID, now time.Time) string {
	if (kind != ports.NoticeParentBlocked && kind != ports.NoticeParentUnknown) || (source == "" && p.Backend != "local") {
		return ""
	}
	for _, row := range p.followThrough(now) {
		if row.deliveryID != source || row.kind != kind || !Equal(row.RunID, run) {
			continue
		}
		if (row.member == "" && member == "") || (row.TaskID == member && Equal(row.Generation, &generation)) {
			return ControllerWakeup(row.NoticeFollowThrough, kind)
		}
	}
	return ""
}

// Keep the source body for history and enqueue deduplication. Only the
// attempt handed to the sender carries the exact alternate bytes.
func DispatchNotice(n ports.Notification, wakeup string) ports.Notification {
	if wakeup != "" {
		n.Body = wakeup
	}
	return n
}
