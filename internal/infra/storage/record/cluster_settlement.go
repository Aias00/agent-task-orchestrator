package record

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

// CheckSettlement runs under the controller's lease and command locks. Only
// the first dispatch can initiate a launch. Recovery of an unknown effect
// must remain possible during drain or after a later control operation.
func CheckSettlement(t ports.ClusterTask, prior, c ports.CommandRecord, requireAdmission func() error) error {
	if c.ID != prior.ID || c.TaskID != t.Task.ID || c.TaskID != prior.TaskID ||
		c.Version != prior.Version || c.Kind != prior.Kind || c.Digest != prior.Digest || c.Principal != prior.Principal {
		return Error(ports.ErrBindingChanged)
	}
	switch c.State {
	case ports.CommandUnknown, ports.CommandAcknowledged, ports.CommandFailed:
	default:
		return Error(ports.ErrUsage)
	}
	dispatching := prior.State == ports.CommandPending && c.State == ports.CommandUnknown
	if dispatching && c.Version != t.Version && (c.Kind.LaunchesStandalone() || c.Kind == ports.CommandStop || c.Kind == ports.CommandRecover) {
		return Error(ports.ErrStaleRequest)
	}
	if dispatching && c.Kind.LaunchesStandalone() {
		if t.Desired != "run" {
			return Error(ports.ErrStopped)
		}
		if err := requireAdmission(); err != nil {
			return err
		}
	}
	return nil
}

// NeedsStopReconciliation permits reading the original node journal under
// the new lease. Issuing a launch still requires the exact input fence.
func NeedsStopReconciliation(t ports.ClusterTask, c ports.CommandRecord) bool {
	return c.State == ports.CommandUnknown && t.Desired == "stop" && c.Version < t.Version &&
		(c.Kind.LaunchesStandalone() || c.Kind == ports.CommandRecover || c.Kind == ports.CommandStop)
}
