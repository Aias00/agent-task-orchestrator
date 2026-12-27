package platform

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

func exposeTemp(mounts map[string]string, path string) string {
	if PathWithin(path, "/tmp") || PathWithin(path, "/run") {
		target := mountRoot + "/host" + path
		mounts[path] = target
		return target
	}
	return path
}

func linuxHostNetwork(networkAllowed bool) (string, error) {
	if networkAllowed {
		return "", nil
	}
	id, err := os.Readlink("/proc/self/ns/net")
	if err != nil || id == "" {
		return "", sandboxFailure("host network namespace identity is unavailable")
	}
	return id, nil
}

func linuxProbeArgs(work, run, home, self, outside, hostNetwork string, req ports.SandboxRequest) ([]string, error) {
	mounts := make(map[string]string)
	gate := exposeTemp(mounts, self)
	preview := req.Role == ports.ProcessPreview
	probeFile := outside
	if preview {
		if gate == self && !PathWithin(self, "/usr") {
			mounts[self] = self
		}
		probeFile = mountRoot + "/probe-readonly"
		readonly := filepath.Join(filepath.Dir(outside), "readonly")
		if err := os.WriteFile(readonly, []byte("probe"), 0600); err != nil {
			return nil, err
		}
		mounts[readonly] = probeFile
	}
	args, err := linuxPrefix(linuxSandboxMounts{
		work: work, run: run, home: home, gate: gate, mode: req.Policy.Mode,
		hostNetwork: hostNetwork, readonly: mounts, protectEnvironment: req.Provider == ports.ProviderDSH, preview: preview,
	})
	if err != nil {
		return nil, err
	}
	args = append(args, gate, sandboxProbe, mountWorktree, mountRuntime, probeFile, string(req.Policy.Mode), "deny-links")
	if preview {
		args = append(args, outside)
	}
	return args, nil
}

type linuxSandboxMounts struct {
	work, run, home, gate string
	mode                  ports.SandboxMode
	hostNetwork           string
	native                []nativeMount
	readonly              map[string]string
	gitPointer            string
	claude                bool
	protectEnvironment    bool
	preview               bool
	writableRoots         []string
}

func linuxPrefix(m linuxSandboxMounts) ([]string, error) {
	args := []string{bubblewrap, "--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-ipc", "--die-with-parent", "--cap-drop", "ALL"}
	if m.hostNetwork != "" {
		args = append(args, "--unshare-net")
	}
	if m.preview {
		for _, system := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc/ld.so.cache", "/etc/localtime"} {
			if _, err := os.Stat(system); err == nil {
				args = append(args, "--ro-bind", system, system)
			}
		}
	} else {
		args = append(args, "--ro-bind", "/", "/")
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/run", "--tmpfs", "/tmp")
	for _, path := range sortedPaths(m.readonly) {
		covered := false
		for parent := filepath.Dir(path); parent != "/"; parent = filepath.Dir(parent) {
			if target, ok := m.readonly[parent]; ok && PathWithin(m.readonly[path], target) {
				covered = true
				break
			}
		}
		if !covered {
			args = append(args, "--ro-bind", path, m.readonly[path])
		}
	}
	if resolver, err := filepath.EvalSymlinks("/etc/resolv.conf"); !m.preview && err == nil && PathWithin(resolver, "/run") {
		args = append(args, "--ro-bind", resolver, resolver)
	}
	if m.claude {
		args = append(args, "--perms", "0777", "--tmpfs", mountHome)
		paths, err := os.ReadDir(m.home)
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			name := path.Name()
			if name == ".claude" || name == ".claude.json" {
				continue
			}
			args = append(args, "--symlink", filepath.Join(m.home, name), filepath.Join(mountHome, name))
		}
		old := filepath.Join(m.home, ".claude.json")
		if st, err := os.Lstat(old); err == nil && st.Mode().IsRegular() {
			args = append(args, "--ro-bind", old, mountRoot+"/claude-config")
		}
	} else {
		args = append(args, "--ro-bind", m.home, mountHome)
	}
	binding := "--ro-bind"
	if m.mode == ports.SandboxWorkspaceWrite {
		binding = "--bind"
	}
	args = append(args, binding, m.work, mountWorktree, "--bind", m.run, mountRuntime)
	for _, mount := range m.native {
		args = append(args, "--bind", mount.source, mount.target)
	}
	for i, root := range m.writableRoots {
		args = append(args, "--bind", root, linuxWritableRoot(i))
	}
	if m.gitPointer != "" {
		args = append(args, "--ro-bind", m.gitPointer, mountWorktree+"/.git")
	}
	if m.preview {
		args = append(args, "--remount-ro", "/")
	}
	args = append(args, "--remount-ro", "/run", "--chdir", mountWorktree, "--", apparmor, "-p", profileName, "--", m.gate,
		sandboxGate, profileName, mountWorktree, mountRuntime, string(m.mode))
	return append(args, m.hostNetwork, strconv.FormatBool(m.protectEnvironment)), nil
}

