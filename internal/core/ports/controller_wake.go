package ports

import "time"

// WakeCapability describes a host operation, never the outcome of a notice.
type WakeCapability string

const (
	WakeUnknown     WakeCapability = "unknown"
	WakeUnavailable WakeCapability = "unavailable"
	WakeUnsupported WakeCapability = "unsupported"
	WakeSupported   WakeCapability = "supported"
	WakeBlocked     WakeCapability = "blocked"
	WakeAttemptable WakeCapability = "attemptable"
)

type ControllerWakeCapabilities struct {
	QueueReadCommand     bool           `json:"queue_read_command_available"`
	NotificationCommand  bool           `json:"notification_command_available"`
	QueueRead            WakeCapability `json:"queue_read"`
	NotificationDelivery WakeCapability `json:"notification_delivery"`
	NativeWakeAck        WakeCapability `json:"native_wake_ack"`
	ReadAck              WakeCapability `json:"read_ack"`
}

type ControllerReachability string

const (
	ControllerUnknown          ControllerReachability = "unknown"
	ControllerUnbound          ControllerReachability = "unbound"
	ControllerUnsupported      ControllerReachability = "unsupported"
	ControllerInvalidTarget    ControllerReachability = "invalid_target"
	ControllerProbeUnavailable ControllerReachability = "probe_unavailable"
	ControllerQueueOccupied    ControllerReachability = "queue_occupied"
	ControllerCanAttempt       ControllerReachability = "can_attempt"
	ControllerPullOnly         ControllerReachability = "pull_only"
	ControllerMuted            ControllerReachability = "muted"
)

// ControllerWakeDiagnostic is a point-in-time preflight for the original
// controller. No address, provider output or queue contents cross this port.
// Even ControllerCanAttempt requires all normal send gates to run again.
type ControllerWakeDiagnostic struct {
	Capabilities ControllerWakeCapabilities `json:"capabilities"`
	Reachability ControllerReachability     `json:"reachability"`
	Source       string                     `json:"source"`
	ObservedAt   time.Time                  `json:"observed_at"`
}
