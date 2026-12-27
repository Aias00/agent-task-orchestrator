package provider

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

const (
	maxPathEntries    = 128
	maxVersionEntries = 512
	maxWorkerProbes   = ports.WorkerCandidateLimit
)

type executableCandidate struct {
	path, source string
}

type workerSelection struct {
	path, detail, rejected string
	missingCodexComponent  string
	installed              bool
	code                   ports.ErrorCode
}

func (a Adapter) executableOverride(kind ports.ProviderKind) (string, string) {
	if binary := a.Config.Executables[kind]; binary != "" {
		return binary, "Config.Executables"
	}
	for _, prefix := range []string{"ATO_", "CTASK_"} {
		key := prefix + strings.ToUpper(string(kind)) + "_BIN"
		if binary := platform.EnvValue(a.environment(), key); binary != "" {
			return binary, key
		}
	}
	return "", ""
}

func pathCandidates(path, name string) iter.Seq[string] {
	return func(yield func(string) bool) {
		index := 0
		for dir := range strings.SplitSeq(path, string(os.PathListSeparator)) {
			if index == maxPathEntries {
				return
			}
			index++
			if filepath.IsAbs(dir) && !yield(filepath.Join(dir, name)) {
				return
			}
		}
	}
}

func (a Adapter) executableCandidates(kind ports.ProviderKind, layouts bool) iter.Seq[executableCandidate] {
	return func(yield func(executableCandidate) bool) {
		env := a.environment()
		path := platform.EnvValue(env, "PATH")
		binary, source := a.executableOverride(kind)
		if layouts && a.Config.WorkerReleaseRoot != "" && (source == "" || slices.Contains(a.Config.WorkerAdoptPins, kind)) {
			if managed := activeWorkerExecutable(a.Config.WorkerReleaseRoot, kind, a.Config.verifyPendingWorker); managed != "" {
				yield(executableCandidate{managed, "managed CLI directory"})
				return
			}
		}
		if source != "" {
			if strings.ContainsRune(binary, filepath.Separator) {
				yield(executableCandidate{binary, source})
			} else {
				// A bare pin retains first executable PATH match semantics.
				for candidate := range pathCandidates(path, binary) {
					if regularPath(candidate, true) != "" {
						yield(executableCandidate{candidate, source})
						return
					}
				}
			}
			return
		}
		name := string(kind)
		if kind == ports.ProviderCursor {
			name = "cursor-agent"
		}
		for candidate := range pathCandidates(path, name) {
			if !yield(executableCandidate{candidate, "PATH"}) {
				return
			}
		}
		home := platform.EnvValue(env, "HOME")
		managed := a.Config.ManagedBin
		if managed == "" && filepath.IsAbs(home) {
			managed = filepath.Join(home, ".local/share/ctask-agent-clis/node_modules/.bin")
		}
		if filepath.IsAbs(managed) && !yield(executableCandidate{filepath.Join(managed, name), "managed CLI directory"}) {
			return
		}
		if !layouts || runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			return
		}
		if filepath.IsAbs(home) && !yield(executableCandidate{filepath.Join(home, ".local/bin", name), "user bin"}) {
			return
		}
		if kind == ports.ProviderCodex && filepath.IsAbs(home) {
			root := filepath.Join(home, ".codex/packages/standalone")
			if !yield(executableCandidate{filepath.Join(root, "current/bin/codex"), "Codex standalone current"}) {
				return
			}
		}
		if filepath.IsAbs(home) {
			for _, candidate := range installedVersions(home, kind) {
				if !yield(candidate) {
					return
				}
			}
		}
		if kind != ports.ProviderCursor && kind != ports.ProviderClaude {
			prefix := platform.EnvValue(env, "NPM_CONFIG_PREFIX")
			if prefix == "" {
				prefix = platform.EnvValue(env, "npm_config_prefix")
			}
			if filepath.IsAbs(prefix) && !yield(executableCandidate{filepath.Join(prefix, "bin", name), "npm prefix"}) {
				return
			}
			if filepath.IsAbs(home) {
				yield(executableCandidate{filepath.Join(home, ".npm-global/bin", name), "user npm bin"})
			}
		}
	}
}

