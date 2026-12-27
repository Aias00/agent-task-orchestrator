package platform

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// StopOwnedGroupEvidence shares the cleanup algorithm's observations, including
// reuse seen after the caller's initial identity check.
func (p Inspector) StopOwnedGroupEvidence(ctx context.Context, group ports.ProcessGroup, grace time.Duration) (ports.ProcessDisposition, ports.ProcessDisposition, error) {
	reused := false
	state, err := p.stopGroup(ctx, group, grace, false, &reused)
	if reused {
		return state, ports.ProcessOther, err
	}
	return state, state, err
}