func linuxWritableRoot(index int) string { return mountRoot + "/writable/" + strconv.Itoa(index) }

func prepareLinux(req ports.SandboxRequest, cmd ports.ExecRequest, work, run, home string, metadata []string, relative bool, native []nativeMount) (ports.ExecRequest, error) {
	scratch := run
	var err error
	if req.Role != ports.ProcessPreview {
		scratch, err = os.MkdirTemp(run, "sandbox-data-")
		if err != nil {
			return cmd, err
		}
	}
	prepared := false
	defer func() {
		if !prepared && scratch != run {
			os.RemoveAll(scratch)
		}
	}()
	if err = os.MkdirAll(filepath.Join(scratch, "tmp"), 0700); err != nil {
		return cmd, err
	}
	dsh := req.Provider == ports.ProviderDSH
	if req.Role == ports.ProcessPreview {
		home = filepath.Join(scratch, "home")
		if err = os.Mkdir(home, 0700); err != nil {
			return cmd, err
		}
	}
	if dsh {
		home = filepath.Join(scratch, "home")
		for _, path := range []string{home, filepath.Join(scratch, "dsh")} {
			if err = os.Mkdir(path, 0700); err != nil {
				return cmd, err
			}
		}
	}
	writable := []string{scratch}
	if req.Policy.Mode == ports.SandboxWorkspaceWrite {
		writable = append(writable, work)
	}
	binds := make([]nativeMount, 0, len(native))
	for _, mount := range native {
		if mount.target == mountHome+"/.claude.json" {
			continue
		}
		if err = os.MkdirAll(mount.source, 0700); err != nil {
			return cmd, err
		}
		if err = ownedDirectory(mount.source); err != nil {
			return cmd, err
		}
		writable = append(writable, mount.source)
		binds = append(binds, mount)
	}
	// AppArmor grants worker writes beneath these mount points. The host
	// sources stay read-only at their original paths in the guest.
	for i, root := range req.Policy.WritableRoots {
		target := linuxWritableRoot(i)
		writable = append(writable, root)
		cmd.Env = setEnv(cmd.Env, "ATO_WRITABLE_ROOT_"+strconv.Itoa(i), target)
	}
	if err = writableSources(writable); err != nil {
		return cmd, err
	}
	mounts := map[string]string{}
	self, err := sandboxExecutable()
	if err != nil {
		return cmd, err
	}
	gate := exposeTemp(mounts, self)
	if req.Role == ports.ProcessPreview && gate == self && !PathWithin(self, "/usr") {
		mounts[self] = self
	}
	command := append([]string(nil), cmd.Argv...)
	command[0], err = filepath.EvalSymlinks(command[0])
	if err != nil {
		return cmd, err
	}
	if req.Role == ports.ProcessPreview && PathWithin(command[0], work) {
		rel, err := filepath.Rel(work, command[0])
		if err != nil {
			return cmd, err
		}
		command[0] = filepath.Join(mountWorktree, rel)
	} else {
		if req.Role == ports.ProcessWorker && req.WorkerReleaseDir != "" {
			pack, err := filepath.EvalSymlinks(req.WorkerReleaseDir)
			if err != nil || filepath.Dir(command[0]) != filepath.Join(pack, "bin") {
				return cmd, sandboxFailure("managed Worker package does not contain its entrypoint")
			}
			target := exposeTemp(mounts, pack)
			command[0] = filepath.Join(target, "bin", filepath.Base(command[0]))
		} else {
			command[0] = exposeTemp(mounts, command[0])
		}
		if req.Role == ports.ProcessPreview && !PathWithin(command[0], "/usr") && !PathWithin(command[0], "/bin") &&
			!PathWithin(command[0], mountRoot) {
			mounts[command[0]] = command[0]
		}
	}
	if dsh {
		if len(command) < 2 {
			return cmd, sandboxFailure("DSH package entry is required")
		}
		command[1], err = filepath.EvalSymlinks(command[1])
		if err != nil {
			return cmd, err
		}
		command[1] = exposeTemp(mounts, command[1])
		patch := argument(command, "--patch", 2)
		if patch < 0 {
			return cmd, sandboxFailure("DSH private overlay is required")
		}
		path, err := filepath.EvalSymlinks(command[patch])
		if err != nil {
			return cmd, err
		}
		mounts[path] = mountRoot + "/dsh-worker.yml"
		command[patch] = mounts[path]
	}
	flag, start := "", 1
	if req.Provider == ports.ProviderAGY {
		flag, start = "--json-schema", 3
	}
	if req.Provider == ports.ProviderPi {
		flag = "--extension"
	}
	if flag != "" {
		if index := argument(command, flag, start); index >= 0 {
			path, err := filepath.EvalSymlinks(command[index])
			if err != nil {
				return cmd, err
			}
			command[index] = exposeTemp(mounts, path)
		}
	}
	pointer := ""
	if len(metadata) > 0 && metadata[0] != filepath.Join(work, ".git") {
		for i := len(metadata) - 1; i >= 0; i-- {
			exposeTemp(mounts, metadata[i])
		}
		target := metadata[0]
		if mapped := mounts[target]; mapped != "" {
			target = mapped
			relative = true
		}
		if relative {
			pointer = filepath.Join(scratch, "git-pointer")
			if err = os.WriteFile(pointer, []byte("gitdir: "+target+"\n"), 0600); err != nil {
				return cmd, err
			}
		}
	}
	translate := func(value string) string {
		if !filepath.IsAbs(value) {
			return value
		}
		for _, pair := range [][2]string{{req.Worktree, mountWorktree}, {work, mountWorktree}, {req.RuntimeDir, mountRuntime}, {run, mountRuntime}} {
			if pair[0] != "" && PathWithin(value, pair[0]) {
				rel, _ := filepath.Rel(pair[0], value)
				return filepath.Join(pair[1], rel)
			}
		}
		return value
	}
	// A provider's pre-existing session files are in its native mount. Runtime
	// paths map only to the per-invocation runtime, never to the state directory.
	switch req.Provider {
	case ports.ProviderCursor:
		if i := argument(command, "--workspace", 1); i >= 0 {
			command[i] = translate(command[i])
		}
	case ports.ProviderPi:
		if i := argument(command, "--session", 1); i >= 0 {
			command[i] = translate(command[i])
		}
	}
	cmd.Env = setEnv(cmd.Env, "HOME", mountHome)
	cmd.Env = setEnv(cmd.Env, "PWD", mountWorktree)
	for _, key := range []string{"TMPDIR", "CLAUDE_CODE_TMPDIR", "CTASK_AGENT_REPO", "JITI_CACHE", "ATO_PREVIEW_OUTPUT"} {
		if key == "ATO_PREVIEW_OUTPUT" && req.Role != ports.ProcessPreview {
			continue
		}
		if value := EnvValue(cmd.Env, key); value != "" {
			mapped := translate(value)
			if PathWithin(mapped, mountRuntime) && mapped != mountRuntime {
				rel, _ := filepath.Rel(mountRuntime, mapped)
				if err = os.MkdirAll(filepath.Join(scratch, rel), 0700); err != nil {
					return cmd, err
				}
			}
			cmd.Env = setEnv(cmd.Env, key, mapped)
		}
	}
	if req.Provider == ports.ProviderPi {
		cmd.Env = setEnv(cmd.Env, "PI_CODING_AGENT_DIR", mountPi)
	}
	if dsh {
		cmd.Env = setEnv(cmd.Env, "HOME", mountRuntime+"/home")
		cmd.Env = setEnv(cmd.Env, "DSH_HOME", mountRuntime+"/dsh")
	}
	hostNetwork, err := linuxHostNetwork(networkAllowed(req.Policy))
	if err != nil {
		return cmd, err
	}
	prefix, err := linuxPrefix(linuxSandboxMounts{
		work: work, run: scratch, home: home, gate: gate, mode: req.Policy.Mode, hostNetwork: hostNetwork,
		native: binds, readonly: mounts, gitPointer: pointer, claude: req.Provider == ports.ProviderClaude,
		protectEnvironment: dsh, preview: req.Role == ports.ProcessPreview, writableRoots: req.Policy.WritableRoots,
	})
	if err != nil {
		return cmd, err
	}
	cmd.Argv = append(prefix, command...)
	prepared = true
	return cmd, nil
}

