package integrationtests

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/telemetry"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestDeploymentHardeningStatelessMultiControllerAndColocation(t *testing.T) {
	f := newLocal(t)
	wb := newIssueWorkbench(t, f)
	f.seed(t, taskOne, "", f.repo)

	sharedCfg := f.cfg
	sharedCfg.AllowedHosts = map[string]bool{"127.0.0.1:8765": true}
	sharedCfg.AllowedOrigins = map[string]bool{"http://127.0.0.1:8765": true}

	ops := catalog.ServerOperations(ports.LocalAuthority, false)
	svcA := &rest.Service{Config: sharedCfg, Gateway: f.gw, Ops: ops, MCPPath: "/mcp", Role: "standalone"}
	svcB := &rest.Service{Config: sharedCfg, Gateway: f.gw, Ops: ops, MCPPath: "/mcp", Role: "standalone"}
	svcCluster := &rest.Service{Config: sharedCfg, Gateway: f.gw, Ops: ops, MCPPath: "/mcp", BasePath: "/cluster", Role: "cluster"}
	handlerA := svcA.NewHandler()
	handlerB := svcB.NewHandler()
	handlerCluster := svcCluster.NewHandler()

	operator := sharedCfg.Principals["fixture"]
	other := sharedCfg.Principals["other-tenant"]

	postForm := func(h http.Handler, path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+path, strings.NewReader(form.Encode()))
		req.Header.Set("Origin", "http://127.0.0.1:8765")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	get := func(h http.Handler, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765"+path, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Login on controller A and immediately access /workbench and /tasks/{id} on independent controller B.
	loginA := postForm(handlerA, "/workbench", url.Values{"action": {"login"}, "credential": {operator.Token}})
	if loginA.Code != http.StatusSeeOther || loginA.Header().Get("Location") != "/workbench" {
		t.Fatalf("controller A login failed: %d loc=%q body=%s", loginA.Code, loginA.Header().Get("Location"), loginA.Body)
	}
	cookieA := loginA.Result().Cookies()[0]
	if w := get(handlerB, "/workbench", cookieA); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), string(operator.Name)) {
		t.Fatalf("controller B rejected controller A stateless session: %d", w.Code)
	}
	if w := get(handlerB, "/tasks/"+string(taskOne), cookieA); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), string(taskOne)) {
		t.Fatalf("controller B task page rejected controller A stateless session: %d", w.Code)
	}

	// 2. Colocated /cluster service issues an isolated cookie scoped to /cluster without colliding with root.
	loginCluster := postForm(handlerCluster, "/cluster/workbench", url.Values{"action": {"login"}, "credential": {other.Token}}, cookieA)
	if loginCluster.Code != http.StatusSeeOther || loginCluster.Header().Get("Location") != "/cluster/workbench" {
		t.Fatalf("cluster login failed: %d loc=%q", loginCluster.Code, loginCluster.Header().Get("Location"))
	}
	cookieCluster := loginCluster.Result().Cookies()[0]
	if cookieCluster.Path != "/cluster" || cookieCluster.Name == cookieA.Name {
		t.Fatalf("colocated cluster cookie not isolated: name=%q path=%q vs root name=%q path=%q",
			cookieCluster.Name, cookieCluster.Path, cookieA.Name, cookieA.Path)
	}
	if w := get(handlerCluster, "/cluster/workbench", cookieA, cookieCluster); w.Code != http.StatusOK ||
		strings.Contains(w.Body.String(), `href="/cluster/workbench/board/"`) ||
		!strings.Contains(w.Body.String(), `action="/cluster/workbench"`) {
		t.Fatalf("mounted cluster workbench missing /cluster prefix: %d %s", w.Code, w.Body)
	}
	if w := get(handlerCluster, "/cluster/tasks/"+string(taskOne), cookieCluster); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `action="/cluster/tasks/`+string(taskOne)+`"`) {
		t.Fatalf("mounted cluster task page missing /cluster prefix: %d", w.Code)
	}

	// 3. Logout on controller B revokes locally without affecting root vs cluster isolation.
	logoutB := postForm(handlerB, "/workbench", url.Values{"action": {"logout"}}, cookieA)
	if logoutB.Code != http.StatusSeeOther {
		t.Fatalf("logout failed: %d", logoutB.Code)
	}
	if w := get(handlerB, "/workbench", cookieA); w.Code != http.StatusUnauthorized {
		t.Fatalf("controller B accepted logged-out cookie: %d", w.Code)
	}

	// 4. Token rotation invalidates previously signed cookies on all controllers immediately.
	rotated := operator
	rotated.Token = "rotated-operator-credential-value"
	svcA.Config.Principals[operator.Name] = rotated
	svcB.Config.Principals[operator.Name] = rotated
	if w := get(handlerA, "/workbench", cookieA); w.Code != http.StatusUnauthorized {
		t.Fatalf("controller A accepted cookie after token rotation: %d", w.Code)
	}
	_ = wb
}

