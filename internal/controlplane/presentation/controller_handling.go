package presentation

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Keep the authority's occurrence, owner and receipts intact. A preflight
// samples the host now and must never rewrite this historical evidence.
type controllerNotice struct {
	ports.NoticeFollowThrough
	Wake ControllerWakeView `json:"controller_wake"`
}

type ControllerWakeView struct {
	Source               string                       `json:"source"`
	Responsible          ports.ExecutionResponsible   `json:"responsible,omitempty"`
	Reachability         ports.ControllerReachability `json:"reachability"`
	NativeWakeCapability ports.WakeCapability         `json:"native_wake_capability"`
	Delivery             string                       `json:"delivery"`
	Reminder             string                       `json:"reminder"`
	NativeWake           string                       `json:"native_wake_ack"`
	Read                 string                       `json:"read"`
	Stage                string                       `json:"stage"`
	NextStep             string                       `json:"next_step"`
	Timing               controllerTiming             `json:"timing"`
}

// A null interval has no ordered pair of comparable clocks. In particular
// neither a worker checkpoint nor the time of this query is a receipt.
type controllerTiming struct {
	SinceToDelivery *float64 `json:"since_to_delivery_seconds"`
	DeliveryToRead  *float64 `json:"delivery_to_read_seconds"`
	ReadToClaim     *float64 `json:"read_to_claim_seconds"`
	ClaimToDiagnose *float64 `json:"claim_to_diagnose_seconds"`
}

func UnverifiedControllerWake(source string) *ControllerWakeView {
	return &ControllerWakeView{Source: source, Reachability: ports.ControllerUnknown, NativeWakeCapability: ports.WakeUnknown,
		Delivery: "unknown", Reminder: "unknown",
		NativeWake: "unknown", Read: "unknown", Stage: "unknown", NextStep: "verify_current_status"}
}

// SQLite also represents missing evidence as zero Unix seconds. Converting
// that sentinel to time.Time produces the epoch, not the Go zero value.
func evidenceTime(at *time.Time) bool {
	return at != nil && at.After(time.Unix(0, 0))
}

func elapsedEvidence(start, end *time.Time) *float64 {
	if !evidenceTime(start) || !evidenceTime(end) || end.Before(*start) {
		return nil
	}
	return new(end.Sub(*start).Seconds())
}

func deliveryStage(d *ports.InterventionDelivery) string {
	if d == nil || d.State == "" {
		return "unknown"
	}
	switch d.State {
	case ports.NoticePending:
		if d.Reason == ports.QueueOccupied {
			return "queue_occupied"
		}
	case ports.NoticeSent:
		return "queued"
	case ports.NoticeClaimed:
		return "pre_send"
	case ports.NoticeAvailable:
		return "pull_only"
	}
	return string(d.State)
}

// ControllerWake projects only the evidence already bound to this occurrence.
// A claim is valid without a read, and a caller may read via catch-up while
// the initial send is still pending. A reminder is a separate attempt.
func ControllerWake(f ports.NoticeFollowThrough) ControllerWakeView {
	w := *UnverifiedControllerWake("notice_follow_through")
	if !contract.ValidSHA(ports.SHA256(f.ID)) || !contract.ValidID(string(f.TaskID), "task") ||
		f.RunID == nil && (f.Since == nil || f.Since.IsZero()) || f.RunID != nil && !contract.ValidID(string(*f.RunID), "run") ||
		f.ParentID != nil && (!contract.ValidID(string(*f.ParentID), "task") || f.Epoch == nil || *f.Epoch < 0 ||
			*f.ParentID != f.TaskID && (f.Generation == nil || *f.Generation < 0)) {
		return *UnverifiedControllerWake("incomplete_binding")
	}
	w.Delivery, w.Reminder = deliveryStage(f.Delivery), deliveryStage(f.Reminder)
	w.Responsible = f.Responsible
	if f.Delivery != nil && (f.Delivery.Destination == "origin_codex" || f.Delivery.Destination == "origin_dsh_inbox") {
		w.NativeWakeCapability = ports.WakeUnsupported
	}
	if evidenceTime(f.ReadAt) {
		w.Read = "explicit"
	}
	// Parent state_at may originate at an execution node. Only a standalone
	// incident starts on the same host as the initial outbox record.
	if w.Delivery == "queued" {
		if f.ParentID == nil {
			w.Timing.SinceToDelivery = elapsedEvidence(f.Since, f.Delivery.At)
		}
		w.Timing.DeliveryToRead = elapsedEvidence(f.Delivery.At, f.ReadAt)
	}
	w.Timing.ReadToClaim = elapsedEvidence(f.ReadAt, f.ClaimedAt)
	// Progress on a recovery may be a worker lease or a host-check event.
	// Only a handling receipt can establish when diagnosis began.
	if f.State == ports.FollowDiagnosing || f.State == ports.FollowResolved || f.State == ports.FollowSuperseded {
		w.Timing.ClaimToDiagnose = elapsedEvidence(f.ClaimedAt, f.ProgressAt)
	}
	switch {
	case f.State == ports.FollowResolved || f.State == ports.FollowSuperseded:
		w.Stage, w.NextStep = string(f.State), "none"
	case !f.Current:
		w.Stage, w.NextStep = "historical", "none"
	case f.State == ports.FollowWaiting:
		w.Stage, w.NextStep = "waiting_user", "verify_decision"
	case f.State == ports.FollowRecovering:
		w.Stage, w.NextStep = "recovering", "inspect_recovery"
	case f.Responsible != ports.ResponsibleController:
		w.Source = "responsibility_unconfirmed"
	case f.State == ports.FollowDiagnosing:
		w.Stage, w.NextStep = "diagnosing", "verify_resolution"
	case f.State == ports.FollowClaimed:
		w.Stage, w.NextStep = "claimed_waiting_progress", "diagnose"
	case f.State == ports.FollowPending && w.Read == "explicit":
		w.Stage, w.NextStep = "read_unclaimed", "verify_before_claim"
	case f.State == ports.FollowPending:
		switch w.Delivery {
		case "queued":
			w.Stage, w.NextStep = "queued_read_unconfirmed", "refresh_and_confirm_read"
		case "queue_occupied":
			w.Stage, w.NextStep = "queue_occupied_before_send", "inspect_controller_inbox"
		case "pending", "pre_send", "not_queued":
			w.Stage, w.NextStep = "waiting_delivery", "inspect_controller_inbox"
		case "unknown":
			w.Stage, w.NextStep = "delivery_unknown", "inspect_controller_inbox"
		default:
			w.Stage, w.NextStep = "unclaimed", "inspect_controller_inbox"
		}
	}
	return w
}

func controllerNotices(rows []ports.NoticeFollowThrough) []controllerNotice {
	out := make([]controllerNotice, len(rows))
	for i, f := range rows {
		out[i] = controllerNotice{NoticeFollowThrough: f, Wake: ControllerWake(f)}
	}
	return out
}
