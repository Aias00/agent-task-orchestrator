package observer

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// A slot spans the native queue check and send. A nil lease means the target
// already has queued input. Do not begin a durable send in either failure case.
type queueSlotSender interface {
	AcquireQueueSlot(context.Context, string) (ports.FileLease, error)
}

// Remember occupied destinations only for this pass. Stale notices cancelled by
// Begin do not use a slot, so a current notice can still be delivered this pass.
type queueSlots map[string]bool

func (slots queueSlots) acquire(ctx context.Context, sender ports.NoticeSender, target string) (release func(), reachability ports.ControllerReachability, err error) {
	gate, ok := sender.(queueSlotSender)
	if !ok {
		return func() {}, ports.ControllerUnknown, nil
	}
	lease, err := gate.AcquireQueueSlot(ctx, target)
	if err != nil || lease == nil {
		slots[strings.ToLower(target)] = true
		if err != nil {
			return nil, ports.ControllerProbeUnavailable, err
		}
		return nil, ports.ControllerQueueOccupied, nil
	}
	return func() { _ = lease.Release() }, ports.ControllerCanAttempt, nil
}

func (slots queueSlots) attempted(sender ports.NoticeSender, target string) {
	if _, ok := sender.(queueSlotSender); ok {
		slots[strings.ToLower(target)] = true
	}
}
