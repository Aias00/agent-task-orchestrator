package platform

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	activityProcessLimit = 512
	activityArgLimit     = 64 * 1024
)

type ObservedGoTest struct {
	Identity ports.ProcessIdentity
	Kind     ports.GoTestKind
}

// ObserveGoTests follows descendants of the retained child, including new
// process groups created by its shells. An unrelated member of the original
// group alone is insufficient proof.
func (p Inspector) ObserveGoTests(ctx context.Context, leader ports.ProcessIdentity, worktree string) (string, []ObservedGoTest, bool) {
	return p.observeGoTests(ctx, leader, worktree, nil)
}

// ObserveGoTestProcesses also follows the subprocesses of verified Go tests.
// Ownership follows the parent chain, even across process-group boundaries.
func (p Inspector) ObserveGoTestProcesses(ctx context.Context, leader ports.ProcessIdentity, worktree string) ([]ports.ProcessIdentity, bool) {
	var processes []ports.ProcessIdentity
	root, _, complete := p.observeGoTests(ctx, leader, worktree, &processes)
	if root == "" {
		return nil, false
	}
	return processes, complete
}

func (p Inspector) observeGoTests(ctx context.Context, leader ports.ProcessIdentity, worktree string, processes *[]ports.ProcessIdentity) (string, []ObservedGoTest, bool) {
	if !p.activityLeader(ctx, leader) || !filepath.IsAbs(worktree) {
		return "", nil, false
	}
	root, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return "", nil, false
	}
	rootInfo, err := os.Stat(root)
	if err != nil || !rootInfo.IsDir() {
		return "", nil, false
	}
	children, complete := activityChildren(ctx, leader.PID)
	type process struct {
		id        ports.ProcessIdentity
		parent    int
		underTest bool
	}
	witnesses := map[int]process{}
	bound := func(pid int) bool {
		for current := pid; current != leader.PID; {
			step := witnesses[current]
			after, err := p.Inspect(ctx, step.id)
			if err != nil || after.Disposition != ports.ProcessLive || after.ParentPID == nil || *after.ParentPID != step.parent {
				return false
			}
			current = step.parent
		}
		return true
	}
	pending := []int{leader.PID}
	var checks []ObservedGoTest
	for len(pending) > 0 {
		if ctx.Err() != nil || len(witnesses) >= activityProcessLimit || len(checks) >= ports.ActivityMaxChecks {
			complete = false
			break
		}
		pid := pending[0]
		pending = pending[1:]
		if _, seen := witnesses[pid]; seen {
			complete = false
			continue
		}
		info, err := readProcess(pid)
		if missing(err) || err == nil && info.zombie {
			continue
		}
		if err != nil {
			complete = false
			continue
		}
		id := info.identity(pid)
		if pid == leader.PID {
			if id != leader {
				return "", nil, false
			}
		} else if _, ok := witnesses[info.parent]; !ok {
			complete = false
			continue
		}
		underTest := pid != leader.PID && witnesses[info.parent].underTest
		witnesses[pid] = process{id, info.parent, underTest}
		if underTest {
			if bound(pid) {
				*processes = append(*processes, id)
				pending = append(pending, children[pid]...)
			} else {
				complete = false
			}
			continue
		}
		args, cwd, err := activityGoCommand(pid)
		if err != nil {
			// An opaque process can conceal a Go command. Omit its
			// descendants rather than risk counting a nested invocation.
			complete = false
			continue
		}
		if !isGoTest(args) {
			if len(pending)+len(children[pid])+len(witnesses) > activityProcessLimit {
				complete = false
				continue
			}
			pending = append(pending, children[pid]...)
			continue
		}
		// The Go toolchain shim, test binaries and subprocesses of this test
		// are all part of this one top-level invocation.
		inTree, atRoot := cwdInWorktree(rootInfo, cwd)
		if !inTree {
			complete = false
			continue
		}
		kind := goTestKind(args, atRoot)
		if kind == "" {
			continue
		}
		if bound(pid) {
			checks = append(checks, ObservedGoTest{Identity: id, Kind: kind})
			if processes != nil {
				if id != leader {
					*processes = append(*processes, id)
				}
				witnesses[pid] = process{id, info.parent, true}
				pending = append(pending, children[pid]...)
			}
		} else {
			complete = false
		}
	}
	if !p.activityLeader(ctx, leader) {
		return "", nil, false
	}
	checks = slices.DeleteFunc(checks, func(check ObservedGoTest) bool {
		current, err := p.Inspect(ctx, check.Identity)
		if err == nil && current.Disposition == ports.ProcessLive {
			return false
		}
		complete = false
		return true
	})
	return root, checks, complete
}

