package http

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func testBrowserService() (*Service, *taskBrowser) {
	cfg := auth.Config{
		AllowedHosts:   map[string]bool{"127.0.0.1:8787": true},
		AllowedOrigins: map[string]bool{"http://127.0.0.1:8787": true},
		MaxBodyBytes:   1 << 20,
		Principals: map[ports.PrincipalID]auth.Principal{
			"alice": {
				Name:      "alice",
				Token:     "alice-secret-token-value",
				Scopes:    map[ports.Scope]bool{ports.ScopeRead: true},
				Authority: ports.LocalAuthority,
				Personal:  true,
			},
			"bob": {
				Name:      "bob",
				Token:     "bob-secret-token-value",
				Scopes:    map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true},
				Authority: ports.LocalAuthority,
				Personal:  true,
			},
		},
	}
	gw := &gateway.Gateway{Backend: gateway.Backend{}}
	svc := &Service{
		Config:  cfg,
		Gateway: gw,
		Ops:     catalog.ServerOperations(ports.LocalAuthority, false),
	}
	b := &taskBrowser{service: svc, sessions: make(map[ports.SHA256]browserSession)}
	return svc, b
}

func TestBrowserPrincipalChecksRequiredScope(t *testing.T) {
	_, b := testBrowserService()
	rec := httptest.NewRecorder()
	alice := b.service.Config.Principals["alice"]
	if !b.login(rec, alice, false) {
		t.Fatal("expected login to succeed")
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 session cookie, got %d", len(cookies))
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/workbench", nil)
	req.AddCookie(cookies[0])

	p, _ := b.principal(req, catalog.ProjectList)
	if p.Name != "alice" {
		t.Fatalf("expected alice for ProjectList, got %q", p.Name)
	}
	p, _ = b.principal(req, ports.OpAnswer)
	if p.Name != "" {
		t.Fatalf("expected read-only alice to be rejected for ScopeHuman op, got %q", p.Name)
	}
}

func TestBrowserSessionQuotaPerPrincipal(t *testing.T) {
	_, b := testBrowserService()
	alice := b.service.Config.Principals["alice"]
	bob := b.service.Config.Principals["bob"]

	var firstCookie, lastCookie *http.Cookie
	for i := 0; i < maxSessionsPerPrincipal+10; i++ {
		rec := httptest.NewRecorder()
		if !b.login(rec, alice, false) {
			t.Fatalf("login %d for alice failed unexpectedly", i)
		}
		c := rec.Result().Cookies()[0]
		if i == 0 {
			firstCookie = c
		}
		lastCookie = c
	}

	b.mu.Lock()
	total := len(b.sessions)
	b.mu.Unlock()
	if total != maxSessionsPerPrincipal {
		t.Fatalf("expected alice capped at %d sessions, got %d", maxSessionsPerPrincipal, total)
	}

	// Oldest cookie was evicted; newest remains valid.
	reqOld := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/workbench", nil)
	reqOld.AddCookie(firstCookie)
	if p, _ := b.principal(reqOld, catalog.ProjectList); p.Name != "" {
		t.Fatalf("expected oldest evicted session to be invalid, got %q", p.Name)
	}
	reqNew := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/workbench", nil)
	reqNew.AddCookie(lastCookie)
	if p, _ := b.principal(reqNew, catalog.ProjectList); p.Name != "alice" {
		t.Fatalf("expected newest session to remain valid, got %q", p.Name)
	}

	// Another principal is unaffected and can still sign in.
	recBob := httptest.NewRecorder()
	if !b.login(recBob, bob, false) {
		t.Fatal("expected bob login to succeed")
	}
	reqBob := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/workbench", nil)
	reqBob.AddCookie(recBob.Result().Cookies()[0])
	if p, _ := b.principal(reqBob, catalog.ProjectList); p.Name != "bob" {
		t.Fatalf("expected bob session to be valid, got %q", p.Name)
	}
}

func TestWorkbenchFormContentTypeWithCharset(t *testing.T) {
	svc, b := testBrowserService()
	// Projects must be nil here so activeSession returns true without a DB;
	// test serveWorkbench directly.
	_ = (*application.Projects)(nil)
	form := url.Values{
		"action":     {"login"},
		"credential": {"alice-secret-token-value"},
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/workbench", strings.NewReader(form.Encode()))
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Origin", "http://127.0.0.1:8787")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	rec := httptest.NewRecorder()
	b.serveWorkbench(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect on login with charset param, got %d body=%s", rec.Code, rec.Body.String())
	}
	if len(rec.Result().Cookies()) != 1 {
		t.Fatalf("expected session cookie after login")
	}
	// Verify REST parseRequest accepts application/json; charset=utf-8 and rejects text/plain.
	rt := catalog.Route{Method: http.MethodPost, Path: "/api/v1/validate", Operation: ports.OpValidate}
	jsonReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/api/v1/validate", bytes.NewBufferString(`{"spec":"ok"}`))
	jsonReq.Header.Set("Content-Type", "application/json; charset=utf-8")
	args, err := svc.parseRequest(jsonReq, rt, nil)
	if err != nil || args["spec"] != "ok" {
		t.Fatalf("expected JSON with charset to parse cleanly, got args=%v err=%v", args, err)
	}
	badReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/api/v1/validate", bytes.NewBufferString(`{"spec":"ok"}`))
	badReq.Header.Set("Content-Type", "text/plain; charset=utf-8")
	if _, err := svc.parseRequest(badReq, rt, nil); err == nil {
		t.Fatalf("expected non-JSON Content-Type to be rejected")
	}
}