func TestDeploymentHardeningMetricsAndAccessLog(t *testing.T) {
	f := newLocal(t)
	f.gw.Backend.Health = f.queries
	cfg := f.cfg
	cfg.AllowedHosts = map[string]bool{"127.0.0.1:8765": true}
	cfg.Principals = map[ports.PrincipalID]auth.Principal{
		"reader": {
			Name:      "reader",
			Token:     "reader-secret-bearer-token",
			Scopes:    map[ports.Scope]bool{ports.ScopeRead: true},
			Repos:     map[ports.RepoAlias]bool{"demo": true},
			Authority: ports.LocalAuthority,
		},
		"maintainer": {
			Name:      "maintainer",
			Token:     "maintainer-secret-bearer-token",
			Scopes:    map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeMaintain: true},
			Repos:     map[ports.RepoAlias]bool{"demo": true},
			Authority: ports.LocalAuthority,
		},
	}

	var logBuf bytes.Buffer
	reg := telemetry.NewRegistry()
	svc := &rest.Service{
		Config:    cfg,
		Gateway:   f.gw,
		Ops:       catalog.ServerOperations(ports.LocalAuthority, false),
		BasePath:  "/cluster",
		Role:      "cluster",
		Telemetry: reg,
	}
	svc.AccessLog = svc.NewAccessLogger(&logBuf)
	h := svc.NewHandler()

	doGet := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765"+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Unauthenticated -> 401
	if w := doGet("/cluster/metrics", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /metrics returned %d, want 401", w.Code)
	}
	// ScopeRead -> 403
	if w := doGet("/cluster/metrics", "reader-secret-bearer-token"); w.Code != http.StatusForbidden {
		t.Fatalf("read-only /metrics returned %d, want 403", w.Code)
	}
	// Authenticated /health -> 200
	if w := doGet("/cluster/health", "reader-secret-bearer-token"); w.Code != http.StatusOK {
		t.Fatalf("/cluster/health returned %d, want 200: %s", w.Code, w.Body)
	}
	// ScopeMaintain -> 200 Prometheus text 0.0.4
	w := doGet("/cluster/metrics", "maintainer-secret-bearer-token")
	if w.Code != http.StatusOK {
		t.Fatalf("maintainer /metrics returned %d, want 200: %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	body := w.Body.String()
	for _, want := range []string{
		`ato_auth_rejections_total{code="AUTH_REQUIRED",role="cluster"} 1`,
		`ato_auth_rejections_total{code="FORBIDDEN",role="cluster"} 1`,
		`ato_http_requests_total{operation="health",role="cluster",status_class="2xx"} 1`,
		`ato_http_requests_total{operation="metrics",role="cluster",status_class="4xx"} 2`,
		`ato_process_uptime_seconds `,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q:\n%s", want, body)
		}
	}

	// Verify access logs contain valid JSON lines with zero credentials leaked.
	rawLog := logBuf.String()
	for _, secret := range []string{"reader-secret-bearer-token", "maintainer-secret-bearer-token", "Bearer"} {
		if strings.Contains(rawLog, secret) {
			t.Fatalf("secret %q leaked into access log:\n%s", secret, rawLog)
		}
	}
	lines := strings.Split(strings.TrimSpace(rawLog), "\n")
	if len(lines) < 4 {
		t.Fatalf("expected at least 4 access log lines, got %d:\n%s", len(lines), rawLog)
	}
	for _, line := range lines {
		var ev telemetry.AccessEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid JSON access log line %q: %v", line, err)
		}
		if ev.Role != "cluster" {
			t.Errorf("expected role=cluster, got %q in %q", ev.Role, line)
		}
	}
}

func TestDeploymentHardeningLocalCLIParentValidateAndSubmit(t *testing.T) {
	f := newLocal(t)
	codec, raw := configureAdmission(t, f)
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	parents, err := sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, parents.Close()) })

	trust := host.LocalTrust{Rows: f.store, Parents: parents, Repos: map[ports.RepoAlias]ports.Repository{"demo": f.repo}}
	parentSvc := parent.Service{Authority: parents, Auth: trust}
	f.app.Authorization = trust
	f.app.Parent = &application.ParentCommands{Local: f.app, Service: parentSvc}

	input := decode[map[string]json.RawMessage](t, raw)
	delete(input, "worktree")
	input["repo"], err = json.Marshal(f.repo.Root)
	must(t, err)
	input["max_parallel"] = json.RawMessage("1")
	worker := input["worker_contract"]
	input["children"], err = json.Marshal([]any{
		map[string]any{"child_key": "child-a", "depends_on": []string{}, "worker_contract": worker},
	})
	must(t, err)
	rawParentSpec, err := json.Marshal(input)
	must(t, err)

	// Local CLI validation with LocalRepoPath (no RepoAlias) must validate parent specs.
	src := ports.SpecSource{RawSpec: rawParentSpec, LocalRepoPath: f.repo.Root}
	receipt, err := f.app.Validate(f.ctx, auth.LocalCaller(), src)
	must(t, err)
	if receipt.Parent == nil || receipt.Parent.Digest == "" {
		t.Fatalf("expected validated ParentDefinition, got %+v", receipt)
	}
	if receipt.Parent.Spec.Repo.Alias != "" {
		t.Fatalf("expected empty Repo.Alias for local CLI spec, got %q", receipt.Parent.Spec.Repo.Alias)
	}

	// Local CLI parent submission with empty Repo.Alias must succeed.
	adm := ports.ParentAdmission{
		Request: ports.RequestIntent{
			Caller:    auth.LocalCaller(),
			Operation: ports.OpSubmit,
			Key:       "submit-local-parent-fixture-01",
			Arguments: rawParentSpec,
			Digest:    contract.SHA256(rawParentSpec),
		},
		Definition: *receipt.Parent,
		Origin:     ports.SubmissionOrigin{Kind: "cli"},
	}
	sub, err := parentSvc.Submit(f.ctx, adm)
	must(t, err)
	if sub.Task.ID == "" {
		t.Fatalf("expected parent task ID, got %+v", sub)
	}

	// Remote caller with empty Repo.Alias must still be rejected by authorization.
	remoteAdm := adm
	remoteAdm.Request.Caller = ports.Caller{Principal: "fixture", Origin: ports.OriginREST, Authority: ports.LocalAuthority}
	remoteAdm.Request.Key = "submit-remote-parent-fixture-02"
	if _, err := parentSvc.Submit(f.ctx, remoteAdm); err == nil {
		t.Fatal("expected remote parent submit without repo alias to be rejected")
	}
}
