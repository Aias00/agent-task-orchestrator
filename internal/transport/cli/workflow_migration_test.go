package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// No server is listening on this synthetic socket. Reading controller settings
// must be possible before either PostgreSQL or an execution node is available.
func workflowControllerConfig(t *testing.T) map[string]any {
	t.Helper()
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("ATO_CLUSTER_FIXTURE_DSN", "host="+filepath.Join(root, "pg")+" dbname=fixture user=test sslmode=disable pool_min_conns=0")
	t.Setenv("ATO_CLUSTER_FIXTURE_NODE", strings.Repeat("n", 40))
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", strings.Repeat("p", 40))
	return map[string]any{"cluster_id": "fixture", "dsn_env": "ATO_CLUSTER_FIXTURE_DSN", "stdio_principal": "bot", "allowed_hosts": []string{"localhost:8765"},
		"nodes":      map[string]any{"edge": map[string]any{"url": "https://edge.invalid", "token_env": "ATO_CLUSTER_FIXTURE_NODE", "repositories": []string{"demo"}, "capacity": 2}},
		"principals": map[string]any{"bot": map[string]any{"token_env": "ATO_SERVER_TOKEN_FIXTURE", "grants": map[string]any{"edge": []string{"demo"}}, "scopes": []string{"read", "control"}}}}
}

func readWorkflowController(t *testing.T, raw map[string]any, valid bool) controllerConfig {
	t.Helper()
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "controller.json")
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadController(t.Context(), p)
	if err == nil {
		t.Cleanup(cfg.Store.Pool.Close)
	}
	if valid && err != nil {
		t.Fatalf("valid config: %v", err)
	}
	if !valid && (err == nil || contract.PublicError(err).Code != ports.ErrInvalidServerConfig) {
		t.Fatalf("expected INVALID_SERVER_CONFIG, got %v", err)
	}
	return cfg
}

func TestWorkflowControllerPairedGrants(t *testing.T) {
	for _, key := range []string{"unknown node", "unknown repo", "unknown scope", "empty scopes"} {
		t.Run(key, func(t *testing.T) {
			raw := workflowControllerConfig(t)
			bot := raw["principals"].(map[string]any)["bot"].(map[string]any)
			switch key {
			case "unknown node":
				bot["grants"] = map[string]any{"other": []string{"demo"}}
			case "unknown repo":
				bot["grants"] = map[string]any{"edge": []string{"other"}}
			case "unknown scope":
				bot["scopes"] = []string{"unknown"}
			case "empty scopes":
				bot["scopes"] = []string{}
			}
			readWorkflowController(t, raw, false)
		})
	}
}

func TestClusterControllerHumanAndControlRequirePersonalPrincipal(t *testing.T) {
	raw := workflowControllerConfig(t)
	principal := raw["principals"].(map[string]any)["bot"].(map[string]any)
	principal["scopes"] = []string{"read", "human", "control"}
	readWorkflowController(t, raw, false)
	principal["personal"] = true
	readWorkflowController(t, raw, true)
}

func TestWorkflowControllerPolicyPinsEndpointAndToken(t *testing.T) {
	raw := workflowControllerConfig(t)
	cfg := readWorkflowController(t, raw, true)
	t.Setenv("ATO_CLUSTER_FIXTURE_NODE", strings.Repeat("x", 40))
	if readWorkflowController(t, raw, true).Store.PolicySHA == cfg.Store.PolicySHA {
		t.Fatal("token rotation kept existing node policy")
	}
	node := raw["nodes"].(map[string]any)["edge"].(map[string]any)
	for _, url := range []string{"http://edge.invalid", "https://user:secret@edge.invalid", "https://edge.invalid/path", "https://edge.invalid?url=other", "file:///tmp/fake"} {
		node["url"] = url
		readWorkflowController(t, raw, false)
	}
	node["url"] = "http://edge.invalid"
	node["allow_http"] = true
	if ep := readWorkflowController(t, raw, true).RPC.Endpoints["edge"]; ep.URL != "http://edge.invalid" {
		t.Fatal("explicit local HTTP policy lost the pinned endpoint")
	}
}

func TestWorkflowControllerTokenValidation(t *testing.T) {
	for _, name := range []string{"ATO_SERVER_TOKEN_FIXTURE", "ATO_CLUSTER_FIXTURE_NODE"} {
		for _, bad := range []string{"short", strings.Repeat("x", 4097), strings.Repeat("x", 31) + " ", strings.Repeat("x", 31) + "é", strings.Repeat("x", 31) + "\n"} {
			raw := workflowControllerConfig(t)
			t.Setenv(name, bad)
			readWorkflowController(t, raw, false)
		}
	}
	for _, kind := range []string{"duplicate node", "duplicate principal", "same value across roles", "wrong namespace"} {
		t.Run(kind, func(t *testing.T) {
			raw := workflowControllerConfig(t)
			nodes := raw["nodes"].(map[string]any)
			users := raw["principals"].(map[string]any)
			switch kind {
			case "duplicate node":
				nodes["another"] = nodes["edge"]
			case "duplicate principal":
				users["another"] = users["bot"]
			case "same value across roles":
				t.Setenv("ATO_SERVER_TOKEN_FIXTURE", os.Getenv("ATO_CLUSTER_FIXTURE_NODE"))
			case "wrong namespace":
				nodes["edge"].(map[string]any)["token_env"] = "ATO_SERVER_TOKEN_FIXTURE"
			}
			readWorkflowController(t, raw, false)
		})
	}
}
