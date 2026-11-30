package platform

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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
	Args    []string
	TempDir string
	private bool
}

// CodexWorkerSockets implements the opt-in macOS local binding proxy. A nil
// setting selects the default. An explicitly configured empty list still opts in.
func CodexWorkerSockets(worktree, run string, policy ports.SandboxPolicy, dirs []string) (SocketGrant, error) {
	grant := SocketGrant{TempDir: filepath.Join(run, "tmp")}
	if runtime.GOOS != "darwin" || policy.Mode != ports.SandboxWorkspaceWrite || policy.NetworkAccess != nil || dirs == nil {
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
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(tmp)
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
	proxy := `features.network_proxy={enabled=true,allow_local_binding=true,allow_upstream_proxy=false,proxy_url="http://127.0.0.1:0",socks_url="socks5://127.0.0.1:0",unix_sockets={` + strings.Join(keys, ", ") + "}}"
	grant = SocketGrant{Args: []string{"--strict-config", "-c", proxy, "-c", "sandbox_workspace_write.network_access=true",
		"-c", "shell_environment_policy.set.GOTMPDIR=" + quote(tmp), "-c", "shell_environment_policy.set.GOCACHE=" + quote(filepath.Join(tmp, "go-build"))},
		TempDir: tmp, private: true}
	ok = true
	return grant, nil
}

func (g SocketGrant) Close() error {
	if !g.private {
		return nil
	}
	return os.RemoveAll(g.TempDir)
}
