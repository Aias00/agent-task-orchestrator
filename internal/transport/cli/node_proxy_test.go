package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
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

type stubClusterServeAuthority struct {
	cluster.NodeAuthorityBackend
	clusterID  ports.ClusterID
	heartbeats int
}

func (s *stubClusterServeAuthority) ClusterID() ports.ClusterID { return s.clusterID }
func (s *stubClusterServeAuthority) Close() error               { return nil }
func (s *stubClusterServeAuthority) RecordNodeHeartbeat(context.Context, ports.NodeObservation) error {
	s.heartbeats++
	return nil
}

func TestClusterServeHandlerMountsNodeAuthorityProxy(t *testing.T) {
	token := strings.Repeat("n", 32)
	initial := auth.Config{
		AllowedHosts: map[string]bool{"ctrl.internal:8788": true},
		MaxBodyBytes: 65536,
	}
	store := auth.NewConfigStore(initial)
	backend := &stubClusterServeAuthority{clusterID: "fixture"}
	apiHits := 0
	api := nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		apiHits++
		w.WriteHeader(nethttp.StatusTeapot)
	})
	h, proxy, err := clusterServeHandler(backend, map[ports.NodeID]cluster.NodeEndpoint{
		"node-a": {URL: "https://node-a.internal:8799", Token: token},
	}, store, api, "/cluster")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	binding := ports.NodeBinding{Cluster: "fixture", Node: "node-a", Instance: "inst-1"}
	args, err := json.Marshal(struct {
		Observation ports.NodeObservation `json:"observation"`
	}{Observation: ports.NodeObservation{Binding: binding}})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(struct {
		Protocol  int               `json:"protocol"`
		Binding   ports.NodeBinding `json:"node_binding"`
		Operation string            `json:"operation"`
		Arguments json.RawMessage   `json:"arguments"`
	}{Protocol: 1, Binding: binding, Operation: "record_node_heartbeat", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, host string) int {
		r := httptest.NewRequest(nethttp.MethodPost, "https://"+host+path, bytes.NewReader(body))
		r.Host = host
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if code := post(cluster.NodeAuthorityPath, "ctrl.internal:8788"); code != nethttp.StatusOK {
		t.Fatalf("root node authority route: HTTP %d", code)
	}
	if code := post("/cluster"+cluster.NodeAuthorityPath, "ctrl.internal:8788"); code != nethttp.StatusOK {
		t.Fatalf("base-path prefixed node authority route: HTTP %d", code)
	}
	if backend.heartbeats != 2 {
		t.Fatalf("expected 2 heartbeats, got %d", backend.heartbeats)
	}
	// Reload allowed_hosts via ConfigStore and confirm NodeProxyHandler adopts it immediately.
	if _, err := store.Reload(t.Context(), func(context.Context) (auth.Config, error) {
		return auth.Config{
			AllowedHosts: map[string]bool{"ctrl-next.internal:8788": true},
			MaxBodyBytes: 65536,
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if code := post(cluster.NodeAuthorityPath, "ctrl.internal:8788"); code != nethttp.StatusForbidden {
		t.Fatalf("old host after reload: HTTP %d", code)
	}
	if code := post(cluster.NodeAuthorityPath, "ctrl-next.internal:8788"); code != nethttp.StatusOK {
		t.Fatalf("new host after reload: HTTP %d", code)
	}
	// Non-authority requests pass through to the cluster API handler untouched.
	req := httptest.NewRequest(nethttp.MethodGet, "https://ctrl-next.internal:8788/cluster/health", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != nethttp.StatusTeapot || apiHits != 1 {
		t.Fatalf("api passthrough: code=%d hits=%d", w.Code, apiHits)
	}
}
