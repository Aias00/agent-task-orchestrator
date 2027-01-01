package http

import (
	"context"
	"errors"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

const rotatedBrowserToken = "fixture-rotated-personal-token-now"

type reloadHealth struct{}

func (reloadHealth) Health(context.Context, ports.Caller) (ports.HealthView, error) {
	return ports.HealthView{Status: "ready"}, nil
}

func reloadHealthStatus(h http.Handler, host, origin, token string) int {
	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code
}

func rotatedConfig(store *auth.ConfigStore) auth.Config {
	cfg := store.Current()
	cfg.Principals = maps.Clone(cfg.Principals)
	p := cfg.Principals["alice"]
	p.Token = rotatedBrowserToken
	cfg.Principals["alice"] = p
	return cfg
}

func TestReloadRotatesBearerAndBrowserCredentials(t *testing.T) {
	svc, _ := testBrowserService()
	svc.Gateway.Backend.Health = reloadHealth{}
	configureProjectCapabilities(svc.Gateway, &application.Projects{Repository: &browserProjectRepository{active: true}})
	store := auth.NewConfigStore(svc.Config)
	svc.ConfigSource = store.Current
	h := svc.NewHandler()
	old := svc.Config.Principals["alice"].Token
	bearer := func(token string, want int) {
		t.Helper()
		if got := reloadHealthStatus(h, "127.0.0.1:8787", browserTestOrigin, token); got != want {
			t.Fatalf("bearer response = %d, want %d", got, want)
		}
	}
	login := func(token string) *http.Cookie {
		t.Helper()
		form := url.Values{"action": {"login"}, "credential": {token}}
		return browserResponseCookie(t, sendBrowserRequest(h, browserTestTaskPath, form), browserTestTaskPath)
	}
	session := func(cookie *http.Cookie, want int) {
		t.Helper()
		if w := sendBrowserRequest(h, "/workbench", nil, cookie); w.Code != want {
			t.Fatalf("browser session response = %d, want %d", w.Code, want)
		}
	}
	bearer(old, http.StatusOK)
	cookie := login(old)
	session(cookie, http.StatusOK)

	rejected := errors.New("fixture validation failed")
	if v, err := store.Reload(t.Context(), func(context.Context) (auth.Config, error) {
		return rotatedConfig(store), rejected
	}); v != 1 || err != rejected {
		t.Fatalf("invalid candidate returned version %d and error %v", v, err)
	}
	bearer(old, http.StatusOK)
	bearer(rotatedBrowserToken, http.StatusUnauthorized)
	session(cookie, http.StatusOK)

	if v, err := store.Reload(t.Context(), func(context.Context) (auth.Config, error) {
		return rotatedConfig(store), nil
	}); v != 2 || err != nil {
		t.Fatalf("valid candidate returned version %d and error %v", v, err)
	}
	bearer(rotatedBrowserToken, http.StatusOK)
	bearer(old, http.StatusUnauthorized)
	session(cookie, http.StatusUnauthorized)
	session(login(rotatedBrowserToken), http.StatusOK)
}

type reloadIngress struct {
	ports.IngressStore
	entered chan struct{}
	resume  chan struct{}
}

func (i reloadIngress) StartIngress(ctx context.Context, _ ports.IngressAttempt) error {
	close(i.entered)
	<-i.resume
	return nil
}

func (reloadIngress) FinishIngress(context.Context, ports.IngressAttempt) error { return nil }

type reloadQueries struct {
	ports.TaskQueries
}

func (reloadQueries) Validate(context.Context, ports.Caller, ports.SpecSource) (ports.ValidationReceipt, error) {
	return ports.ValidationReceipt{}, nil
}

func TestInFlightRequestUsesPinnedPolicyAndBodyLimit(t *testing.T) {
	svc, _ := testBrowserService()
	svc.Config.Principals["alice"].Scopes[ports.ScopeControl] = true
	store := auth.NewConfigStore(svc.Config)
	svc.ConfigSource = store.Current
	ingress := reloadIngress{entered: make(chan struct{}), resume: make(chan struct{})}
	var once sync.Once
	unblock := func() { once.Do(func() { close(ingress.resume) }) }
	defer unblock()
	svc.Gateway.Backend.Health = reloadHealth{}
	svc.Gateway.Backend.Codec = contract.Codec{}
	svc.Gateway.Backend.Queries = reloadQueries{}
	h := svc.NewHandler()

	old := svc.Config.Principals["alice"].Token
	const newHost, newOrigin = "new.test", "https://new.test"
	request := func(origin, token string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, origin+"/api/v1/validate", strings.NewReader(
			`{"repo":"demo","spec":{"text":"`+strings.Repeat("a", 2048)+`"}}`))
		req.ContentLength = -1
		req.Header.Set("Origin", origin)
		req.Header.Set("Authorization", "Bearer "+token)
		return req
	}
	baseline := httptest.NewRecorder()
	h.ServeHTTP(baseline, request(browserTestOrigin, old))
	if baseline.Code != http.StatusOK {
		t.Fatalf("original policy rejected the request: %d %s", baseline.Code, baseline.Body)
	}
	svc.Gateway.Backend.Ingress = ingress
	req := request(browserTestOrigin, old)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(w, req)
	}()
	select {
	case <-ingress.entered:
	case <-done:
		t.Fatalf("request finished before reaching the reload barrier with status %d", w.Code)
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach the reload barrier")
	}
	next := rotatedConfig(store)
	next.AllowedHosts = map[string]bool{newHost: true}
	next.AllowedOrigins = map[string]bool{newOrigin: true}
	next.MaxBodyBytes = 1024
	store.Swap(next)
	for _, check := range []struct {
		host, origin, token string
		want                int
	}{
		{"127.0.0.1:8787", "", rotatedBrowserToken, http.StatusForbidden},
		{newHost, browserTestOrigin, rotatedBrowserToken, http.StatusForbidden},
		{newHost, newOrigin, old, http.StatusUnauthorized},
		{newHost, newOrigin, rotatedBrowserToken, http.StatusOK},
	} {
		if code := reloadHealthStatus(h, check.host, check.origin, check.token); code != check.want {
			t.Errorf("new request returned %d, want %d", code, check.want)
		}
	}
	unblock()
	select {
	case <-done:
		// The pinned body limit still admits the original payload. Its
		// projection must pass the current generation before release.
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"STALE_REQUEST"`) || !strings.Contains(w.Body.String(), `"data":null`) {
			t.Fatalf("in-flight request returned %d: %s", w.Code, w.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not finish")
	}
	svc.Gateway.Backend.Ingress = nil
	limited := httptest.NewRecorder()
	h.ServeHTTP(limited, request(newOrigin, rotatedBrowserToken))
	if limited.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("reloaded limit returned %d: %s", limited.Code, limited.Body)
	}
}

func TestMCPReloadUsesNewPrincipalAndScopes(t *testing.T) {
	svc, _ := testBrowserService()
	svc.MCPPath = "/mcp"
	store := auth.NewConfigStore(svc.Config)
	svc.ConfigSource = store.Current
	h := svc.NewHandler()
	list := func(token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, browserTestOrigin+"/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	old := svc.Config.Principals["alice"].Token
	if w := list(old); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"name":"ato_stop"`) {
		t.Fatalf("read-only tools list returned %d: %s", w.Code, w.Body)
	}
	next := rotatedConfig(store)
	principal := next.Principals["alice"]
	delete(next.Principals, "alice")
	principal.Name = "new-operator"
	principal.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}
	next.Principals[principal.Name] = principal
	store.Swap(next)
	if w := list(old); w.Code != http.StatusUnauthorized {
		t.Fatalf("retired MCP principal returned %d", w.Code)
	}
	if w := list(rotatedBrowserToken); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"name":"ato_stop"`) {
		t.Fatalf("reloaded tools list returned %d: %s", w.Code, w.Body)
	}
}

func TestMCPBuildFailurePreservesActiveHandler(t *testing.T) {
	svc := &Service{MCPPath: "/mcp"}
	reject := true
	var builds int
	build := func(_ *gateway.Gateway, cfg auth.Config, _ bool) (http.Handler, error) {
		builds++
		if reject {
			return nil, errors.New("fixture build failure")
		}
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(cfg.StdioPrincipal))
		}), nil
	}
	h := svc.wrapMCP(http.NotFoundHandler(), build)
	request := func(path string, name ports.PrincipalID, status int, body string) {
		t.Helper()
		ctx := auth.WithConfig(t.Context(), auth.Config{StdioPrincipal: name})
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status || w.Body.String() != body {
			t.Fatalf("%s for %s returned %d %q, want %d %q", path, name, w.Code, w.Body, status, body)
		}
	}
	const unavailable = "MCP service unavailable\n"
	request("/mcp", "first", http.StatusServiceUnavailable, unavailable)
	request("/rest", "first", http.StatusNotFound, "404 page not found\n")
	reject = false
	request("/mcp", "first", http.StatusOK, "first")
	reject = true
	request("/mcp", "second", http.StatusServiceUnavailable, unavailable)
	request("/mcp", "first", http.StatusOK, "first")
	reject = false
	request("/mcp", "second", http.StatusOK, "second")
	if builds != 4 {
		t.Fatalf("built MCP handler %d times, want 4", builds)
	}
}

type stallReloadQueries struct {
	ports.TaskQueries
	ports.Authorizer
	fire  func()
	count int
}

func (q *stallReloadQueries) Authorize(ctx context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if r.Task == nil {
		return ports.AuthorizedScope{}, nil
	}
	return ports.AuthorizedScope{Task: &ports.TaskBinding{ID: r.Task.TaskID, Kind: ports.StandaloneTask}}, nil
}

func (q *stallReloadQueries) Evidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	q.count++
	if q.fire != nil {
		q.fire()
	}
	return ports.EvidenceView{Target: ports.TaskBinding{ID: req.Target.TaskID, Kind: ports.StandaloneTask}, Section: *req.Section, Document: []byte(`{"stall_diagnosis":{"category":"unknown"},"takeover_text":"only-authorized-projection"}`)}, nil
}

func TestStallPolicyReloadDuringRead(t *testing.T) {
	for _, kind := range []string{"read", "repository", "member", "mcp"} {
		t.Run(kind, func(t *testing.T) {
			svc, _ := testBrowserService()
			svc.MCPPath = "/mcp"
			store := auth.NewConfigStore(svc.Config)
			svc.ConfigSource = store.Current
			q := &stallReloadQueries{}
			svc.Gateway.Backend.Queries = q
			svc.Gateway.Backend.Authorizer = q
			svc.Gateway.Backend.Projector = presentation.New()
			h := svc.NewHandler()
			call := func(token string) string {
				t.Helper()
				const root = "task-00000000000000000000000000000001"
				path := browserTestOrigin + "/api/v1/tasks/" + root + "/evidence?section=stall_diagnosis"
				if kind == "member" {
					path += "&child_task_id=task-00000000000000000000000000000002"
				}
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if kind == "mcp" {
					req = httptest.NewRequest(http.MethodPost, browserTestOrigin+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ato_evidence","arguments":{"task_id":"`+root+`","section":"stall_diagnosis"}}}`))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Accept", "application/json, text/event-stream")
				}
				req.Header.Set("Authorization", "Bearer "+token)
				res := httptest.NewRecorder()
				h.ServeHTTP(res, req)
				return res.Body.String()
			}
			initial := svc.Config.Principals["alice"].Token
			if got := call(initial); !strings.Contains(got, "only-authorized-projection") {
				t.Fatal("initial read: " + got)
			}
			q.fire = func() {
				next := store.Current()
				next.Principals = maps.Clone(next.Principals)
				p := next.Principals["alice"]
				if kind == "read" {
					p.Scopes = map[ports.Scope]bool{}
				} else {
					p.Repos = map[ports.RepoAlias]bool{"different": true}
				}
				next.Principals["alice"] = p
				store.Swap(next)
			}
			if got := call(initial); q.count != 2 || strings.Contains(got, "only-authorized-projection") || !strings.Contains(got, "FORBIDDEN") {
				t.Fatalf("revocation %d %s", q.count, got)
			}
			q.fire = nil
			if kind == "read" {
				if got := call(initial); strings.Contains(got, "only-authorized-projection") || q.count != 2 {
					t.Fatal("read permission persisted after reload")
				}
			}
			store.Swap(svc.Config)
			if got := call(initial); q.count != 3 || !strings.Contains(got, "only-authorized-projection") {
				t.Fatal("reload " + got)
			}
		})
	}
}
