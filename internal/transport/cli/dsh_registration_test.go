package cli

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestControllerConfigRegistersExclusiveDSHSession(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	dsn := url.URL{Scheme: "postgresql", User: url.User("fixture"), Path: "/postgres", RawQuery: url.Values{"host": {root}}.Encode()}
	t.Setenv("ATO_CLUSTER_DSN", dsn.String())
	t.Setenv("ATO_CLUSTER_NODE_TOKEN", strings.Repeat("n", 32))
	t.Setenv("ATO_SERVER_TOKEN_DSH", strings.Repeat("a", 32))
	t.Setenv("ATO_SERVER_TOKEN_OTHER", strings.Repeat("b", 32))
	const id ports.DSHSessionID = "session-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	controller := map[string]any{
		"token_env": "ATO_SERVER_TOKEN_DSH", "scopes": []string{"read", "control"},
		"grants": map[string][]string{"node": {"fixture"}}, "dsh_session_id": id,
	}
	principals := map[string]map[string]any{"dsh": controller}
	config := map[string]any{
		"cluster_id": "fixture", "dsn_env": "ATO_CLUSTER_DSN", "stdio_principal": "dsh",
		"allowed_hosts": []string{"fixture.invalid"}, "principals": principals, "nodes": map[string]any{"node": map[string]any{
			"url": "https://node.invalid", "token_env": "ATO_CLUSTER_NODE_TOKEN", "repositories": []string{"fixture"}, "capacity": 1,
		}},
	}
	path := filepath.Join(root, "controller.json")
	load := func() (controllerConfig, error) {
		t.Helper()
		raw, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadController(t.Context(), path)
		if cfg.Store != nil {
			t.Cleanup(cfg.Store.Pool.Close)
		}
		return cfg, err
	}
	registered, err := load()
	if err != nil {
		t.Fatal(err)
	}
	p := registered.Auth.Principals[registered.Auth.StdioPrincipal]
	if auth.NetworkCaller(p, ports.OriginMCP, p.Authority).DSHSession != id ||
		auth.NetworkCaller(p, ports.OriginREST, p.Authority).DSHSession != "" {
		t.Fatal("registration was not bound to MCP")
	}
	principals["other"] = map[string]any{
		"token_env": "ATO_SERVER_TOKEN_OTHER", "scopes": []string{"read", "control"},
		"grants": controller["grants"], "dsh_session_id": id,
	}
	if _, err := load(); !record.Is(err, ports.ErrInvalidServerConfig) {
		t.Fatalf("duplicate session registration = %v", err)
	}
	delete(principals, "other")
	delete(controller, "scopes")
	cfg, err := load()
	if err != nil {
		t.Fatal(err)
	}
	p = cfg.Auth.Principals["dsh"]
	if auth.NetworkCaller(p, ports.OriginMCP, p.Authority).DSHSession != id ||
		!p.HasScope(ports.OpStatus) || !p.HasScope(ports.OpSubmit) || !p.HasScope(ports.OpRuntimeDrain) || p.HasScope(ports.OpAccept) {
		t.Fatal("unexpected cluster grants with omitted scopes")
	}
	controller["scopes"], controller["dsh_session_id"] = []string{"read", "control"}, "https://fixture.invalid/notify"
	if _, err := load(); !record.Is(err, ports.ErrInvalidServerConfig) {
		t.Fatalf("external routing address = %v", err)
	}
	delete(controller, "dsh_session_id")
	legacy, err := load()
	if err != nil || legacy.Auth.Principals["dsh"].DSHSession != "" || legacy.Store.PolicySHA == registered.Store.PolicySHA ||
		strings.Contains(string(legacy.Store.Policy), "dsh_session_id") {
		t.Fatalf("optional registration did not preserve unregistered policy: %v", err)
	}
}
