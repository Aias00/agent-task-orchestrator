package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pelletier/go-toml/v2"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

const (
	skillBundle        = "skills/ato"
	controllerBotEnv   = "ATO_SERVER_TOKEN_BOT"
	controllerHumanEnv = "ATO_SERVER_TOKEN_HUMAN"
)

type controllerClientConfig struct {
	Type         string
	Command      string
	Args         []string
	Env          map[string]string
	EnvVars      []string `toml:"env_vars"`
	URL          string   `toml:"url"`
	BearerEnvVar string   `toml:"bearer_token_env_var"`
	Headers      map[string]string
}

func TestControllerClientTemplates(t *testing.T) {
	templates := filepath.Join(distributionRepoRoot(t), skillBundle, "templates")
	codex := func(name string) controllerClientConfig {
		t.Helper()
		var doc struct {
			Servers map[string]controllerClientConfig `toml:"mcp_servers"`
		}
		requireNoError(t, toml.Unmarshal(readDistributionFile(t, filepath.Join(templates, name)), &doc))
		return doc.Servers["ato"]
	}
	cursor := func(name string) controllerClientConfig {
		t.Helper()
		var doc struct {
			Servers map[string]controllerClientConfig `json:"mcpServers"`
		}
		requireNoError(t, json.Unmarshal(readDistributionFile(t, filepath.Join(templates, name)), &doc))
		return doc.Servers["ato"]
	}

	codexStdio := codex("codex-stdio.toml")
	cursorStdio := cursor("cursor-stdio.json")
	for _, tc := range []struct {
		name string
		cfg  controllerClientConfig
	}{{"Codex", codexStdio}, {"Cursor", cursorStdio}} {
		wantArgs := []string{"mcp", "--stdio", "--config", "/srv/ato/server-stdio.json"}
		if tc.cfg.Command != "/srv/ato/venv/bin/ato" || !slices.Equal(tc.cfg.Args, wantArgs) {
			t.Errorf("%s stdio launcher = %q %q, want /srv/ato/venv/bin/ato %q", tc.name, tc.cfg.Command, tc.cfg.Args, wantArgs)
		}
		if tc.cfg.Env["ATO_HOME"] != "/srv/ato/state" || tc.cfg.Env["CODEX_HOME"] != "/srv/ato/codex" {
			t.Errorf("%s stdio must set ATO_HOME=/srv/ato/state and CODEX_HOME=/srv/ato/codex", tc.name)
		}
	}
	if !slices.Equal(codexStdio.EnvVars, []string{controllerBotEnv}) {
		t.Error("Codex stdio must forward only the bot credential by environment variable name")
	}
	if _, ok := codexStdio.Env[controllerBotEnv]; ok {
		t.Error("Codex stdio must keep the bot credential out of its inline environment")
	}
	if cursorStdio.Type != "stdio" || cursorStdio.Env[controllerBotEnv] != "${env:"+controllerBotEnv+"}" {
		t.Error("Cursor stdio must use the stdio transport and refer to the bot credential by environment variable name")
	}

	codexHTTP := codex("codex-http.toml")
	cursorHTTP := cursor("cursor-http.json")
	if codexHTTP.URL != "https://ato.example.com/mcp" || cursorHTTP.URL != codexHTTP.URL {
		t.Error("both HTTP clients must target https://ato.example.com/mcp")
	}
	if codexHTTP.BearerEnvVar != controllerBotEnv {
		t.Error("Codex HTTP must refer to the bot credential by environment variable name")
	}
	if !maps.Equal(cursorHTTP.Headers, map[string]string{"Authorization": "Bearer ${env:" + controllerBotEnv + "}"}) {
		t.Error("Cursor HTTP must populate the Authorization header from the bot environment variable")
	}
}

