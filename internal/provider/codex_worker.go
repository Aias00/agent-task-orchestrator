package provider

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"
)

// A standalone Codex distribution declares its package layout beside bin/.
// Other supported installations (including npm launchers) have no such file.
func codexWorkerComponent(executable string) string {
	bin := filepath.Dir(executable)
	if filepath.Base(executable) != "codex" || filepath.Base(bin) != "bin" {
		return ""
	}
	root := filepath.Dir(bin)
	manifest := filepath.Join(root, "codex-package.json")
	info, err := os.Lstat(manifest)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return manifest
	}
	file, err := os.Open(manifest)
	if err != nil {
		return manifest
	}
	defer file.Close()
	var metadata struct {
		LayoutVersion int
		Variant       string
		Entrypoint    string
		ExecServer    string
		ResourcesDir  string
		PathDir       string
	}
	decoder := json.NewDecoder(io.LimitReader(file, (64<<10)+1))
	if decoder.Decode(&metadata) != nil || decoder.Decode(new(any)) != io.EOF ||
		metadata.LayoutVersion != 1 || metadata.Variant != "codex" || metadata.Entrypoint != "bin/codex" ||
		metadata.ExecServer != "bin/codex-exec-server" || metadata.ResourcesDir != "codex-resources" || metadata.PathDir != "codex-path" {
		return manifest
	}
	for _, name := range []string{"bin/codex-code-mode-host", metadata.ExecServer} {
		path := filepath.Join(root, name)
		if regularPath(path, true) != path {
			return path
		}
	}
	for _, name := range []string{metadata.ResourcesDir, metadata.PathDir} {
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return path
		}
		dir, err := os.Open(path)
		if err != nil {
			return path
		}
		_, err = dir.Readdirnames(1)
		dir.Close()
		if err != nil {
			return path
		}
	}
	return ""
}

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
