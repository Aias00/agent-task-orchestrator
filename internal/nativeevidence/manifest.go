// Package nativeevidence verifies operator artifacts produced by check_codex_mcp.py.
package nativeevidence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const baseline = "a6cd1ec9eaedd11a88c73464976b4e8f6465c843"

var sessionTransports = map[string]string{
	"stdio-submit": "stdio", "stdio-final": "stdio",
	"http-replay": "http", "http-lifecycle": "http",
}

type clientIdentity struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

type session struct {
	Name      string   `json:"name"`
	Transport string   `json:"transport"`
	Expected  []string `json:"expected"`
	Started   float64  `json:"started"`
}

type manifest struct {
	Baseline        string            `json:"baseline"`
	Source          map[string]string `json:"source"`
	Client          clientIdentity    `json:"client"`
	Artifacts       map[string]string `json:"artifacts"`
	Sessions        []session         `json:"sessions"`
	Failure         string            `json:"failure"`
	CleanupFailure  string            `json:"cleanup_failure"`
	RealTaskID      string            `json:"real_task_id"`
	SyntheticTaskID string            `json:"synthetic_task_id"`
}

// Verify reads a completed campaign and checks its source and local client
// fingerprints. The only client invocation is a bounded local --version.
func Verify(ctx context.Context, sourceRoot, evidenceDir string) error {
	dir, err := filepath.Abs(evidenceDir)
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	doc, err := readJSON[manifest](filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	if doc.Baseline != baseline {
		return fmt.Errorf("Unexpected baseline")
	}
	source, err := sourceIdentity(sourceRoot)
	if err != nil {
		return fmt.Errorf("source identity: %w", err)
	}
	if !maps.Equal(doc.Source, source) {
		return fmt.Errorf("Stale source identity")
	}
	client, err := identifyClient(ctx)
	if err != nil {
		return err
	}
	if client != doc.Client {
		return fmt.Errorf("Stale native client identity")
	}
	artifacts, err := checkArtifacts(dir, doc)
	if err != nil {
		return err
	}
	return verifyCampaign(ctx, dir, doc, artifacts)
}

func readJSON[T any](path string) (T, error) {
	var value T
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &value)
	}
	if err != nil {
		return value, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return value, nil
}

func fileDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file: %s", path)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func sourceIdentity(root string) (map[string]string, error) {
	// Match the collector's ato/**/*.py, scripts/*.py, templates/* and
	// pyproject.toml globs, including the collector itself.
	source := make(map[string]string)
	add := func(path string) error {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		digest, err := fileDigest(path)
		if err != nil {
			return err
		}
		source[filepath.ToSlash(rel)] = digest
		return nil
	}
	if err := add(filepath.Join(root, "pyproject.toml")); err != nil {
		return nil, err
	}
	if err := filepath.WalkDir(filepath.Join(root, "ato"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(entry.Name(), ".py") {
			return add(path)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, pattern := range []string{"scripts/*.py", "skills/ato/templates/*"} {
		paths, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			if err := add(path); err != nil {
				return nil, err
			}
		}
	}
	return source, nil
}

func identifyClient(ctx context.Context) (clientIdentity, error) {
	exe, err := exec.LookPath("codex")
	if err != nil {
		return clientIdentity{}, fmt.Errorf("native client identity: %w", err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return clientIdentity{}, fmt.Errorf("native client identity: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--version")
	cmd.WaitDelay = time.Second
	version, err := cmd.Output()
	if err != nil {
		return clientIdentity{}, fmt.Errorf("native client version: %w", err)
	}
	digest, err := fileDigest(exe)
	if err != nil {
		return clientIdentity{}, fmt.Errorf("native client identity: %w", err)
	}
	return clientIdentity{Version: strings.TrimSpace(string(version)), SHA256: digest}, nil
}

func checkArtifacts(dir string, doc manifest) (map[string]string, error) {
	paths := make(map[string]string, len(doc.Artifacts))
	for _, name := range slices.Sorted(maps.Keys(doc.Artifacts)) {
		path, err := artifactPath(dir, name)
		if err != nil {
			return nil, fmt.Errorf("Missing/changed artifact: %s: %w", name, err)
		}
		hash, err := fileDigest(path)
		if err != nil || hash != doc.Artifacts[name] {
			return nil, fmt.Errorf("Missing/changed artifact: %s", name)
		}
		paths[name] = path
	}
	if doc.Failure != "" || doc.CleanupFailure != "" {
		return nil, fmt.Errorf("Qualification recorded a failure")
	}
	seen := make(map[string]bool, len(doc.Sessions))
	for _, session := range doc.Sessions {
		if _, known := sessionTransports[session.Name]; !known || seen[session.Name] {
			return nil, fmt.Errorf("Missing/unknown native session")
		}
		seen[session.Name] = true
	}
	if len(seen) != len(sessionTransports) {
		return nil, fmt.Errorf("Missing/unknown native session")
	}
	required := []string{
		"real-submit.intent.json", "synthetic-submit.intent.json", "lifecycle-keys.json",
		"marker.txt", "authority.json", "cleanup.json", "state/ato.db",
		"state/transport-requests.db", "synthetic/ato.db", "synthetic/transport-requests.db",
	}
	for _, name := range slices.Sorted(maps.Keys(sessionTransports)) {
		for _, suffix := range []string{".jsonl", ".stderr", ".config.json", ".prompt.json", ".process.json"} {
			required = append(required, name+suffix)
		}
	}
	for _, name := range required {
		if _, ok := paths[name]; !ok {
			return nil, fmt.Errorf("Unhashed/missing required evidence: %s", name)
		}
	}
	return paths, nil
}

func artifactPath(dir, name string) (string, error) {
	local := filepath.FromSlash(name)
	if !filepath.IsLocal(local) || filepath.Clean(local) != local {
		return "", fmt.Errorf("invalid evidence path")
	}
	path, err := filepath.EvalSymlinks(filepath.Join(dir, local))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("path outside evidence directory")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	return path, nil
}
