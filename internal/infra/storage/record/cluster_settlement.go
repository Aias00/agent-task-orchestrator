package record

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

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

func DeniedCommandResult() (ports.JSONDocument, error) {
	return json.Marshal(ports.Envelope[ports.JSONDocument]{
		SchemaVersion: ports.EnvelopeVersion, OK: false, Error: contract.Error(ports.ErrForbidden, nil),
	})
}

// BindStandaloneAcceptance freezes a bare CLI approval at admission. The
// request digest still describes the caller's original arguments, so a retry
// replays that same command. The execution host verifies the pair and the
// actual worktree under its product lock immediately before writing.
func BindStandaloneAcceptance(t ports.ClusterTask, args Object) error {
	if Get[ports.ProductID](args, "product_id") != "" {
		if Get[ports.RunID](args, "run_id") == "" {
			return Error(ports.ErrUsage)
		}
		return nil
	}
	if t.Status != "completed" || t.Snapshot == nil {
		return Error(ports.ErrChecksRequired)
	}
	var observation ClusterObservation
	if err := json.Unmarshal(t.Snapshot.Document, &observation); err != nil {
		return err
	}
	if !observation.CompletedRun() || observation.Product.ID == "" {
		return Error(ports.ErrChecksRequired)
	}
	if err := args.Set("run_id", *observation.Execution.Run); err != nil {
		return err
	}
	return args.Set("product_id", observation.Product.ID)
}
