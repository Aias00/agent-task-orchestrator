package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeReloadConfig(t *testing.T, path string, cfg any) {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func writeReloadToken(t *testing.T, path, token string, mode os.FileMode) {
	t.Helper()
	// Atomically replace the file, as a credential rotation would.
	staged := path + ".new"
	if err := os.WriteFile(staged, []byte(token), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, path); err != nil {
		t.Fatal(err)
	}
}

func standaloneReloadConfig(t *testing.T, root string) configFile {
	t.Helper()
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	repo := filepath.Join(root, "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	return configFile{
		listenerPolicy: listenerPolicy{AllowedHosts: []string{"fixture.test"}},
		Repositories:   map[string]string{"demo": repo},
		Principals: map[string]configPrincipal{
			"alice": {Scopes: []string{"read"}, Repositories: []string{"demo"}},
		},
	}
}

func requireReloadError(t *testing.T, err error, want ports.ErrorCode) {
	t.Helper()
	if err == nil || contract.PublicError(err).Code != want {
		t.Fatalf("error = %v, want %s", err, want)
	}
}

func TestTokenFilePrincipalValidation(t *testing.T) {
	root := canonicalTempDir(t)
	const env = "ATO_SERVER_TOKEN_TEST_RELOAD"
	token := strings.Repeat("A", 32)
	t.Setenv(env, token)
	valid, public, short, link := filepath.Join(root, "valid"), filepath.Join(root, "public"),
		filepath.Join(root, "short"), filepath.Join(root, "link")
	oversized, multiline := filepath.Join(root, "oversized"), filepath.Join(root, "multiline")
	realDir := filepath.Join(root, "realdir")
	if err := os.Mkdir(realDir, 0700); err != nil {
		t.Fatal(err)
	}
	realInside := filepath.Join(realDir, "secret")
	writeReloadToken(t, realInside, token, 0600)
	linkDir := filepath.Join(root, "linkdir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	throughSymlinkDir := filepath.Join(linkDir, "secret")
	writeReloadToken(t, valid, " \t"+token+" \r\n", 0600)
	writeReloadToken(t, public, token, 0644)
	if err := os.Chmod(public, 0644); err != nil {
		t.Fatal(err)
	}
	writeReloadToken(t, short, token[:31], 0600)
	writeReloadToken(t, oversized, token+strings.Repeat(" ", 8192), 0600)
	writeReloadToken(t, multiline, token+"\n\n", 0600)
	if err := os.Symlink(valid, link); err != nil {
		t.Fatal(err)
	}
	standalone := standaloneReloadConfig(t, root)
	controller := workflowControllerConfig(t)
	principal := controller["principals"].(map[string]any)["bot"].(map[string]any)
	serverPath, controllerPath := filepath.Join(root, "server.json"), filepath.Join(root, "control.json")

	for _, tc := range []struct {
		name, env, path string
		ok              bool
	}{
		{"private file", "", valid, true},
		{"environment", env, "", true},
		{"public file", "", public, false},
		{"symlink", "", link, false},
		{"symlinked parent directory", "", throughSymlinkDir, false},
		{"relative path", "", "valid", false},
		{"both sources", env, valid, false},
		{"neither source", "", "", false},
		{"short token", "", short, false},
		{"oversized file", "", oversized, false},
		{"multiline file", "", multiline, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := standalone.Principals["alice"]
			entry.TokenEnv, entry.TokenFile = tc.env, tc.path
			standalone.Principals["alice"] = entry
			writeReloadConfig(t, serverPath, standalone)
			local, localErr := LoadServerConfig(t.Context(), serverPath)
			principal["token_env"], principal["token_file"] = tc.env, tc.path
			writeReloadConfig(t, controllerPath, controller)
			cluster, clusterErr := reloadControllerSettings(t.Context(), controllerPath, "fixture")
			if !tc.ok {
				requireReloadError(t, localErr, ports.ErrInvalidServerConfig)
				requireReloadError(t, clusterErr, ports.ErrInvalidServerConfig)
				if cluster.Auth.Principals != nil || cluster.Grants != nil || cluster.Secrets != nil {
					t.Fatal("failed controller validation returned partial settings")
				}
				return
			}
			if localErr != nil || clusterErr != nil || local.Principals["alice"].Token != token ||
				cluster.Auth.Principals["bot"].Token != token || !cluster.Grants["bot"].Repositories["edge"]["demo"] {
				t.Fatalf("valid credential rejected, standalone error %v, controller error %v", localErr, clusterErr)
			}
			if tc.path != "" && len(local.CredentialNames) != 0 {
				t.Fatal("file path was treated as a launcher environment variable")
			}
		})
	}
}

type reloadLog chan string

func (log reloadLog) Write(p []byte) (int, error) {
	log <- string(p)
	return len(p), nil
}

func TestSIGHUPReloadPublishesOnlyValidConfig(t *testing.T) {
	root := canonicalTempDir(t)
	tokenPath, configPath := filepath.Join(root, "token"), filepath.Join(root, "server.json")
	first, rotated := strings.Repeat("A", 32), strings.Repeat("B", 32)
	const preloadedEnv = "ATO_SERVER_TOKEN_PRELOADED_ROTATE"
	preloaded := strings.Repeat("C", 32)
	t.Setenv(preloadedEnv, preloaded)
	leakedToken := strings.Repeat("D", 32)
	writeReloadToken(t, tokenPath, first, 0600)
	cfg := standaloneReloadConfig(t, root)
	entry := cfg.Principals["alice"]
	entry.TokenFile = tokenPath
	cfg.Principals["alice"] = entry
	writeReloadConfig(t, configPath, cfg)
	initial, err := LoadServerConfig(t.Context(), configPath)
	if err != nil {
		t.Fatal(err)
	}
	launcherEnv := []string{"PATH=/usr/bin", "ALIAS_SECRET=" + leakedToken}
	store := auth.NewConfigStore(initial)
	logs := make(reloadLog, 8)
	stop := watchConfigReload(t.Context(), logs, store, func(ctx context.Context) (auth.Config, error) {
		return reloadStandalone(ctx, configPath, initial, launcherEnv)
	})
	defer stop()
	hup := func(want string) {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-logs:
			if got != want+"\n" {
				t.Fatal("reload log contained unexpected or unfiltered details")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("reload worker did not handle SIGHUP")
		}
	}

	writeReloadToken(t, tokenPath, rotated, 0600)
	cfg.AllowedHosts = []string{"rotated.test"}
	writeReloadConfig(t, configPath, cfg)
	hup("config reload succeeded (generation 2)")
	active := store.Snapshot()
	if store.Version() != 2 || active.Principals["alice"].Token != rotated || !active.AllowedHosts["rotated.test"] {
		t.Fatal("reload did not publish the credential and host policy together")
	}

	writeReloadToken(t, tokenPath, "invalid-short-secret", 0600)
	hup("config reload failed (" + string(ports.ErrInvalidServerConfig) + ")")
	if store.Snapshot() != active || store.Version() != 2 {
		t.Fatal("failed reload changed the config or generation")
	}
	writeReloadToken(t, tokenPath, rotated, 0600)
	// Rotating to a preloaded ATO_SERVER_TOKEN_* already stripped from launcherEnv succeeds.
	envEntry := cfg.Principals["alice"]
	envEntry.TokenFile, envEntry.TokenEnv = "", preloadedEnv
	cfg.Principals["alice"] = envEntry
	writeReloadConfig(t, configPath, cfg)
	hup("config reload succeeded (generation 3)")
	active = store.Snapshot()
	if store.Version() != 3 || active.Principals["alice"].Token != preloaded {
		t.Fatal("preloaded env credential rotation failed")
	}
	// Rotating to a file-backed token still present in launcherEnv must be rejected.
	writeReloadToken(t, tokenPath, leakedToken, 0600)
	envEntry.TokenFile, envEntry.TokenEnv = tokenPath, ""
	cfg.Principals["alice"] = envEntry
	writeReloadConfig(t, configPath, cfg)
	hup("config reload failed (" + string(ports.ErrBindingChanged) + ")")
	if store.Snapshot() != active || store.Version() != 3 {
		t.Fatal("leaked launcher alias token was accepted")
	}

	writeReloadToken(t, tokenPath, rotated, 0600)
	cfg.Repositories["other"] = cfg.Repositories["demo"]
	delete(cfg.Repositories, "demo")
	entry.Repositories = []string{"other"}
	cfg.Principals["alice"] = entry
	writeReloadConfig(t, configPath, cfg)
	hup("config reload failed (" + string(ports.ErrBindingChanged) + ")")
	if store.Snapshot() != active || store.Version() != 3 {
		t.Fatal("repository rebinding changed the config or generation")
	}
}

func TestStandaloneReloadKeepsGitHubBindings(t *testing.T) {
	root := canonicalTempDir(t)
	cfg := standaloneReloadConfig(t, root)
	entry := cfg.Principals["alice"]
	entry.TokenEnv = "ATO_SERVER_TOKEN_TEST_RELOAD"
	t.Setenv(entry.TokenEnv, strings.Repeat("A", 32))
	cfg.Principals["alice"] = entry
	cfg.GitHub = &githubConfig{TokenEnv: "ATO_GITHUB_TOKEN", Repositories: map[string]string{"demo": "acme/demo"}}
	t.Setenv(cfg.GitHub.TokenEnv, strings.Repeat("B", 32))
	path := filepath.Join(root, "server.json")
	writeReloadConfig(t, path, cfg)
	initial, err := LoadServerConfig(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	reload := func() error {
		writeReloadConfig(t, path, cfg)
		_, err := reloadStandalone(t.Context(), path, initial, nil)
		return err
	}
	if err := reload(); err != nil {
		t.Fatal(err)
	}
	cfg.GitHub.WebhookPort = 8770
	requireReloadError(t, reload(), ports.ErrInvalidServerConfig)
	cfg.GitHub.WebhookPrincipal = "alice"
	requireReloadError(t, reload(), ports.ErrBindingChanged)
	cfg.GitHub.WebhookPort = 0
	cfg.GitHub.WebhookPrincipal = ""
	cfg.GitHub.Repositories["demo"] = "acme/other"
	requireReloadError(t, reload(), ports.ErrBindingChanged)
	cfg.GitHub.Repositories["demo"] = "acme/demo"
	t.Setenv(cfg.GitHub.TokenEnv, strings.Repeat("C", 32))
	requireReloadError(t, reload(), ports.ErrBindingChanged)
	cfg.GitHub = nil
	requireReloadError(t, reload(), ports.ErrBindingChanged)
}

func TestControllerReloadKeepsStartupBindings(t *testing.T) {
	raw := workflowControllerConfig(t)
	dir := canonicalTempDir(t)
	path, tokenPath := filepath.Join(dir, "control.json"), filepath.Join(dir, "token")
	first, rotated := strings.Repeat("a", 32), strings.Repeat("b", 32)
	p := raw["principals"].(map[string]any)["bot"].(map[string]any)
	delete(p, "token_env")
	p["token_file"] = tokenPath
	writeReloadToken(t, tokenPath, first, 0600)
	writeReloadConfig(t, path, raw)
	settings, err := readControllerSettings(path, "")
	if err != nil {
		t.Fatal(err)
	}
	initial := controllerConfig{controllerSettings: settings}
	writeReloadToken(t, tokenPath, rotated, 0600)
	next, err := reloadCluster(t.Context(), path, initial)
	if err != nil || next.Principals["bot"].Token != rotated {
		t.Fatalf("rotation with unchanged grants failed: %v", err)
	}

	t.Run("invalid connection settings", func(t *testing.T) {
		t.Setenv("ATO_CLUSTER_FIXTURE_DSN", "not-a-connection-string")
		_, err := reloadControllerSettings(t.Context(), path, "fixture")
		requireReloadError(t, err, ports.ErrInvalidServerConfig)
	})

	t.Run("FIFO CA file does not hang reload", func(t *testing.T) {
		fifo := filepath.Join(dir, "ca.fifo")
		if err := syscall.Mkfifo(fifo, 0600); err != nil {
			t.Fatal(err)
		}
		edge := raw["nodes"].(map[string]any)["edge"].(map[string]any)
		origURL, origAllow := edge["url"], edge["allow_http"]
		edge["url"] = "https://127.0.0.1:8799"
		edge["allow_http"] = false
		edge["ca_file"] = fifo
		writeReloadConfig(t, path, raw)
		defer func() {
			edge["url"], edge["allow_http"] = origURL, origAllow
			delete(edge, "ca_file")
			writeReloadConfig(t, path, raw)
		}()
		_, err := reloadControllerSettings(t.Context(), path, "fixture")
		requireReloadError(t, err, ports.ErrInvalidServerConfig)
	})

	p["scopes"] = []string{"read"}
	writeReloadConfig(t, path, raw)
	_, err = reloadCluster(t.Context(), path, initial)
	requireReloadError(t, err, ports.ErrBindingChanged)
	raw["cluster_id"] = "another-cluster"
	writeReloadConfig(t, path, raw)
	_, err = reloadControllerSettings(t.Context(), path, "fixture")
	requireReloadError(t, err, ports.ErrInvalidServerConfig)
}

func TestTriggerGrantPinsRequestSnapshot(t *testing.T) {
	initial := auth.Config{
		Principals: map[ports.PrincipalID]auth.Principal{
			"alice": {
				Name:      "alice",
				Token:     strings.Repeat("a", 32),
				Scopes:    map[ports.Scope]bool{ports.ScopeRead: true},
				Repos:     map[ports.RepoAlias]bool{"demo": true},
				Authority: ports.LocalAuthority,
			},
		},
	}
	store := auth.NewConfigStore(initial)
	projects := &application.Projects{}
	wireProjectConfigReload(projects, store)

	pinnedCtx := auth.WithConfig(t.Context(), store.Current())
	// Swap to a new generation that revokes alice's access to demo.
	revoked := initial
	revoked.Principals = map[ports.PrincipalID]auth.Principal{
		"alice": {
			Name:      "alice",
			Token:     strings.Repeat("a", 32),
			Scopes:    map[ports.Scope]bool{ports.ScopeRead: true},
			Repos:     map[ports.RepoAlias]bool{},
			Authority: ports.LocalAuthority,
		},
	}
	store.Swap(revoked)

	caller := ports.Caller{Principal: "alice", Origin: ports.OriginREST, Authority: ports.LocalAuthority}
	if !projects.RepositoryGrant(pinnedCtx, caller, "demo", ports.ScopeRead) {
		t.Fatal("in-flight trigger check lost grant from pinned request snapshot")
	}
	if projects.RepositoryGrant(t.Context(), caller, "demo", ports.ScopeRead) {
		t.Fatal("background/subsequent trigger check used revoked grant")
	}
}
