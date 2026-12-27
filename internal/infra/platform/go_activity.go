package platform

import (
	"context"
	"debug/buildinfo"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const activityProcessLimit = 512

type ObservedGoTest struct {
	Identity ports.ProcessIdentity
	Kind     ports.GoTestKind
}

// ObserveGoTests follows descendants of the retained child, including new
// process groups created by its shells. An unrelated member of the original
// group alone is insufficient proof.
func (p Inspector) ObserveGoTests(ctx context.Context, leader ports.ProcessIdentity, worktree string) (string, []ObservedGoTest, bool) {
	root, checks, gaps := p.observeGoTests(ctx, leader, worktree, nil)
	return root, checks, len(gaps) == 0
}

// ObserveGoTestProcesses also follows the subprocesses of verified Go tests.
// Ownership follows the parent chain, even across process-group boundaries.
func (p Inspector) ObserveGoTestProcesses(ctx context.Context, leader ports.ProcessIdentity, worktree string) ([]ports.ProcessIdentity, []string) {
	if reason := p.activityLeader(ctx, leader); reason != "" {
		return nil, []string{reason}
	}
	args, err := processArguments(leader.PID)
	if err != nil {
		return nil, []string{"leader_command_metadata_unavailable"}
	}
	if len(args) > 1 && args[1] == execGate {
		return nil, []string{ports.DescendantLaunchGatePending}
	}
	var processes []ports.ProcessIdentity
	root, _, gaps := p.observeGoTests(ctx, leader, worktree, &processes)
	if root == "" {
		return nil, gaps
	}
	return processes, gaps
}

func (p Inspector) observeGoTests(ctx context.Context, leader ports.ProcessIdentity, worktree string, processes *[]ports.ProcessIdentity) (string, []ObservedGoTest, []string) {
	if reason := p.activityLeader(ctx, leader); reason != "" {
		return "", nil, []string{reason}
	}
	if !filepath.IsAbs(worktree) {
		return "", nil, []string{"worktree_unverified"}
	}
	root, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return "", nil, []string{"worktree_unverified"}
	}
	rootInfo, err := os.Stat(root)
	if err != nil || !rootInfo.IsDir() {
		return "", nil, []string{"worktree_unverified"}
	}
	children, complete := activityChildren(ctx, leader.PID)
	var gaps []string
	gap := func(reason string) {
		if ctx.Err() != nil {
			reason = "sample_deadline"
		}
		if !slices.Contains(gaps, reason) {
			gaps = append(gaps, reason)
		}
	}
	if !complete {
		gap("process_topology_incomplete")
	}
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
		return p.activityLeader(ctx, leader) == ""
	}
	pending := []int{leader.PID}
	var checks []ObservedGoTest
	for len(pending) > 0 {
		if ctx.Err() != nil || len(witnesses) >= activityProcessLimit || len(checks) >= ports.ActivityMaxChecks {
			gap("sample_limit")
			break
		}
		pid := pending[0]
		pending = pending[1:]
		if _, seen := witnesses[pid]; seen {
			gap("process_topology_changed")
			continue
		}
		info, err := readProcess(pid)
		if missing(err) || err == nil && info.zombie {
			if len(children[pid]) > 0 {
				gap("process_topology_changed")
			}
			continue
		}
		if err != nil {
			gap("process_identity_unavailable")
			continue
		}
		id := info.identity(pid)
		if pid == leader.PID {
			if id != leader {
				gap("leader_identity_changed")
				return "", nil, gaps
			}
		} else if _, ok := witnesses[info.parent]; !ok {
			gap("process_topology_changed")
			continue
		}
		underTest := pid != leader.PID && witnesses[info.parent].underTest
		witnesses[pid] = process{id, info.parent, underTest}
		if underTest {
			if bound(pid) {
				*processes = append(*processes, id)
				pending = append(pending, children[pid]...)
			} else {
				gap("process_topology_changed")
			}
			continue
		}
		args, cwd, err := activityGoCommand(pid)
		if err != nil {
			// An opaque process can conceal a Go command. Omit its
			// descendants rather than risk counting a nested invocation.
			gap("command_metadata_unavailable")
			continue
		}
		if !isGoTest(args) {
			if len(pending)+len(children[pid])+len(witnesses) > activityProcessLimit {
				gap("sample_limit")
				continue
			}
			pending = append(pending, children[pid]...)
			continue
		}
		// The Go toolchain shim, test binaries and subprocesses of this test
		// are all part of this one top-level invocation.
		inTree, atRoot := cwdInWorktree(rootInfo, cwd)
		if !inTree {
			gap("go_test_worktree_unverified")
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
			gap("process_topology_changed")
		}
	}
	if reason := p.activityLeader(ctx, leader); reason != "" {
		gap(reason)
		// Each returned identity has already been checked against its whole
		// ancestry. A later leader exit cannot erase these positive witnesses.
		return root, nil, gaps
	}
	checks = slices.DeleteFunc(checks, func(check ObservedGoTest) bool {
		current, err := p.Inspect(ctx, check.Identity)
		if err == nil && current.Disposition == ports.ProcessLive {
			return false
		}
		gap("go_test_identity_changed")
		return true
	})
	return root, checks, gaps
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

