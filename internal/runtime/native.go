package runtime

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
)

// nativeDelivery adds a local grant to the provider's shared offer protocol.
// Node runs receive their grant from the cluster authority.
type nativeDelivery struct {
	provider.NativeDelivery
}

var _ ports.NativeInput = nativeDelivery{}

func (n nativeDelivery) Offer(ctx context.Context, run ports.RunBinding, turn ports.NativeTurn) (*ports.LiveInputOffer, error) {
	if !sameRun(n.Run, run) {
		return nil, invalid(ports.ErrBindingChanged)
	}
	if run.Task.Node == nil && run.Task.Kind == ports.StandaloneTask {
		call, cancel := short(ctx)
		defer cancel()
		pending, err := n.Tx.UnresolvedLiveInput(call, run.Task.ID)
		if err != nil {
			return nil, err
		}
		if len(pending) != 0 {
			return nil, invalid(ports.ErrInputDeliveryUnknown)
		}
		records, err := n.Materials.StoredInputs(call, run.Task.ID)
		if err != nil {
			return nil, err
		}
		if ports.Revision(len(records)) <= n.Selected.Revision {
			return nil, nil
		}
		if err = n.Tx.GrantLiveInput(call, ports.LiveInputGrant{Run: n.Run, Records: records}); err != nil {
			return nil, err
		}
	}
	return n.NativeDelivery.Offer(ctx, run, turn)
}
