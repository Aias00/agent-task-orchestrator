package platform

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

// AppArmorProfiles contains the v1 profiles for the operator's Linux setup.
// Loading profiles requires host administration and is outside Prepare.
//
//go:embed apparmor/ato-agent-v1 apparmor/ato-bwrap-v1
var AppArmorProfiles embed.FS

const (
	seatbelt      = "/usr/bin/sandbox-exec"
	bubblewrap    = "/usr/bin/bwrap"
	apparmor      = "/usr/bin/aa-exec"
	profileName   = "ato-agent-v1"
	mountRoot     = "/run/ato"
	mountWorktree = mountRoot + "/workspace"
	mountRuntime  = mountRoot + "/runtime"
	mountHome     = mountRoot + "/home"
	mountPi       = mountRoot + "/pi"
)

var sensitiveComponents = []string{".git", ".codex", ".cursor", ".ato", ".pi", ".aws", ".ssh", ".claude", ".gemini", ".mcp.json", ".env", ".env.*", ".envrc"}

type Sandboxes struct {
	Exec      ports.Exec
	Home      string
	ATOState  string
	CodexHome string
	PiState   string
}

var _ ports.Sandbox = Sandboxes{}

func outerBackend() string {
	switch runtime.GOOS {
	case "darwin":
		return "seatbelt"
	case "linux":
		return "bubblewrap-apparmor"
	default:
		return "none"
	}
}

func outerSupported(req ports.SandboxRequest) bool {
	switch req.Role {
	case ports.ProcessPreview:
		return req.Provider == "" && req.Policy.Mode == ports.SandboxWorkspaceWrite && !networkAllowed(req.Policy)
	case ports.ProcessWorker:
		if req.Policy.Mode != ports.SandboxReadOnly && req.Policy.Mode != ports.SandboxWorkspaceWrite {
			return false
		}
		switch req.Provider {
		case ports.ProviderClaude, ports.ProviderCursor, ports.ProviderPi, ports.ProviderDSH:
			return true
		}
	case ports.ProcessReviewer:
		return req.Policy.Mode == ports.SandboxReadOnly && (req.Provider == ports.ProviderClaude || req.Provider == ports.ProviderAGY)
	}
	return false
}

func networkAllowed(policy ports.SandboxPolicy) bool {
	return policy.NetworkAccess == nil || *policy.NetworkAccess
}

func sandboxFailure(message string) error {
	return &ports.APIError{Code: ports.ErrUnsupportedCapability, Message: message}
}

