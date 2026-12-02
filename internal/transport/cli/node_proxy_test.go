package cli

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestLoadNodeAuthorityMode(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("ATO_CLUSTER_FIXTURE_TOKEN", strings.Repeat("x", 32))
	t.Setenv("ATO_CLUSTER_FIXTURE_DSN", "postgres://fixture@127.0.0.1:1/fixture?sslmode=disable")
	repo := filepath.Join(root, "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	for _, tc := range []struct {
		name  string
		dsn   string
		url   string
		allow bool
		valid bool
	}{
		{name: "loopback HTTP", url: "http://127.0.0.1:8788", allow: true, valid: true},
		{name: "IPv6 loopback HTTP", url: "http://[::1]:8788", allow: true, valid: true},
		{name: "HTTPS", url: "https://controller.example.invalid", valid: true},
		{name: "direct PostgreSQL", dsn: "ATO_CLUSTER_FIXTURE_DSN", valid: true},
		{name: "both", dsn: "ATO_CLUSTER_FIXTURE_DSN", url: "https://controller.example.invalid"},
		{name: "neither"},
		{name: "HTTP without opt in", url: "http://127.0.0.1:8788"},
		{name: "non-loopback HTTP with opt in", url: "http://192.0.2.1:8788", allow: true},
		{name: "non-loopback HTTPS with opt in", url: "https://controller.example.invalid", allow: true},
		{name: "localhost is not a literal loopback IP", url: "http://localhost:8788", allow: true},
		{name: "URL with user info", url: "https://fixture@controller.example.invalid"},
		{name: "URL with path", url: "https://controller.example.invalid/controller"},
		{name: "URL with a query", url: "https://controller.example.invalid/?"},
		{name: "unconfigured DSN", dsn: "ATO_CLUSTER_FIXTURE_UNUSED_DSN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := nodeFile{Cluster: "fixture", Node: "node-a", DSNEnv: tc.dsn,
				ControllerURL: tc.url, AllowHTTP: tc.allow, TokenEnv: "ATO_CLUSTER_FIXTURE_TOKEN", Capacity: 1,
				Repositories:   map[ports.RepoAlias]string{"fixture": repo},
				listenerPolicy: listenerPolicy{AllowedHosts: []string{"127.0.0.1:8799"}}}
			raw, err := json.Marshal(file)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "node.json")
			if err = os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadNode(t.Context(), path)
			authority := cfg.NodeAuthority()
			if !tc.valid {
				var api *ports.APIError
				if !errors.As(err, &api) || api.Code != ports.ErrInvalidServerConfig || authority != nil {
					t.Fatalf("invalid configuration: authority %T, error %v", authority, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = authority.Close() })
			_, proxy := authority.(*cluster.NodeProxyClient)
			if proxy != (tc.url != "") || authority.ClusterID() != file.Cluster || proxy && cfg.Authority != nil {
				t.Fatalf("authority %T, cluster %s", authority, authority.ClusterID())
			}
			if proxy && (len(cfg.Boundary.CredentialNames) != 1 || cfg.Boundary.CredentialNames[0] != file.TokenEnv) {
				t.Fatal("proxied authority configured unexpected launcher credential names")
			}
		})
	}
}
