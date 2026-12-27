package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestClusterCLISelectsNodeAndCommandPage(t *testing.T) {
	config := filepath.Join(t.TempDir(), "absent.json")
	id := "task-" + strings.Repeat("a", 32)
	for _, fixture := range []struct {
		args []string
		want ports.ErrorCode
	}{
		{[]string{"cluster", "submit", "--config", config, "--node", "node-a", "--repo", "demo", "--spec", "spec.json", "--request-id", "key"}, ports.ErrInvalidServerConfig},
		{[]string{"cluster", "submit", "--config", config, "--repo", "demo", "--spec", "dag.json", "--request-id", "key"}, ports.ErrInvalidServerConfig},
		{[]string{"cluster", "status", "--config", config, "--task-id", id, "--command-cursor", "12", "--command-limit", "3"}, ports.ErrInvalidServerConfig},
		{[]string{"cluster", "status", "--config", config, "--task-id", id, "--unknown-flag"}, ports.ErrUsage},
		{[]string{"workflow", "list"}, ports.ErrUsage},
		{[]string{"cluster", "workflow", "list"}, ports.ErrUsage},
		{[]string{"cluster", "workflow_list", "--config", config}, ports.ErrUsage},
	} {
		var out, stderr bytes.Buffer
		Run(t.Context(), Options{Out: &out, Err: &stderr}, fixture.args)
		var result envelope.Result
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			// The top-level parser can emit usage exclusively to stderr.
			if fixture.args[0] == "workflow" && stderr.Len() != 0 {
				continue
			}
			t.Fatalf("%v: parsing response %v: %s", fixture.args, err, stderr.String())
		}
		if result.OK || result.Error == nil || result.Error.Code != fixture.want {
			t.Fatalf("%v: %s", fixture.args, out.Bytes())
		}
	}
}

func TestClusterControllerLoadsWithoutLocalState(t *testing.T) {
	raw := workflowControllerConfig(t)
	cfg := readWorkflowController(t, raw, true)
	if cfg.Store.Pool.Stat().TotalConns() != 0 {
		t.Fatal("loading controller settings established a database connection")
	}
	principal, err := cfg.Auth.AuthenticateBearer("Bearer " + os.Getenv("ATO_SERVER_TOKEN_FIXTURE"))
	if err != nil || principal.Name != "bot" || !principal.Repos["demo"] || principal.Authority != ports.ClusterAuthority {
		t.Fatalf("alias authentication = %s, %v", principal.Name, err)
	}
	for _, env := range []string{"ATO_HOME", "CODEX_HOME"} {
		if _, err := os.Stat(os.Getenv(env)); !os.IsNotExist(err) {
			t.Fatalf("controller initialized local state under %s", env)
		}
	}
	for _, synthetic := range cfg.Secrets {
		if strings.Contains(string(cfg.Store.Policy), synthetic) {
			t.Fatal("raw controller credential appeared in the pinned policy document")
		}
	}
	transport := cfg.RPC.HTTP.Transport.(nodeTransport)
	if transport.fallback.Proxy != nil {
		t.Fatal("node transport would consult a proxy")
	}
}

func TestClusterMissingCARejectsControllerConfiguration(t *testing.T) {
	raw := workflowControllerConfig(t)
	raw["nodes"].(map[string]any)["edge"].(map[string]any)["ca_file"] = filepath.Join(t.TempDir(), "absent.pem")
	readWorkflowController(t, raw, false)
}

func TestClusterNodeBoundaryLoadsAndOwnsConfiguration(t *testing.T) {
	raw := workflowControllerConfig(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	path := filepath.Join(root, "node.json")
	cfgFile := nodeFile{Cluster: "fixture", Node: "edge", DSNEnv: raw["dsn_env"].(string), TokenEnv: "ATO_CLUSTER_FIXTURE_NODE",
		Capacity: 2, Repositories: map[ports.RepoAlias]string{"demo": repo},
		listenerPolicy: listenerPolicy{AllowedHosts: []string{"localhost:8765"}, AllowedOrigins: []string{"https://localhost:8765"}, MaxBodyBytes: 2048}}
	data, err := json.Marshal(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	load := func() (map[ports.RepoAlias]ports.Repository, map[string]bool) {
		t.Helper()
		cfg, err := loadNode(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Authority.Pool.Close()
		if cfg.Boundary.MaxBodyBytes != 2048 || !cfg.Boundary.AllowedHosts["localhost:8765"] ||
			!cfg.Boundary.AllowedOrigins["https://localhost:8765"] || cfg.Boundary.Repositories["demo"].Root != repo {
			t.Fatalf("node boundary lost an accepted field")
		}
		return cfg.Boundary.Repositories, cfg.Boundary.AllowedOrigins
	}
	first, origins := load()
	delete(first, "demo")
	delete(origins, "https://localhost:8765")
	load()
}
