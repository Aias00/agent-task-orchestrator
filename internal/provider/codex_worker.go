package provider

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"
)

const codexPackageManifest = "codex-package.json"

// codexWorkerComponent returns the fixed name of the first missing or invalid
// package item. An invalid manifest prevents validation of the other items.
// Other supported installations (including npm launchers) have no manifest.
func codexWorkerComponent(executable string) string {
	bin := filepath.Dir(executable)
	if filepath.Base(executable) != "codex" || filepath.Base(bin) != "bin" {
		return ""
	}
	root := filepath.Dir(bin)
	manifest := filepath.Join(root, codexPackageManifest)
	info, err := os.Lstat(manifest)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return codexPackageManifest
	}
	file, err := os.Open(manifest)
	if err != nil {
		return codexPackageManifest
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
	const (
		execServer = "codex-exec-server"
		resources  = "codex-resources"
		pathDir    = "codex-path"
	)
	decoder := json.NewDecoder(io.LimitReader(file, (64<<10)+1))
	if decoder.Decode(&metadata) != nil || decoder.Decode(new(any)) != io.EOF ||
		metadata.LayoutVersion != 1 || metadata.Variant != "codex" || metadata.Entrypoint != "bin/codex" ||
		metadata.ExecServer != "bin/"+execServer || metadata.ResourcesDir != resources || metadata.PathDir != pathDir {
		return codexPackageManifest
	}
	for _, name := range []string{"codex-code-mode-host", execServer} {
		path := filepath.Join(bin, name)
		if regularPath(path, true) != path {
			return name
		}
	}
	for _, name := range []string{resources, pathDir} {
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return name
		}
		dir, err := os.Open(path)
		if err != nil {
			return name
		}
		_, err = dir.Readdirnames(1)
		dir.Close()
		if err != nil {
			return name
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