func cwdInWorktree(root os.FileInfo, cwd string) (inside, atRoot bool) {
	if !filepath.IsAbs(cwd) {
		return false, false
	}
	var previous os.FileInfo
	// On Linux cwd is a procfs link. Walking it by inode also binds a
	// checkout mounted at another path in the worker's mount namespace.
	for depth := range 32 {
		info, err := os.Stat(cwd)
		if err != nil || (previous != nil && os.SameFile(previous, info)) {
			return false, false
		}
		if os.SameFile(root, info) {
			return true, depth == 0
		}
		previous, cwd = info, cwd+"/.."
	}
	return false, false
}

func (p Inspector) activityLeader(ctx context.Context, leader ports.ProcessIdentity) bool {
	observed, err := p.Inspect(ctx, leader)
	return err == nil && observed.Disposition == ports.ProcessLive &&
		observed.GroupID != nil && *observed.GroupID == leader.PID
}

func insideWorktree(root, cwd string) bool {
	rel, err := filepath.Rel(root, cwd)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isGoTest(args []string) bool {
	_, ok := goTestArgs(args)
	return ok
}

func goTestArgs(argv []string) ([]string, bool) {
	if len(argv) < 2 {
		return nil, false
	}
	args := withoutGoChdir(argv[1:])
	if len(args) == 0 || args[0] != "test" {
		return nil, false
	}
	return withoutGoChdir(args[1:]), true
}

func withoutGoChdir(args []string) []string {
	if len(args) == 0 {
		return args
	}
	flag, _, assigned := strings.Cut(args[0], "=")
	if flag == "-C" || flag == "--C" {
		if assigned {
			return args[1:]
		}
		return args[min(2, len(args)):]
	}
	return args
}

// Only an unfiltered race invocation over the worktree-root package pattern
// supplies full-suite evidence. Unrecognized options preserve the test class
// without assuming its coverage.
func goTestKind(args []string, atRoot bool) ports.GoTestKind {
	args, ok := goTestArgs(args)
	if !ok {
		return ""
	}
	race, all, filtered := false, false, false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		flag, value, assigned := strings.Cut(arg, "=")
		flag = strings.TrimPrefix(flag, "-")
		flag = strings.TrimPrefix(flag, "-")
		flag = strings.TrimPrefix(flag, "test.")
		switch {
		case arg == "./...":
			all = true
		case arg == "--" || flag == "args":
			return ports.GoTestFocused
		case flag == "list" || flag == "c" && (!assigned || value == "true"):
			return ""
		case flag == "race" && strings.HasPrefix(arg, "-"):
			race = !assigned || value == "true"
		case slices.Contains([]string{"json", "v", "failfast", "cover", "vet"}, flag) && strings.HasPrefix(arg, "-"):
			// These options do not select Go packages or tests.
		case slices.Contains([]string{"count", "timeout", "p", "parallel", "gcflags", "ldflags", "mod", "shuffle"}, flag) && strings.HasPrefix(arg, "-"):
			if !assigned && i+1 < len(args) {
				i++
				value = args[i]
			}
			filtered = filtered || flag == "count" && value == "0"
		default:
			filtered = true
		}
	}
	if atRoot && race && all && !filtered {
		return ports.GoTestFullRace
	}
	return ports.GoTestFocused
}
