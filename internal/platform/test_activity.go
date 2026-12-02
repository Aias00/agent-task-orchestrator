package platform

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// FullRaceCommands reads the verified worker's process group. It returns
// only a count of top-level full race invocations.
func (p Inspector) FullRaceCommands(ctx context.Context, leader ports.ProcessIdentity) *int {
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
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
		argv, err := processArguments(member.PID)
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
	if len(argv) < 4 || filepath.Base(argv[0]) != "go" || argv[1] != "test" {
		return false
	}
	args := argv[2:]
	if end := slices.Index(args, "-args"); end >= 0 {
		args = args[:end]
	}
	race := false
	full := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "./..." {
			full = true
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		flag, value, assigned := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		switch flag {
		case "race":
			race = !assigned || value == "true"
		case "run", "skip", "short", "list", "test.run", "test.skip", "test.short", "test.list":
			// These can select a subset of tests even across all packages.
			return false
		case "C", "asmflags", "buildmode", "compiler", "covermode", "coverpkg", "coverprofile", "cpu", "count",
			"exec", "gcflags", "ldflags", "mod", "modfile", "o", "overlay", "p", "parallel", "pkgdir", "shuffle",
			"tags", "timeout", "toolexec", "vet", "bench", "benchtime", "blockprofile", "blockprofilerate",
			"cpuprofile", "memprofile", "memprofilerate", "mutexprofile", "mutexprofilefraction", "outputdir", "trace":
			if !assigned {
				i++
			}
		}
	}
	return race && full
}
