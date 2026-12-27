package platform

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// FullRaceCommands reads the verified worker's process group. It returns
// only a count of top-level full race invocations.
func (p Inspector) FullRaceCommands(ctx context.Context, leader ports.ProcessIdentity) *int {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	live := func(id ports.ProcessIdentity) bool {
		o, err := p.Inspect(ctx, id)
		return err == nil && o.Disposition == ports.ProcessLive && o.GroupID != nil && *o.GroupID == leader.PID
	}
	if !live(leader) {
		return nil
	}
	members, err := p.Members(ctx, leader.PID)
	if err != nil || len(members) > 256 {
		return nil
	}
	count := 0
	for _, member := range members {
		if ctx.Err() != nil {
			return nil
		}
		argv, _, err := activityGoCommand(member.PID)
		if err != nil {
			// A member that already exited contributes no current activity.
			if live(member) {
				return nil
			}
			continue
		}
		if isFullRace(argv) && live(member) {
			count++
		}
	}
	if !live(leader) {
		return nil
	}
	return &count
}

func isFullRace(argv []string) bool {
	args, changesDir, ok := goTestCommand(argv)
	return ok && classifyGoTest(args, !changesDir) == ports.GoTestFullRace
}
