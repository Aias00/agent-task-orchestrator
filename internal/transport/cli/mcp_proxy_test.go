package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/socketdir"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestMCPDiscoveryThroughHostPreservingUnixProxy(t *testing.T) {
	dir := socketdir.New(t)
	requireServiceUnixBind(t, dir)
	socket := filepath.Join(dir, "http.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	const host = "controller.example.invalid:8443"
	reader := auth.Principal{Name: "reader", Token: "synthetic-test-token", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
	service := rest.Service{Gateway: &gateway.Gateway{}, MCPPath: "/mcp", Config: auth.Config{
		AllowedHosts: map[string]bool{host: true}, MaxBodyBytes: 1 << 20,
		Principals: map[ports.PrincipalID]auth.Principal{reader.Name: reader},
	}}
	server := &http.Server{Handler: service.NewHandler()}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	t.Cleanup(func() {
		server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})

	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	proxy := &httputil.ReverseProxy{Transport: transport, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme = "http"
		r.Out.URL.Host = "backend.invalid"
		r.Out.Host = r.In.Host
	}}
	for _, tc := range []struct {
		host   string
		status int
	}{{host, http.StatusOK}, {"controller.example.invalid", http.StatusForbidden}} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://"+tc.host+"/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", "Bearer "+reader.Token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		res := httptest.NewRecorder()
		proxy.ServeHTTP(res, req)
		cancel()
		if res.Code != tc.status {
			t.Fatalf("host %s got %d: %s", tc.host, res.Code, res.Body)
		}
		if tc.status == http.StatusOK {
			var reply struct {
				Result struct{ Tools []struct{ Name string } }
			}
			if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil || len(reply.Result.Tools) == 0 {
				t.Fatalf("missing MCP discovery result: %s (%v)", res.Body, err)
			}
		}
	}
}