func TestControllerStdioHostTemplate(t *testing.T) {
	source := distributionRepoRoot(t)
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	const botToken = "synthetic-controller-bot-token-01234567"
	t.Setenv(controllerBotEnv, botToken)
	t.Setenv(controllerHumanEnv, "")
	t.Setenv("DISTRIBUTION_COPY_OF_BOT", botToken)

	gitPath, err := exec.LookPath("git")
	requireNoError(t, err)
	env := []string{
		"PATH=" + filepath.Dir(gitPath) + string(os.PathListSeparator) + toolPath, "HOME=" + root,
		"ATO_HOME=" + os.Getenv("ATO_HOME"), "CODEX_HOME=" + os.Getenv("CODEX_HOME"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, controllerBotEnv + "=" + botToken,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo := filepath.Join(root, "repo")
	git := exec.CommandContext(ctx, gitPath, "init", "--quiet", "--template=", repo)
	git.Dir, git.Env = root, env
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("initialize controller repository: %v\n%s", err, out)
	}

	writeConfig := func(name string, template []byte) string {
		t.Helper()
		var raw map[string]json.RawMessage
		requireNoError(t, json.Unmarshal(template, &raw))
		var repos map[string]string
		requireNoError(t, json.Unmarshal(raw["repositories"], &repos))
		if _, ok := repos["demo"]; !ok {
			t.Fatalf("%s missing the demo repository", name)
		}
		repos["demo"] = repo
		repositories, err := json.Marshal(repos)
		requireNoError(t, err)
		raw["repositories"] = repositories
		doc, err := json.Marshal(raw)
		requireNoError(t, err)
		file := filepath.Join(root, name)
		requireNoError(t, os.WriteFile(file, doc, 0600))
		return file
	}
	templates := filepath.Join(source, skillBundle, "templates")
	stdioTemplate := readDistributionFile(t, filepath.Join(templates, "server-stdio.example.json"))
	stdio := writeConfig("stdio.json", stdioTemplate)
	cfg, err := cli.LoadStdioServerConfig(ctx, stdio)
	requireNoError(t, err)
	wantHosts := map[string]bool{"127.0.0.1:8765": true, "localhost:8765": true}
	if !maps.Equal(cfg.AllowedHosts, wantHosts) {
		t.Errorf("stdio default hosts = %v, want %v", cfg.AllowedHosts, wantHosts)
	}
	_, err = cli.LoadServerConfig(ctx, stdio)
	var configErr *ports.APIError
	if !errors.As(err, &configErr) || configErr.Code != ports.ErrInvalidServerConfig {
		t.Fatalf("HTTP configuration without a host policy = %v, want INVALID_SERVER_CONFIG", err)
	}
	var invalidStdio map[string]json.RawMessage
	requireNoError(t, json.Unmarshal(stdioTemplate, &invalidStdio))
	for _, hosts := range []json.RawMessage{json.RawMessage(`[]`), json.RawMessage(`null`)} {
		invalidStdio["allowed_hosts"] = hosts
		doc, err := json.Marshal(invalidStdio)
		requireNoError(t, err)
		_, err = cli.LoadStdioServerConfig(ctx, writeConfig("invalid-stdio.json", doc))
		if !errors.As(err, &configErr) || configErr.Code != ports.ErrInvalidServerConfig {
			t.Fatalf("stdio configuration with allowed_hosts=%s = %v, want INVALID_SERVER_CONFIG", hosts, err)
		}
	}
	principal := cfg.Principals[cfg.StdioPrincipal]
	wantControl := map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}
	if !maps.Equal(principal.Scopes, wantControl) || !slices.Equal(cfg.CredentialNames, []string{controllerBotEnv}) {
		t.Fatalf("stdio principal scopes = %v and credential names = %q, want read/control and bot only", principal.Scopes, cfg.CredentialNames)
	}

	layout := host.LayoutFromEnv()
	requireNoError(t, sqlite.InitializeLocal(ctx, layout.TasksDB))
	requireNoError(t, sqlite.InitializeRequests(ctx, layout.RequestsDB))
	services, err := host.Bootstrap(ctx)
	requireNoError(t, err)
	defer func() { requireNoError(t, services.Close()) }()
	requireNoError(t, services.ConfigureLocal(cfg))
	for _, entry := range services.App.Launcher.(*runtime.Launcher).Environment {
		if strings.HasPrefix(entry, controllerBotEnv+"=") || strings.Contains(entry, botToken) {
			name, _, _ := strings.Cut(entry, "=")
			t.Errorf("worker environment retains bot credential in %q", name)
		}
	}

	exe, err := os.Executable()
	requireNoError(t, err)
	cmd := exec.CommandContext(ctx, exe, "--ato-cli-fixture", "mcp", "--stdio", "--config", stdio)
	cmd.Dir, cmd.Env = root, env
	cmd.Stderr = os.Stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "controller-template-fixture", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	requireNoError(t, err)
	defer func() { requireNoError(t, session.Close()) }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "ato_repositories", Arguments: map[string]any{}})
	requireNoError(t, err)
	doc, err := json.Marshal(result.StructuredContent)
	requireNoError(t, err)
	var reply envelope.Result
	requireNoError(t, json.Unmarshal(doc, &reply))
	if result.IsError || !reply.OK || string(reply.Data) != `{"repositories":[{"alias":"demo"}]}` {
		t.Fatalf("stdio repositories returned %s", doc)
	}

	httpTemplate := readDistributionFile(t, filepath.Join(templates, "server-http.example.json"))
	if !bytes.Equal(httpTemplate, readDistributionFile(t, filepath.Join(source, "docs/server-config.example.json"))) {
		t.Fatal("distributed HTTP config differs from docs/server-config.example.json")
	}
	http := writeConfig("http.json", httpTemplate)
	t.Setenv(controllerHumanEnv, "synthetic-controller-human-token-01234567")
	cfg, err = cli.LoadServerConfig(ctx, http)
	requireNoError(t, err)
	wantHuman := map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}
	if !maps.Equal(cfg.Principals["operator"].Scopes, wantHuman) || !maps.Equal(cfg.Principals["coordinator"].Scopes, wantControl) {
		t.Errorf("HTTP operator and coordinator scopes = %v and %v, want read/human and read/control",
			cfg.Principals["operator"].Scopes, cfg.Principals["coordinator"].Scopes)
	}
}