func (s Sandboxes) Diagnose(ctx context.Context, req ports.SandboxRequest) (ports.CapabilityDiagnostic, error) {
	backend := outerBackend()
	supported := backend != "none" && outerSupported(req) && (len(req.Policy.WritableRoots) == 0 || req.Role == ports.ProcessWorker && req.Policy.Mode == ports.SandboxWorkspaceWrite)
	path := seatbelt
	installed := executableFile(seatbelt)
	if backend == "bubblewrap-apparmor" {
		path = bubblewrap
		installed = executableFile(bubblewrap) && executableFile(apparmor)
	}
	if backend == "none" {
		path = ""
		installed = false
	}
	now := time.Now().UTC()
	available := false
	out := ports.CapabilityDiagnostic{
		Declaration: ports.CapabilityDeclaration{Name: "outer_sandbox", Provider: req.Provider, Role: req.Role, Protocol: backend, Supported: supported},
		Installed:   &installed, Available: &available, At: &now,
	}
	if path != "" {
		out.Path = &path
	}
	setFailure := func(detail string) (ports.CapabilityDiagnostic, error) {
		reason := ports.ErrUnsupportedCapability
		out.Reason, out.Detail = &reason, detail
		return out, nil
	}
	if !supported {
		return setFailure("outer sandbox policy is unsupported")
	}
	if !installed {
		return setFailure("required sandbox executables are unavailable")
	}
	if s.Exec == nil {
		return setFailure("sandbox probe executor is unavailable")
	}
	base := "/var/tmp"
	if backend == "seatbelt" {
		base = "/tmp"
	}
	probe, err := os.MkdirTemp(base, "ato-sandbox-")
	if err != nil {
		return setFailure("cannot create sandbox probe directory")
	}
	defer os.RemoveAll(probe)
	probe, err = filepath.EvalSymlinks(probe)
	if err != nil {
		return setFailure("cannot resolve sandbox probe directory")
	}
	work, run, home := filepath.Join(probe, "workspace"), filepath.Join(probe, "runtime"), filepath.Join(probe, "home")
	for _, dir := range []string{work, run, home} {
		if err = os.Mkdir(dir, 0700); err != nil {
			return setFailure("cannot create sandbox probe directories")
		}
	}
	outside := filepath.Join(probe, "external")
	if err = os.WriteFile(outside, nil, 0600); err != nil {
		return setFailure("cannot create sandbox probe file")
	}
	self, err := sandboxExecutable()
	if err != nil {
		return setFailure("cannot locate sandbox probe executable")
	}
	mode, network := req.Policy.Mode, networkAllowed(req.Policy)
	args := []string{self, sandboxProbe, work, run, outside, string(mode), "paths"}
	if backend == "seatbelt" {
		args = append([]string{seatbelt, "-p", seatbeltRules(work, run, mode, nil, network)}, args...)
	} else {
		hostNetwork, err := linuxHostNetwork(network)
		if err != nil {
			return setFailure("cannot prepare Linux sandbox probe")
		}
		args, err = linuxProbeArgs(work, run, home, self, outside, hostNetwork, req)
		if err != nil {
			return setFailure("cannot prepare Linux sandbox probe")
		}
		home = mountHome
	}
	probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	result, err := s.Exec.Run(probeCtx, ports.ExecRequest{Role: ports.ProcessProbe, Argv: args, Directory: work,
		Env: []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + home}, NewSession: true, MaxOutputBytes: 8192}, ports.ExecHooks{})
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if err != nil || result.Code != OK || strings.TrimSpace(string(result.Stdout)) != "ato-sandbox-probe-ok" {
		return setFailure(backend + " enforcement probe failed")
	}
	available = true
	return out, nil
}