// ResolveExecutable preserves filesystem-only lookup for reviewer and controller callers.
func (a Adapter) ResolveExecutable(kind ports.ProviderKind) string {
	for candidate := range a.executableCandidates(kind, false) {
		if path := regularPath(candidate.path, true); path != "" {
			return path
		}
	}
	return ""
}

func (a Adapter) selectWorker(ctx context.Context, kind ports.ProviderKind, transport ports.WorkerTransport, probe bool) workerSelection {
	return a.selectWorkerDiagnostic(ctx, kind, transport, probe, nil)
}

func (a Adapter) selectWorkerDiagnostic(ctx context.Context, kind ports.ProviderKind, transport ports.WorkerTransport, probe bool, diagnostic *ports.WorkerDiagnostic) workerSelection {
	_, override := a.executableOverride(kind)
	if diagnostic != nil {
		diagnostic.Pinned = override != ""
		diagnostic.Selection, diagnostic.SelectionReason = "unavailable", "executable_unavailable"
	}
	setting := "ATO_" + strings.ToUpper(string(kind)) + "_BIN"
	correction := " Correct PATH or set " + setting + "."
	if override != "" {
		correction = " Correct or remove the explicit " + override + " override."
		if override != setting {
			correction += " After removing it, set " + setting + " to pin the worker executable."
		}
	}
	result := workerSelection{code: noExecutable, detail: "Worker executable is unavailable." + correction}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	seen := map[string]bool{}
	var rejections []string
	for candidate := range a.executableCandidates(kind, true) {
		if ctx.Err() != nil {
			break
		}
		if len(seen) == maxWorkerProbes {
			if diagnostic != nil {
				diagnostic.SelectionReason, diagnostic.CandidatesTruncated = "probe_budget", true
			}
			break
		}
		path, pathErr := resolveRegularPath(candidate.path, true)
		if path == "" {
			if override != "" || errors.Is(pathErr, os.ErrPermission) {
				reason := "executable_unavailable"
				if errors.Is(pathErr, os.ErrPermission) {
					reason = "access_denied"
				}
				a.recordWorkerCandidate(diagnostic, candidate.source, "", "unavailable", reason)
			}
			continue
		}
		if seen[path] {
			continue
		}
		seen[path] = true
		code, detail, reason := ok, "", "preflight_not_checked"
		var component string
		if kind == ports.ProviderCodex {
			component = codexWorkerComponent(path)
			if component != "" {
				code, detail, reason = noExecutable, "missing or invalid standalone Codex worker component "+component, "standalone_component"
			}
		}
		if code == ok && probe {
			code, detail, reason = a.workerPreflight(ctx, path, kind, transport)
		}
		if code == ok && ctx.Err() == nil {
			state := "eligible"
			if probe {
				state = "selected"
			}
			a.recordWorkerCandidate(diagnostic, candidate.source, path, state, reason)
			detail := "Selected from " + candidate.source + "."
			if len(rejections) != 0 {
				detail += " Skipped " + strings.Join(rejections, ", ") + "."
			}
			return workerSelection{path: path, installed: true, code: ok, detail: detail}
		}
		if code == ok {
			code, detail, reason = ports.ErrProviderProbeTimeout, "discovery timed out", "probe_timeout"
		}
		a.recordWorkerCandidate(diagnostic, candidate.source, path, "rejected", reason)
		if !result.installed {
			result.code = code
			if component != codexPackageManifest {
				result.missingCodexComponent = component
			}
			if reason != "identity_mismatch" {
				result.rejected = path
			}
		}
		result.installed = true
		if len(rejections) < 4 {
			rejections = append(rejections, candidate.source+" ("+detail+")")
		}
		if code == ports.ErrCleanupBlocked || code == ports.ErrStopped {
			result.code = code
			break
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && !result.installed {
		result.code, result.detail = ports.ErrProviderProbeTimeout, "Worker discovery timed out."+correction
	}
	if diagnostic != nil && ctx.Err() != nil {
		diagnostic.SelectionReason = "probe_stopped"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			diagnostic.SelectionReason = "probe_timeout"
		}
	}
	if diagnostic != nil && diagnostic.Pinned && len(diagnostic.Candidates) == 0 {
		a.recordWorkerCandidate(diagnostic, override, "", "unavailable", "executable_unavailable")
	}
	if len(rejections) != 0 {
		result.detail = "Rejected worker candidates: " + strings.Join(rejections, ", ") + "." + correction
	}
	return result
}

var (
	semverPattern        = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	cursorVersionPattern = regexp.MustCompile(`^([0-9]{4})\.([0-9]{1,2})\.([0-9]{1,2})-[0-9a-fA-F]+$`)
)

func installedVersions(home string, kind ports.ProviderKind) []executableCandidate {
	var root, executable, source string
	pattern := semverPattern
	switch kind {
	case ports.ProviderCursor:
		root, executable, source = ".local/share/cursor-agent/versions", "cursor-agent", "Cursor versions"
		pattern = cursorVersionPattern
	case ports.ProviderClaude:
		root, source = ".local/share/claude/versions", "Claude versions"
	case ports.ProviderCodex:
		root, executable, source = ".codex/packages/standalone/releases", "bin/codex", "Codex standalone releases"
	default:
		return nil
	}
	dir := filepath.Join(home, root)
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	f := os.NewFile(uintptr(fd), dir)
	defer f.Close()
	names, err := f.Readdirnames(maxVersionEntries + 1)
	// Skip oversized directories rather than choosing from filesystem iteration order.
	if len(names) > maxVersionEntries || err != nil && len(names) == 0 {
		return nil
	}
	type version struct {
		name  string
		parts []string
	}
	versions := make([]version, 0, len(names))
	for _, name := range names {
		label := name
		if kind == ports.ProviderCodex {
			label = codexReleaseVersion(label)
		}
		if parts := pattern.FindStringSubmatch(label); parts != nil {
			versions = append(versions, version{name, parts[1:]})
		}
	}
	slices.SortFunc(versions, func(a, b version) int {
		for i := range 3 {
			if order := compareNumber(b.parts[i], a.parts[i]); order != 0 {
				return order
			}
		}
		if len(a.parts) == 4 {
			if order := comparePrerelease(b.parts[3], a.parts[3]); order != 0 {
				return order
			}
		}
		return cmp.Compare(a.name, b.name)
	})
	out := make([]executableCandidate, 0, len(versions))
	for _, version := range versions {
		out = append(out, executableCandidate{filepath.Join(dir, version.name, executable), source})
	}
	return out
}

func codexReleaseVersion(name string) string {
	arch := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH]
	for _, suffix := range []string{"-apple-darwin", "-unknown-linux-gnu", "-unknown-linux-musl"} {
		if prefix, found := strings.CutSuffix(name, suffix); found {
			host := "linux"
			if suffix == "-apple-darwin" {
				host = "darwin"
			}
			if runtime.GOOS != host || arch == "" || !strings.HasSuffix(prefix, "-"+arch) {
				return ""
			}
			return strings.TrimSuffix(prefix, "-"+arch)
		}
	}
	return name
}

func compareNumber(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if order := cmp.Compare(len(a), len(b)); order != 0 {
		return order
	}
	return cmp.Compare(a, b)
}

func comparePrerelease(a, b string) int {
	if a == "" || b == "" {
		return cmp.Compare(b, a)
	}
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	return slices.CompareFunc(left, right, func(a, b string) int {
		numeric := func(s string) bool { return strings.Trim(s, "0123456789") == "" }
		switch {
		case numeric(a) && numeric(b):
			return compareNumber(a, b)
		case numeric(a):
			return -1
		case numeric(b):
			return 1
		default:
			return cmp.Compare(a, b)
		}
	})
}
