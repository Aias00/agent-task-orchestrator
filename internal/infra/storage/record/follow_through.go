package record

import (
	"strconv"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func FollowThroughKey(prefix string, f ports.NoticeFollowThrough, phase string) string {
	key := prefix + f.ID + ":" + phase
	if phase == "no_progress" && f.ProgressAt != nil {
		key += ":" + strconv.FormatInt(f.ProgressAt.UnixNano(), 10)
	}
	return key
}

func FollowThroughReminderCovers(n ports.Notification, f ports.NoticeFollowThrough) bool {
	return n.State == ports.NoticeSent || n.State == ports.NoticeUnknown ||
		n.State != ports.NoticeCancelled && (f.ProgressAt == nil || !f.ProgressAt.After(n.CreatedAt))
}

func FollowThroughPhase(f ports.NoticeFollowThrough) string {
	if !f.Current || f.Responsible != ports.ResponsibleController {
		return ""
	}
	switch f.State {
	case ports.FollowPending:
		return "unclaimed"
	case ports.FollowClaimed, ports.FollowDiagnosing:
		return "no_progress"
	}
	return ""
}

// A reminder belongs to one phase of one occurrence. A duplicate receipt
// cannot reset the clock or consume another reminder.
func FollowThroughReminder(f ports.NoticeFollowThrough, now time.Time, interval time.Duration) string {
	phase := FollowThroughPhase(f)
	if phase == "" || interval <= 0 {
		return ""
	}
	var since *time.Time
	switch f.State {
	case ports.FollowPending:
		since = f.Since
		if d := f.Delivery; d != nil && d.State == ports.NoticeSent && d.At != nil && (since == nil || d.At.After(*since)) {
			since = d.At
		}
	case ports.FollowClaimed, ports.FollowDiagnosing:
		since = f.ClaimedAt
		if f.ProgressAt != nil {
			since = f.ProgressAt
		}
	default:
		return ""
	}
	if since == nil || now.Sub(*since) < interval {
		return ""
	}
	return phase
}

func AdvanceFollowThrough(f *ports.NoticeFollowThrough, r ports.FollowThroughReceipt, now time.Time) (bool, error) {
	if FollowThroughPhase(*f) == "" || f.ID != r.Occurrence || f.RunID == nil && f.Since == nil {
		return false, Error(ports.ErrStaleRequest)
	}
	switch r.Action {
	case ports.FollowRead:
		if f.ReadAt != nil {
			return false, nil
		}
		// Reading is independent of handling and its reminder clock.
		f.ReadAt = &now
	case ports.FollowTakeover:
		if f.ClaimedAt != nil {
			return false, nil
		}
		f.State, f.ClaimedAt = ports.FollowClaimed, &now
	case ports.FollowDiagnose:
		if f.ClaimedAt == nil {
			return false, Error(ports.ErrStaleRequest)
		}
		if f.ProgressAt != nil {
			return false, nil
		}
		f.State, f.ProgressAt = ports.FollowDiagnosing, &now
	default:
		return false, Error(ports.ErrUsage)
	}
	return true, nil
}

func ApplyFollowThroughReceipt(f *ports.NoticeFollowThrough, receipt ports.NoticeFollowThrough) {
	if FollowThroughPhase(*f) == "" || receipt.State == ports.FollowResolved {
		return
	}
	f.ReadAt = receipt.ReadAt
	f.ClaimedAt, f.ProgressAt = receipt.ClaimedAt, receipt.ProgressAt
	if f.State == ports.FollowPending && f.ClaimedAt != nil {
		f.State = ports.FollowClaimed
		if f.ProgressAt != nil {
			f.State = ports.FollowDiagnosing
		}
	}
}

// A lease or a check receipt can advance handling without switching runs.
func HostCheckFollowThrough(g *ports.HostCheckGuidance, run *ports.RunID, now time.Time) *ports.HostCheckGuidance {
	if !g.BindsRun(run) {
		return nil
	}
	current := g.At(now)
	switch current.Phase {
	case "host_check_claimed", "host_check_running":
		if current.State == ports.HostHandoffClaimed && current.Assignee != nil && current.LeaseUntil != nil {
			return &current
		}
	case "importing_host_receipt", "worker_reconciliation":
		if current.Receipt > 0 {
			return &current
		}
	}
	return nil
}

func FollowThroughMessage(f ports.NoticeFollowThrough, phase string) string {
	subject := string(f.TaskID)
	if f.ParentID != nil && *f.ParentID != f.TaskID {
		subject = string(*f.ParentID) + " / " + subject
	}
	action := "主控尚无接手回执。"
	if phase == "no_progress" {
		action = "主控已接手，超过停滞间隔未见新的处置证据。"
	}
	return "ATO " + subject + " · " + string(f.Reason) + " · " + action +
		"请用 ato status 核对当前运行、问题实例和待办。处理实例 " + f.ID + "。"
}

func NoticeDelivery(n ports.Notification, destination string) ports.InterventionDelivery {
	d := ports.InterventionDelivery{Destination: destination, State: n.State, At: &n.UpdatedAt}
	if n.State == ports.NoticePending && n.Reason != nil && *n.Reason == ports.QueueOccupied {
		d.Reason = ports.QueueOccupied
	}
	if n.State == ports.NoticeSent && (n.ReceiptID == nil || *n.ReceiptID == "") {
		d.State = ports.NoticeUnknown
	}
	if d.State == ports.NoticeUnknown {
		d.Reason = "DELIVERY_UNCONFIRMED"
	}
	return d
}