func (s Sandboxes) Prepare(ctx context.Context, req ports.SandboxRequest, cmd ports.ExecRequest) (ports.SandboxedExec, error) {
	if cmd.Role != req.Role || len(cmd.Argv) == 0 {
		return ports.SandboxedExec{}, sandboxFailure("sandbox request does not bind the executable role")
	}
	if !filepath.IsAbs(req.RuntimeDir) || filepath.Clean(req.RuntimeDir) != req.RuntimeDir {
		return ports.SandboxedExec{}, sandboxFailure("sandbox runtime path must be absolute and normalized")
	}
	report, err := s.Diagnose(ctx, req)
	out := ports.SandboxedExec{Report: report}
	if err != nil {
		return out, err
	}
	if report.Available == nil || !*report.Available {
		return out, sandboxFailure(report.Detail)
	}
	work, err := filepath.EvalSymlinks(req.Worktree)
	if err != nil || !filepath.IsAbs(work) {
		return out, sandboxFailure("cannot resolve sandbox worktree")
	}
	workInfo, err := os.Stat(work)
	if err != nil || !workInfo.IsDir() {
		return out, sandboxFailure("sandbox worktree is unavailable")
	}
	if err = os.MkdirAll(req.RuntimeDir, 0700); err != nil {
		return out, err
	}
	run, err := filepath.EvalSymlinks(req.RuntimeDir)
	if err != nil || !filepath.IsAbs(run) {
		return out, sandboxFailure("cannot resolve sandbox runtime")
	}
	if err = ownedDirectory(run); err != nil {
		return out, err
	}
	home := s.Home
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return out, err
		}
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil || !filepath.IsAbs(home) {
		return out, sandboxFailure("cannot resolve provider home")
	}
	metadata, relative, err := gitMetadata(work)
	if err != nil {
		return out, err
	}
	if overlap(work, run) {
		return out, sandboxFailure("runtime directory overlaps the worktree")
	}
	for _, path := range metadata {
		if overlap(run, path) || overlap(work, path) && path != filepath.Join(work, ".git") {
			return out, sandboxFailure("sandbox directory overlaps Git metadata")
		}
	}
	atoState := s.ATOState
	if atoState == "" {
		atoHome := os.Getenv("ATO_HOME")
		if atoHome == "" {
			atoHome = filepath.Join(home, ".local", "share", "ato")
		}
		atoState = filepath.Join(atoHome, "v2")
	}
	codexHome := s.CodexHome
	if codexHome == "" {
		codexHome = os.Getenv("CODEX_HOME")
		if codexHome == "" {
			codexHome = filepath.Join(home, ".codex")
		}
	}
	for _, root := range []*string{&atoState, &codexHome} {
		absolute, err := filepath.Abs(*root)
		if err != nil {
			return out, err
		}
		*root, err = resolvedFuture(absolute)
		if err != nil {
			return out, err
		}
	}
	protected := append([]string{work, run, atoState, codexHome}, metadata...)
	native, err := s.nativePaths(req, home, protected)
	if err != nil {
		return out, err
	}
	for _, root := range req.Policy.WritableRoots {
		if err := validateNative(root, home, "", protected); err != nil {
			return out, err
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			return out, sandboxFailure("additional writable root is unavailable")
		}
	}
	cmd.Argv = append([]string(nil), cmd.Argv...)
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	} else {
		cmd.Env = append([]string(nil), cmd.Env...)
	}
	cmd.Argv[0], err = executable(cmd.Argv[0], work, cmd.Env)
	if err != nil {
		return out, err
	}
	cmd.Directory, cmd.NewSession = work, true
	if runtime.GOOS == "linux" {
		if req.Role == ports.ProcessPreview {
			metadata, relative = nil, false
		}
		out.Exec, err = prepareLinux(req, cmd, work, run, home, metadata, relative, native)
		return out, err
	}
	if req.Provider == ports.ProviderClaude {
		tmp := filepath.Join("/private/tmp", "claude-"+strconv.Itoa(os.Getuid()))
		if err = os.Mkdir(tmp, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return out, err
		}
		if err = ownedDirectory(tmp); err != nil {
			return out, err
		}
		if err = validateNative(tmp, home, ".claude", protected); err != nil {
			return out, err
		}
		native = append(native, nativeMount{tmp, tmp})
	}
	roots := make([]string, 0, len(native))
	for _, path := range native {
		roots = append(roots, path.source)
	}
	policy := seatbeltRules(work, run, req.Policy.Mode, roots, networkAllowed(req.Policy), req.Policy.WritableRoots...)
	if req.Role == ports.ProcessPreview {
		policy += previewReadRules(work, run, cmd.Argv[0])
	}
	if req.Provider == ports.ProviderDSH {
		restriction, err := dshReadRules(cmd, work, run, home, req.Policy.WritableRoots...)
		if err != nil {
			return out, err
		}
		policy += restriction
	}
	profile, err := os.CreateTemp(run, "sandbox-*.sb")
	if err != nil {
		return out, err
	}
	_, writeErr := profile.WriteString(policy)
	if err = errors.Join(writeErr, profile.Close()); err != nil {
		os.Remove(profile.Name())
		return out, err
	}
	name := profile.Name()
	cmd.Argv = append([]string{seatbelt, "-f", name}, cmd.Argv...)
	out.Exec, out.Profile = cmd, &name
	return out, nil
}

