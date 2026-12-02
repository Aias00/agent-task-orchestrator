package cli

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestServiceIdentityConfiguration(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	repo := filepath.Join(root, "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	a, b := "ATO_SERVER_TOKEN_TEST_A", "ATO_SERVER_TOKEN_TEST_B"
	tokenA, tokenB := strings.Repeat("A", 32), strings.Repeat("B", 32)
	t.Setenv(a, tokenA)
	t.Setenv(b, tokenB)
	config := func() configFile {
		return configFile{
			listenerPolicy: listenerPolicy{AllowedHosts: []string{"fixture.invalid"}},
			StdioPrincipal: "reader",
			Repositories:   map[string]string{"demo": repo},
			Principals: map[string]configPrincipal{
				"bot":    {TokenEnv: a, Scopes: []string{"read", "control"}, Repositories: []string{"demo"}},
				"reader": {TokenEnv: b, Scopes: []string{"read"}, Repositories: []string{"demo"}},
			},
		}
	}
	path := filepath.Join(root, "config.json")
	write := func(t *testing.T, c configFile) {
		t.Helper()
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(t, config())
	cfg, err := LoadServerConfig(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("authenticate", func(t *testing.T) {
		for _, header := range []string{"", "Basic xxx", "Bearer wrong", "Bearer "} {
			_, err := cfg.AuthenticateBearer(header)
			var api *ports.APIError
			if !errors.As(err, &api) || api.Code != ports.ErrAuthRequired || strings.Contains(api.Message, "wrong") {
				t.Fatalf("malformed credential outcome: %v", err)
			}
		}
		ok, err := cfg.AuthenticateBearer("Bearer " + tokenA)
		if err != nil || ok.Name != "bot" {
			t.Fatalf("valid credential: %+v %v", ok.Name, err)
		}
	})
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *configFile)
	}{
		{"missing_token", func(t *testing.T, _ *configFile) { t.Setenv(a, "") }},
		{"human_and_control", func(_ *testing.T, c *configFile) {
			b := c.Principals["bot"]
			b.Scopes = append(b.Scopes, "human")
			c.Principals["bot"] = b
		}},
		{"duplicate_token", func(t *testing.T, _ *configFile) { t.Setenv(b, tokenA) }},
		{"missing_stdio_token", func(t *testing.T, _ *configFile) { t.Setenv(b, "") }},
		{"duplicate_repo_root", func(_ *testing.T, c *configFile) { c.Repositories["other"] = repo }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config()
			tc.mutate(t, &c)
			write(t, c)
			_, err := LoadServerConfig(t.Context(), path)
			var api *ports.APIError
			if !errors.As(err, &api) || api.Code != ports.ErrInvalidServerConfig {
				t.Fatalf("invalid config accepted: %v", err)
			}
		})
	}
}

func TestServiceConfigAllowsOrdinaryTasksWithoutRepositories(t *testing.T) {
	t.Setenv("ATO_SERVER_TOKEN_WORKSPACE_BOT", strings.Repeat("S", 32))
	t.Setenv("ATO_SERVER_TOKEN_WORKSPACE_OPERATOR", strings.Repeat("R", 32))
	path := filepath.Join(t.TempDir(), "server.json")
	doc := []byte(`{
		"allowed_hosts": ["fixture.invalid"],
		"stdio_principal": "bot",
		"principals": {
			"bot": {"token_env": "ATO_SERVER_TOKEN_WORKSPACE_BOT", "scopes": ["read", "control"], "task_workspaces": true},
			"operator": {"token_env": "ATO_SERVER_TOKEN_WORKSPACE_OPERATOR", "scopes": ["read", "human"], "personal": true, "task_workspace_owners": ["bot", "@local"]}
		}
	}`)
	if err := os.WriteFile(path, doc, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadServerConfig(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	bot, operator := cfg.Principals[cfg.StdioPrincipal], cfg.Principals["operator"]
	if len(cfg.Repositories) != 0 || len(bot.Repos) != 0 || !bot.TaskWorkspaces || !bot.HasScope(ports.OpSubmit) ||
		operator.TaskWorkspaces || !operator.WorkspaceOwners["bot"] || !operator.WorkspaceOwners["@local"] || !operator.HasScope(ports.OpAnswer) {
		t.Fatal("ordinary task grants did not load as configured")
	}
}

func TestServiceConfigRejectsListenerBoundaries(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	repo := filepath.Join(root, "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE_A", strings.Repeat("A", 32))
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE_B", strings.Repeat("B", 32))
	config := map[string]any{
		"allowed_hosts": []string{"fixture.invalid"},
		"repositories":  map[string]string{"demo": repo},
		"principals": map[string]configPrincipal{
			"bot":   {TokenEnv: "ATO_SERVER_TOKEN_FIXTURE_A", Scopes: []string{"read", "control"}, Repositories: []string{"demo"}},
			"human": {TokenEnv: "ATO_SERVER_TOKEN_FIXTURE_B", Scopes: []string{"read", "human"}, Repositories: []string{"demo"}},
		},
	}
	path := filepath.Join(root, "config.json")
	check := func(want ports.ErrorCode, change map[string]any) {
		t.Helper()
		raw := maps.Clone(config)
		maps.Copy(raw, change)
		doc, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, doc, 0600); err != nil {
			t.Fatal(err)
		}
		_, err = LoadServerConfig(t.Context(), path)
		if want == "" && err == nil {
			return
		}
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != want {
			t.Fatalf("config outcome %v, want %s", err, want)
		}
	}
	check("", nil)
	for _, invalid := range []map[string]any{
		{"allowed_hosts": []string{}}, {"allowed_hosts": []string{"UPPER"}},
		{"allowed_origins": []string{"https://fixture.invalid/"}}, {"allowed_origins": []int{12}},
		{"allowed_origins": []string{"https://user:pass@fixture.invalid"}},
		{"max_body_bytes": true}, {"max_body_bytes": 1023}, {"max_body_bytes": 4194305},
	} {
		check(ports.ErrInvalidServerConfig, invalid)
	}
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE_B", strings.Repeat("A", 32))
	check(ports.ErrInvalidServerConfig, nil)
}