func TestControllerWheelManifest(t *testing.T) {
	root := distributionRepoRoot(t)
	var manifest struct {
		Project struct {
			Dependencies []string
		}
		Tool struct {
			Setuptools struct {
				DataFiles map[string][]string `toml:"data-files"`
			}
		}
	}
	requireNoError(t, toml.Unmarshal(readDistributionFile(t, filepath.Join(root, "pyproject.toml")), &manifest))
	if deps := manifest.Project.Dependencies; deps == nil || len(deps) != 0 {
		t.Error("base Python distribution must declare an empty dependency list")
	}

	sourceFS := os.DirFS(root)
	packaged := make(map[string]string)
	for dest, patterns := range manifest.Tool.Setuptools.DataFiles {
		for _, pattern := range patterns {
			sources, err := fs.Glob(sourceFS, pattern)
			requireNoError(t, err)
			for _, source := range sources {
				installed := path.Join(dest, path.Base(source))
				if previous, exists := packaged[source]; exists && previous != installed {
					t.Errorf("wheel data-files sends %s to both %q and %q", source, previous, installed)
				}
				packaged[source] = installed
			}
		}
	}

	const installedBundle = "share/agent-task-orchestrator/skills/ato"
	link := regexp.MustCompile(`\]\(([^)]+)\)`)
	requireNoError(t, fs.WalkDir(sourceFS, skillBundle, func(source string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := fs.Stat(sourceFS, source)
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		want := installedBundle + strings.TrimPrefix(source, skillBundle)
		if got := packaged[source]; got != want {
			t.Errorf("wheel destination of %s = %q, want %q", source, got, want)
		}
		if path.Ext(source) != ".md" {
			return nil
		}
		content, err := fs.ReadFile(sourceFS, source)
		if err != nil {
			return err
		}
		for _, match := range link.FindAllStringSubmatch(string(content), -1) {
			target := match[1]
			if strings.Contains(target, "://") {
				continue
			}
			file, _, _ := strings.Cut(target, "#")
			linked := path.Join(path.Dir(source), file)
			if info, err := fs.Stat(sourceFS, linked); err != nil || !info.Mode().IsRegular() {
				t.Errorf("%s link %q does not resolve to a source file", source, target)
			} else if got, want := packaged[linked], path.Join(path.Dir(want), file); got != want {
				t.Errorf("%s link %q resolves to %s in the wheel, target is packaged at %q", source, target, want, got)
			}
		}
		return nil
	}))
}

func distributionRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	requireNoError(t, err)
	root, err = filepath.EvalSymlinks(root)
	requireNoError(t, err)
	return root
}

func readDistributionFile(t *testing.T, file string) []byte {
	t.Helper()
	data, err := os.ReadFile(file)
	requireNoError(t, err)
	return data
}
