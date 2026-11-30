package provider

import (
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/pelletier/go-toml/v2"
)

func (a Adapter) codexFlags(grant platform.SocketGrant) []string {
	configured := a.Config.CodexConfiguredMCP
	if configured == nil && len(a.Config.CodexDisabledMCP) != 0 && a.Config.CodexHome != "" {
		configured = codexMCPNames(filepath.Join(a.Config.CodexHome, "config.toml"))
	}
	return append(platform.CodexMCPArgs(a.Config.CodexDisabledMCP, configured), grant.Args...)
}

func codexMCPNames(path string) map[string]bool {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	// Decode only server names. Parse diagnostics can contain configuration values.
	var cfg struct {
		Servers map[string]struct{} `toml:"mcp_servers"`
	}
	if toml.NewDecoder(f).Decode(&cfg) != nil {
		return nil
	}
	names := make(map[string]bool, len(cfg.Servers))
	for name := range cfg.Servers {
		names[name] = true
	}
	return names
}