// Run pairs an outer sandbox with its isolated process and removes the
// per-invocation wrapper data once the process group is witnessed exited.
func (s Sandboxes) Run(ctx context.Context, req ports.SandboxRequest, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	prepared, err := s.Prepare(ctx, req, cmd)
	if err != nil {
		return ports.ProcessResult{Code: ports.ErrUnsupportedCapability}, err
	}
	return s.runPrepared(ctx, req, prepared, hooks)
}

func (s Sandboxes) runPrepared(ctx context.Context, req ports.SandboxRequest, prepared ports.SandboxedExec, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	result, err := s.Exec.Run(ctx, prepared.Exec, hooks)
	if result.Cleanup == ports.ProcessExited || result.Cleanup == ports.ProcessAbsent {
		err = errors.Join(err, cleanupSandbox(req, prepared))
	}
	if SandboxSetupFailure(result) {
		result.Code = ports.ErrUnsupportedCapability
		return result, errors.Join(err, sandboxFailure("required outer sandbox could not be established"))
	}
	return result, err
}

func cleanupSandbox(req ports.SandboxRequest, prepared ports.SandboxedExec) error {
	if prepared.Profile != nil {
		return os.Remove(*prepared.Profile)
	}
	root, err := filepath.EvalSymlinks(req.RuntimeDir)
	if err != nil {
		return err
	}
	args := prepared.Exec.Argv
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--" {
			break
		}
		if args[i] == "--bind" && args[i+2] == mountRuntime {
			dir := args[i+1]
			if req.Role == ports.ProcessPreview && dir == root {
				return nil
			}
			if filepath.Dir(dir) != root || !strings.HasPrefix(filepath.Base(dir), "sandbox-data-") {
				return sandboxFailure("sandbox scratch directory is outside the run")
			}
			return os.RemoveAll(dir)
		}
	}
	return sandboxFailure("sandbox scratch directory was not found")
}

type nativeMount struct{ source, target string }

func (s Sandboxes) nativePaths(req ports.SandboxRequest, home string, protected []string) ([]nativeMount, error) {
	var mounts []nativeMount
	var exempt string
	switch req.Provider {
	case ports.ProviderClaude:
		exempt = ".claude"
		mounts = []nativeMount{{filepath.Join(home, ".claude"), mountHome + "/.claude"}, {filepath.Join(home, ".claude.json"), mountHome + "/.claude.json"}}
	case ports.ProviderCursor:
		exempt = ".cursor"
		mounts = []nativeMount{{filepath.Join(home, ".cursor"), mountHome + "/.cursor"}}
	case ports.ProviderPi:
		exempt = ".pi"
		source := s.PiState
		if source == "" {
			source = os.Getenv("PI_CODING_AGENT_DIR")
		}
		if source == "" {
			source = filepath.Join(home, ".pi", "agent")
		}
		mounts = []nativeMount{{source, mountPi}}
	case ports.ProviderAGY:
		exempt = ".gemini"
		if len(req.NativeWritable) > 0 {
			mounts = []nativeMount{{filepath.Join(home, ".gemini", "antigravity-cli"), mountHome + "/.gemini/antigravity-cli"}}
		}
	}
	for _, extra := range req.NativeWritable {
		allowed := false
		for _, mount := range mounts {
			if extra == mount.source {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, sandboxFailure("provider state path is outside its allowed layout")
		}
	}
	for _, mount := range mounts {
		if err := validateNative(mount.source, home, exempt, protected); err != nil {
			return nil, err
		}
	}
	return mounts, nil
}

func within(path, root string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
func overlap(first, second string) bool { return within(first, second) || within(second, first) }

func resolvedFuture(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return real, err
	}
	if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return "", sandboxFailure("dangling or unreadable provider state path")
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	real, err = resolvedFuture(parent)
	return filepath.Join(real, filepath.Base(path)), err
}

func sensitive(name string) bool {
	name = strings.ToLower(name)
	if strings.HasPrefix(name, ".env.") {
		return true
	}
	for _, reserved := range sensitiveComponents {
		if name == reserved {
			return true
		}
	}
	return false
}

func validateNative(path, home, exempt string, protected []string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return sandboxFailure("provider state path must be absolute and canonical")
	}
	real, err := resolvedFuture(path)
	if err != nil || real != path || within(home, path) {
		return sandboxFailure("provider state path aliases a protected host location")
	}
	for _, part := range strings.Split(path, "/") {
		if sensitive(part) && strings.ToLower(part) != exempt {
			return sandboxFailure("provider state path descends through a sensitive location")
		}
	}
	for _, prefix := range []string{"/run", "/proc", "/sys", "/dev"} {
		if within(path, prefix) {
			return sandboxFailure("provider state path is on a protected host mount")
		}
	}
	for _, root := range protected {
		if root != "" && overlap(path, root) {
			return sandboxFailure("provider state path overlaps protected data")
		}
	}
	var st unix.Stat_t
	err = unix.Lstat(path, &st)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil || int(st.Uid) != os.Getuid() {
		return sandboxFailure("provider state path is not owned by the ATO user")
	}
	return nil
}