func (p Inspector) activityLeader(ctx context.Context, leader ports.ProcessIdentity) string {
	observed, err := p.Inspect(ctx, leader)
	switch {
	case ctx.Err() != nil:
		return "sample_deadline"
	case err != nil:
		return "leader_identity_unavailable"
	case observed.Disposition == ports.ProcessAbsent || observed.Disposition == ports.ProcessExited:
		return "leader_exited_during_sample"
	case observed.Disposition != ports.ProcessLive || observed.GroupID == nil || *observed.GroupID != leader.PID:
		return "leader_identity_changed"
	}
	return ""
}

func insideWorktree(root, cwd string) bool {
	rel, err := filepath.Rel(root, cwd)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isGoTest(args []string) bool {
	_, _, ok := goTestCommand(args)
	return ok
}

func isGoToolchain(path string) (bool, error) {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return false, ErrProcessUnknown
	}
	return info.Path == "cmd/go", nil
}

func goTestArgs(argv []string) ([]string, bool) {
	args, _, ok := goTestCommand(argv)
	return args, ok
}

func goTestCommand(argv []string) (args []string, changesDir, ok bool) {
	if len(argv) < 2 {
		return nil, false, false
	}
	args, beforeTest := splitGoChdir(argv[1:])
	if len(args) == 0 || args[0] != "test" {
		return nil, false, false
	}
	args, afterTest := splitGoChdir(args[1:])
	return args, beforeTest || afterTest, true
}

func splitGoChdir(args []string) (rest []string, changesDir bool) {
	if len(args) == 0 {
		return args, false
	}
	flag, dir, assigned := strings.Cut(args[0], "=")
	if flag != "-C" && flag != "--C" {
		return args, false
	}
	rest = args[1:]
	if !assigned && len(rest) > 0 {
		dir, rest = rest[0], rest[1:]
	}
	return rest, strings.TrimRight(dir, "/") != "."
}

// Only an unfiltered race invocation over the worktree-root package pattern
// supplies full-suite evidence. Unrecognized options preserve the test class
// without assuming its coverage.
func goTestKind(argv []string, atRoot bool) ports.GoTestKind {
	args, ok := goTestArgs(argv)
	if !ok {
		return ""
	}
	return classifyGoTest(args, atRoot)
}

func classifyGoTest(args []string, atRoot bool) ports.GoTestKind {
	filtered := false
	race, all, dryRun := false, false, false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "./..." {
			all = true
			continue
		}
		if arg == "--" {
			return ports.GoTestFocused
		}
		name, isFlag := strings.CutPrefix(arg, "-")
		if !isFlag {
			filtered = true
			continue
		}
		flag, value, assigned := strings.Cut(strings.TrimPrefix(name, "-"), "=")
		switch flag {
		case "args":
			return ports.GoTestFocused
		case "list", "test.list":
			return ""
		case "short", "test.short":
			filtered = true
		case "race", "n", "c", "a", "asan", "buildvcs", "cover", "json", "linkshared", "modcacherw", "msan", "trimpath", "work", "x",
			"artifacts", "test.artifacts", "benchmem", "test.benchmem", "failfast", "test.failfast",
			"fullpath", "test.fullpath", "v", "test.v":
			enabled := true
			switch {
			case !assigned:
			case flag == "buildvcs" && (value == "auto" || value == ""):
			case (flag == "v" || flag == "test.v") && value == "test2json":
			default:
				var err error
				enabled, err = strconv.ParseBool(value)
				if err != nil {
					filtered = true
					continue
				}
			}
			switch flag {
			case "race":
				race = enabled
			case "n":
				dryRun = enabled
			case "c":
				if enabled {
					return ""
				}
				filtered = true
			}
		case "asmflags", "buildmode", "compiler", "covermode", "coverpkg", "exec", "gccgoflags", "gcflags",
			"installsuffix", "ldflags", "mod", "modfile", "o", "overlay", "p", "pgo", "pkgdir", "tags", "toolexec", "vet",
			"benchtime", "test.benchtime", "blockprofile", "test.blockprofile", "blockprofilerate", "test.blockprofilerate",
			"count", "test.count", "coverprofile", "test.coverprofile", "cpu", "test.cpu", "cpuprofile", "test.cpuprofile",
			"fuzztime", "test.fuzztime", "fuzzminimizetime", "test.fuzzminimizetime", "memprofile", "test.memprofile",
			"memprofilerate", "test.memprofilerate", "mutexprofile", "test.mutexprofile", "mutexprofilefraction", "test.mutexprofilefraction",
			"outputdir", "test.outputdir", "parallel", "test.parallel", "shuffle", "test.shuffle", "timeout", "test.timeout", "trace", "test.trace",
			"bench", "test.bench", "fuzz", "test.fuzz", "run", "test.run", "skip", "test.skip":
			if !assigned {
				if i+1 == len(args) {
					return ports.GoTestFocused
				}
				i++
				value = args[i]
			}
			switch strings.TrimPrefix(flag, "test.") {
			case "run", "skip", "bench", "fuzz":
				filtered = true
			case "count":
				count, err := strconv.ParseInt(value, 0, strconv.IntSize)
				filtered = filtered || err != nil || count <= 0
			}
		default:
			filtered = true
		}
	}
	if atRoot && race && all && !filtered && !dryRun {
		return ports.GoTestFullRace
	}
	return ports.GoTestFocused
}