func writableSources(roots []string) error {
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	if err = checkWritableMounts(string(raw), roots); err != nil {
		return err
	}
	for _, root := range roots {
		err = filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			var st unix.Stat_t
			if err = unix.Lstat(path, &st); err != nil {
				return err
			}
			kind := st.Mode & unix.S_IFMT
			if kind == unix.S_IFSOCK || kind != unix.S_IFDIR && st.Nlink > 1 {
				return sandboxFailure("sandbox writable source contains a socket or linked inode")
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func checkWritableMounts(mountinfo string, roots []string) error {
	for _, line := range strings.Split(strings.TrimSpace(mountinfo), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			return sandboxFailure("mount table is unreadable")
		}
		mount := unescapeMount(fields[4])
		for _, root := range roots {
			if mount != root && PathWithin(mount, root) {
				return sandboxFailure("sandbox writable source contains a nested mount")
			}
		}
	}
	return nil
}

func unescapeMount(value string) string {
	var path strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+3 < len(value) {
			if n, err := strconv.ParseUint(value[i+1:i+4], 8, 8); err == nil {
				path.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		path.WriteByte(value[i])
	}
	return path.String()
}

func verifyLinuxGate(args []string) error {
	if len(args) < 7 {
		return errors.New("missing arguments")
	}
	raw, err := os.ReadFile("/proc/self/attr/apparmor/current")
	if err != nil || strings.TrimSpace(string(raw)) != args[0]+" (enforce)" || args[0] != profileName {
		return errors.New("expected enforcing AppArmor profile")
	}
	if args[1] != mountWorktree || args[2] != mountRuntime {
		return errors.New("unexpected ATO mount paths")
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	mounts := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		f := strings.Fields(line)
		if len(f) < 6 {
			return errors.New("bad mount record")
		}
		mounts[unescapeMount(f[4])] = f[5]
	}
	has := func(path, option string) bool { return strings.Contains(","+mounts[path]+",", ","+option+",") }
	workMode := "ro"
	if args[3] == string(ports.SandboxWorkspaceWrite) {
		workMode = "rw"
	} else if args[3] != string(ports.SandboxReadOnly) {
		return errors.New("invalid mount mode")
	}
	if !has("/", "ro") || !has("/run", "ro") || !has("/tmp", "rw") || !has(args[2], "rw") || !has(args[1], workMode) {
		return errors.New("unexpected sandbox mount permissions")
	}
	if args[4] != "" {
		net, err := os.Readlink("/proc/self/ns/net")
		if err != nil || net == args[4] {
			return errors.New("network namespace isolation is unavailable")
		}
	}
	if args[5] == "true" {
		f, err := os.Open("/proc/self/environ")
		if err == nil {
			f.Close()
			return errors.New("process environment is readable inside the sandbox")
		}
		if !errors.Is(err, os.ErrPermission) {
			return err
		}
	}
	config, err := ReadRegularFile(mountRoot+"/claude-config", 16<<20)
	if err == nil {
		return os.WriteFile(mountHome+"/.claude.json", config, 0600)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot initialize Claude home: %w", err)
	}
	return nil
}