func ownedDirectory(path string) error {
	return ownedDirectoryBy(path, os.Getuid())
}

func ownedDirectoryBy(path string, uid int) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != uid {
		return sandboxFailure("sandbox directory is not a real directory owned by ATO")
	}
	return nil
}

func gitMetadata(work string) ([]string, bool, error) {
	marker := filepath.Join(work, ".git")
	fi, err := os.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return []string{marker}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if fi.IsDir() {
		return []string{marker}, false, nil
	}
	if !fi.Mode().IsRegular() {
		return nil, false, sandboxFailure("Git metadata is not a regular worktree marker")
	}
	data, err := smallFile(marker, 64<<10)
	if err != nil {
		return nil, false, err
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok || target == "" || strings.ContainsAny(target, "\n\x00") {
		return nil, false, sandboxFailure("invalid linked-worktree Git marker")
	}
	relative := !filepath.IsAbs(target)
	if relative {
		target = filepath.Join(work, target)
	}
	target, err = filepath.EvalSymlinks(target)
	if err != nil {
		return nil, false, err
	}
	paths := []string{target}
	common, err := smallFile(filepath.Join(target, "commondir"), 64<<10)
	if err == nil {
		path := strings.TrimSpace(string(common))
		if path == "" || strings.ContainsAny(path, "\n\x00") {
			return nil, false, sandboxFailure("invalid Git common directory")
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(target, path)
		}
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return nil, false, err
		}
		paths = append(paths, path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	return paths, relative, nil
}

func smallFile(path string, limit int64) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	return readSmall(file, limit)
}

func seatbeltRules(work, run string, mode ports.SandboxMode, native []string, network bool, writableRoots ...string) string {
	rules := []string{"(version 1)", "(allow default)", "(deny file-write*)",
		fmt.Sprintf(`(allow file-write* (literal "/dev/null") (subpath %s))`, quote(run))}
	for _, path := range native {
		rules = append(rules, "(allow file-write* (subpath "+quote(path)+"))")
	}
	if mode == ports.SandboxReadOnly {
		rules = append(rules, "(deny file-write* (subpath "+quote(work)+"))")
	} else {
		rules = append(rules, seatbeltWritableRoot(work))
		for _, root := range writableRoots {
			rules = append(rules, seatbeltWritableRoot(root))
		}
	}
	if !network {
		rules = append(rules, "(deny network*)")
	}
	return strings.Join(rules, "\n") + "\n"
}

func seatbeltWritableRoot(root string) string {
	names := make([]string, 0, len(sensitiveComponents))
	conditions := []string{"(subpath " + quote(root) + ")"}
	for _, name := range sensitiveComponents {
		conditions = append(conditions, "(require-not (subpath "+quote(filepath.Join(root, name))+"))")
		literal := ere(strings.TrimSuffix(name, "*"))
		if strings.HasSuffix(name, "*") {
			literal += "[^/]*"
		}
		names = append(names, literal)
	}
	pattern := "^" + ere(root) + "/([^/]+/)*(" + strings.Join(names, "|") + ")(/|$)"
	conditions = append(conditions, "(require-not (regex "+quote(pattern)+"))")
	return "(allow file-write* (require-all " + strings.Join(conditions, " ") + "))\n"
}

// Preview commands have no provider home or repository metadata grants.
func previewReadRules(work, run, program string) string {
	rules := []string{"(deny file-read-data)", `(allow file-read-data (literal "/dev/null") (literal "/dev/urandom") (literal "/dev/random"))`}
	for _, path := range []string{"/usr/bin", "/usr/lib", "/usr/share", "/bin", "/System", "/Library/Apple/System", work, run} {
		rules = append(rules, "(allow file-read-data (subpath "+quote(path)+"))")
	}
	rules = append(rules, "(allow file-read-data (literal "+quote(program)+"))",
		"(deny file-read-data (subpath "+quote(filepath.Join(work, ".git"))+"))")
	return strings.Join(rules, "\n") + "\n"
}

func quote(path string) string { return strconv.Quote(path) }

func ere(s string) string {
	var out strings.Builder
	for _, r := range s {
		switch {
		case 'a' <= r && r <= 'z':
			fmt.Fprintf(&out, "[%c%c]", r, r-'a'+'A')
		case 'A' <= r && r <= 'Z':
			fmt.Fprintf(&out, "[%c%c]", r-'A'+'a', r)
		default:
			if strings.ContainsRune(`.^$*+?{}[]\|()`, r) {
				out.WriteByte('\\')
			}
			out.WriteRune(r)
		}
	}
	return out.String()
}

func dshReadRules(cmd ports.ExecRequest, work, run, home string, roots ...string) (string, error) {
	if len(cmd.Argv) < 2 {
		return "", sandboxFailure("DSH package entry is required")
	}
	entry, err := filepath.EvalSymlinks(cmd.Argv[1])
	if err != nil {
		return "", err
	}
	pkg := filepath.Dir(entry)
	for {
		if fi, err := os.Stat(filepath.Join(pkg, "package.json")); err == nil && fi.Mode().IsRegular() {
			break
		}
		if parent := filepath.Dir(pkg); parent != pkg {
			pkg = parent
			continue
		}
		return "", sandboxFailure("DSH package root is unavailable")
	}
	patch := argument(cmd.Argv, "--patch", 2)
	if patch < 0 {
		return "", sandboxFailure("DSH private overlay is required")
	}
	deny := []string{}
	for _, path := range []string{home, "/Users", "/Volumes", "/private/tmp", "/private/var/tmp", "/private/var/folders"} {
		deny = append(deny, "(subpath "+quote(path)+")")
	}
	allow := []string{}
	for _, path := range append([]string{work, run, pkg}, roots...) {
		allow = append(allow, "(subpath "+quote(path)+")")
	}
	for _, path := range []string{cmd.Argv[0], cmd.Argv[patch], envValue(cmd.Env, "NODE_EXTRA_CA_CERTS")} {
		if path == "" {
			continue
		}
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		allow = append(allow, "(literal "+quote(path)+")")
	}
	return "(deny file-read-data " + strings.Join(deny, " ") + ")\n(allow file-read-data " + strings.Join(allow, " ") + ")\n", nil
}

func argument(args []string, flag string, start int) int {
	for i := start; i+1 < len(args); i++ {
		if args[i] == flag {
			return i + 1
		}
	}
	return -1
}

func sortedPaths(paths map[string]string) []string {
	keys := make([]string, 0, len(paths))
	for key := range paths {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
