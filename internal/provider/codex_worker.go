package provider

import (
	"os"

	"github.com/pelletier/go-toml/v2"
)

func codexMCPNames(path string) map[string]bool {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return map[string]bool{}
	}
	if err != nil || !info.Mode().IsRegular() {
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
