package platform

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

var mcpName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// CodexMCPArgs disables only transports that exist in the parsed Codex config.
// The caller must supply the native configuration's actual server names.
func CodexMCPArgs(disabled []string, configured map[string]bool) []string {
	var args []string
	for _, name := range disabled {
		if mcpName.MatchString(name) && configured[name] {
			args = append(args, "-c", "mcp_servers."+name+".enabled=false")
		}
	}
	return args
}

type SocketGrant struct {
	Args       []string
	TempDir    string
	privateDir *os.File
}

// CodexWorkerSockets implements the opt-in macOS local binding proxy. A nil
// setting selects the default. An explicitly configured empty list still opts in.
func CodexWorkerSockets(worktree, run string, policy ports.SandboxPolicy, dirs []string) (SocketGrant, error) {
	grant := SocketGrant{TempDir: filepath.Join(run, "tmp")}
	if runtime.GOOS != "darwin" || policy.Mode != ports.SandboxWorkspaceWrite || (policy.NetworkAccess != nil && *policy.NetworkAccess) || dirs == nil {
		return grant, nil
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
			return grant, nil
		}
	}
	tmp, err := os.MkdirTemp("/private/tmp", "ato-w-")
	if err != nil {
		return grant, err
	}
	dir, err := os.Open(tmp)
	if err != nil {
		os.Remove(tmp)
		return grant, err
	}
	ok := false
	defer func() {
		if !ok {
			dir.Close()
			os.Remove(tmp)
		}
	}()
	roots := map[string]bool{}
	for _, path := range append([]string{tmp, worktree}, dirs...) {
		path, err = resolvedFuture(path)
		if err != nil {
			return grant, err
		}
		roots[path] = true
	}
	keys := make([]string, 0, len(roots))
	for name := range roots {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	for i, path := range keys {
		keys[i] = quote(path) + ` = "allow"`
	}
	// Loopback connections go directly through the Seatbelt local-binding
	// grant. Deny every nonempty destination at the HTTP/SOCKS proxy, even
	// if lower-priority Codex configuration allows external domains.
	domainPolicy := ""
	if policy.NetworkAccess != nil && !*policy.NetworkAccess {
		domainPolicy = `domains={"?*"="deny"},`
	}
	proxy := `features.network_proxy={enabled=true,allow_local_binding=true,allow_upstream_proxy=false,proxy_url="http://127.0.0.1:0",socks_url="socks5://127.0.0.1:0",` + domainPolicy + `unix_sockets={` + strings.Join(keys, ", ") + "}}"
	grant = SocketGrant{Args: []string{"--strict-config", "-c", proxy, "-c", "sandbox_workspace_write.network_access=true",
		"-c", "shell_environment_policy.set.GOTMPDIR=" + quote(tmp), "-c", "shell_environment_policy.set.GOCACHE=" + quote(filepath.Join(tmp, "go-build"))},
		TempDir: tmp, privateDir: dir}
	ok = true
	return grant, nil
}

// Close releases the pinned directory handle. If a worker might still be
// running, its temporary files must remain available to that process.
func (g SocketGrant) Close(removeTemp bool) error {
	if g.privateDir == nil {
		return nil
	}
	defer g.privateDir.Close()
	if !removeTemp {
		return nil
	}
	original, err := g.privateDir.Stat()
	if err != nil {
		return err
	}
	// A worker may already have removed its empty directory. The open
	// descriptor distinguishes that from an original moved to another path.
	if original.Sys().(*syscall.Stat_t).Nlink == 0 {
		return nil
	}
	current, err := os.Lstat(g.TempDir)
	if err != nil || !os.SameFile(original, current) {
		return errors.New("worker temporary directory identity changed")
	}
	if err := emptyWorkerDir(g.privateDir, uint64(original.Sys().(*syscall.Stat_t).Dev)); err != nil {
		return err
	}
	current, err = os.Lstat(g.TempDir)
	if err != nil || !os.SameFile(original, current) {
		return errors.New("worker temporary directory identity changed")
	}
	return unix.Rmdir(g.TempDir)
}

// Go module caches contain non-empty 0555 directories. Change only directory
// permissions, using open descriptors so links can never redirect a chmod.
func emptyWorkerDir(dir *os.File, device uint64) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if uint64(info.Sys().(*syscall.Stat_t).Dev) != device {
		return errors.New("worker temporary directory crosses a filesystem boundary")
	}
	if mode := info.Mode().Perm(); mode&0700 != 0700 {
		if err := dir.Chmod(mode | 0700); err != nil {
			return err
		}
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	parent := int(dir.Fd())
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() {
			if err := unix.Unlinkat(parent, name, 0); err != nil {
				return err
			}
			continue
		}
		fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		child := os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name))
		err = emptyWorkerDir(child, device)
		child.Close()
		if err != nil {
			return err
		}
		if err := unix.Unlinkat(parent, name, unix.AT_REMOVEDIR); err != nil {
			return err
		}
	}
	return nil
}
