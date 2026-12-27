package platform

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// StopObservedProcesses targets exact recorded identities. It never signals
// an entire group, since members of a detached group can have different owners.
func (p Inspector) StopObservedProcesses(ctx context.Context, ids []ports.ProcessIdentity) []ports.ProcessDisposition {
	states := make([]ports.ProcessDisposition, len(ids))
	observe := func() bool {
		settled := true
		for i, id := range ids {
			switch states[i] {
			case ports.ProcessAbsent, ports.ProcessExited, ports.ProcessOther:
				continue
			}
			o, err := p.Inspect(ctx, id)
			states[i] = o.Disposition
			if err != nil {
				states[i] = ports.ProcessUnknown
			}
			settled = settled && states[i] != ports.ProcessLive && states[i] != ports.ProcessUnknown
		}
		return settled
	}
	for _, signal := range []unix.Signal{unix.SIGTERM, unix.SIGKILL} {
		if observe() {
			break
		}
		for i, id := range ids {
			if ctx.Err() == nil && states[i] == ports.ProcessLive && id.PID > 1 && id.PID != unix.Getpid() {
				// The kernel-bound signal rechecks the birth identity. Inspect
				// again below even when a signal reports success or failure.
				_ = signalExact(id, 0, signal)
			}
		}
		until := time.Now().Add(350 * time.Millisecond)
		for !observe() && time.Now().Before(until) {
			if pause(ctx, 30*time.Millisecond) != nil {
				break
			}
		}
	}
	return states
}
