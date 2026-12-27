package http

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/web/workbench"
)

func configureProjectCapabilities(g *gateway.Gateway, p *application.Projects) {
	g.Backend.ProjectCommands = p
	g.Backend.ProjectQueries = p
	g.Backend.Workbench = p
	g.Backend.Resources = p
	g.Backend.Automation = p
	g.Backend.Identity = p
}

func TestPrepareBrowserRequestDefaultFormLimit(t *testing.T) {
	post := httptest.NewRequest(http.MethodPost, "/board", strings.NewReader("action=resume"))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	if !prepareBrowserRequest(response, post, 0, true) || post.PostForm.Get("action") != "resume" {
		t.Fatalf("default browser form limit rejected valid POST: %d, %v", response.Code, post.PostForm)
	}
}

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
	b := &taskBrowser{service: svc}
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

func TestBrowserLoginsDoNotConsumeSessionState(t *testing.T) {
	_, b := testBrowserService()
	alice := b.service.Config.Principals["alice"]
	var firstCookie *http.Cookie
	for i := range 513 {
		rec := httptest.NewRecorder()
		if !b.login(rec, alice, false) {
			t.Fatalf("login %d for alice failed unexpectedly", i)
		}
		if i == 0 {
			firstCookie = rec.Result().Cookies()[0]
		}
	}
	if len(b.revoked) != 0 {
		t.Fatal("signing in added a revocation")
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/workbench", nil)
	req.AddCookie(firstCookie)
	if p, _ := b.principal(req, catalog.ProjectList); p.Name != alice.Name {
		t.Fatalf("expected first cookie to remain valid, got %q", p.Name)
	}
}

func TestBrowserRevocationsStayBounded(t *testing.T) {
	svc, _ := testBrowserService()
	configureProjectCapabilities(svc.Gateway, &application.Projects{Repository: &browserProjectRepository{active: true}})
	h := svc.NewHandler()
	alice := svc.Config.Principals["alice"]
	bob := svc.Config.Principals["bob"]

	// Retain a real logged-out cookie for Alice and verify it never becomes valid again.
	aliceLogin := sendBrowserRequest(h, "/workbench", url.Values{"action": {"login"}, "credential": {alice.Token}})
	aliceLoggedOut := browserResponseCookie(t, aliceLogin, "/workbench")
	_ = browserResponseCookie(t, sendBrowserRequest(h, "/workbench", url.Values{"action": {"logout"}}, aliceLoggedOut), "/workbench")
	if w := sendBrowserRequest(h, "/workbench", nil, aliceLoggedOut); w.Code != http.StatusUnauthorized {
		t.Fatalf("logged-out cookie accepted before overflow: %d", w.Code)
	}

	// Have Alice log in and out across the revocation cache capacity; every retained
	// logged-out cookie must remain rejected while a fresh login succeeds.
	_, b := testBrowserService()
	loginCookie := func(p auth.Principal) (*http.Cookie, browserSession) {
		t.Helper()
		rec := httptest.NewRecorder()
		if !b.login(rec, p, false) {
			t.Fatalf("login failed for %s", p.Name)
		}
		cookie := rec.Result().Cookies()[0]
		req := httptest.NewRequest(http.MethodGet, browserTestOrigin+"/workbench", nil)
		req.AddCookie(cookie)
		got, sess := b.principal(req, catalog.ProjectList)
		if got.Name != p.Name {
			t.Fatalf("fresh cookie rejected for %s", p.Name)
		}
		return cookie, sess
	}
	retainedCookie, retainedSess := loginCookie(alice)
	b.revoke(retainedSess)
	bobActiveCookie, _ := loginCookie(bob)

	now := time.Now().Unix()
	b.revoked["expired"] = revokedSession{principal: alice.Name, issuedNS: (now - int64(browserLifetime/time.Second) - 10) * int64(time.Second), expiresAt: now - 1}
	for i := 1; i < maxBrowserRevocations; i++ {
		b.revoked["fill-"+strconv.Itoa(i)] = revokedSession{
			principal: alice.Name,
			issuedNS:  retainedSess.issuedUnixNano() + int64(i),
			expiresAt: retainedSess.ExpiresAt,
		}
	}
	// Trigger compaction by revoking one more Alice session.
	latestCookie, latestSess := loginCookie(alice)
	b.revoke(latestSess)
	if len(b.revoked) > maxBrowserRevocations {
		t.Fatalf("revocation cache exceeded bound: %d > %d", len(b.revoked), maxBrowserRevocations)
	}
	if _, ok := b.revoked["expired"]; ok {
		t.Fatal("expired revocation entry was not pruned")
	}
	// The retained logged-out cookie (even though evicted from the nonce map) must still be rejected via cutoff.
	for _, old := range []*http.Cookie{retainedCookie, latestCookie} {
		req := httptest.NewRequest(http.MethodGet, browserTestOrigin+"/workbench", nil)
		req.AddCookie(old)
		if p, _ := b.principal(req, catalog.ProjectList); p.Name != "" {
			t.Fatal("evicted logged-out cookie became valid again")
		}
	}
	// Bob's unrelated active session must remain untouched by Alice's compaction.
	bobReq := httptest.NewRequest(http.MethodGet, browserTestOrigin+"/workbench", nil)
	bobReq.AddCookie(bobActiveCookie)
	if p, _ := b.principal(bobReq, catalog.ProjectList); p.Name != bob.Name {
		t.Fatal("Alice compaction invalidated Bob's active session")
	}
	// A fresh login for Alice must immediately succeed even in the same second.
	freshCookie, _ := loginCookie(alice)
	freshReq := httptest.NewRequest(http.MethodGet, browserTestOrigin+"/workbench", nil)
	freshReq.AddCookie(freshCookie)
	if p, _ := b.principal(freshReq, catalog.ProjectList); p.Name != alice.Name {
		t.Fatal("fresh login after compaction was rejected")
	}
}

func TestWorkbenchFormContentTypeWithCharset(t *testing.T) {
	svc, b := testBrowserService()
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
	// A zero body limit admits JSON with a charset parameter.
	svc.Config.MaxBodyBytes = 0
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

const (
	browserTestOrigin   = "http://127.0.0.1:8787"
	browserTestTaskPath = "/tasks/task-00000000000000000000000000000001"
	browserTestQuestion = "request-00000000000000000000000000000002"
	browserTestIssue    = "issue-00000000000000000000000000000003"
)

type browserProjectRepository struct {
	ports.ProjectRepository
	ports.ProjectReadTx
	active bool
}

func (repo *browserProjectRepository) Control() ports.TaskControl {
	return ports.TaskControl{Authority: ports.LocalAuthority}
}

func (repo *browserProjectRepository) Read(_ context.Context, read func(ports.ProjectReadTx) error) error {
	return read(repo)
}

func (repo *browserProjectRepository) Identity(id ports.VerifiedIdentity) (ports.PrincipalID, error) {
	if repo.active && id.Issuer == "ato-config" {
		return ports.PrincipalID(id.Subject), nil
	}
	return "", &ports.APIError{Code: ports.ErrNotFound}
}

func (repo *browserProjectRepository) Principal(id ports.PrincipalID) (ports.ProjectPrincipal, error) {
	return ports.ProjectPrincipal{ID: id, Active: repo.active}, nil
}

func (repo *browserProjectRepository) Projects(ports.PrincipalID, ports.WorkspaceID) ([]ports.Project, error) {
	return []ports.Project{}, nil
}

func sendBrowserRequest(handler http.Handler, path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	method := http.MethodGet
	if form != nil {
		method = http.MethodPost
	}
	req := httptest.NewRequest(method, browserTestOrigin+path, strings.NewReader(form.Encode()))
	if form != nil {
		req.Header.Set("Origin", browserTestOrigin)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func browserResponseCookie(t *testing.T, rec *httptest.ResponseRecorder, location string) *http.Cookie {
	t.Helper()
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != location {
		t.Fatalf("expected redirect to %q, got %d %q: %s", location, rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected one Set-Cookie, got %d", len(cookies))
	}
	return cookies[0]
}

func TestBrowserSessionAcrossServices(t *testing.T) {
	first, _ := testBrowserService()
	second, _ := testBrowserService()
	firstRepo := &browserProjectRepository{active: true}
	configureProjectCapabilities(first.Gateway, &application.Projects{Repository: firstRepo})
	configureProjectCapabilities(second.Gateway, &application.Projects{Repository: &browserProjectRepository{active: true}})
	a, b := first.NewHandler(), second.NewHandler()
	alice := first.Config.Principals["alice"]

	login := sendBrowserRequest(a, browserTestTaskPath, url.Values{
		"action": {"login"}, "credential": {alice.Token}, "question_id": {browserTestQuestion},
	})
	cookie := browserResponseCookie(t, login, browserTestTaskPath+"?question="+browserTestQuestion+"#"+browserTestQuestion)
	if cookie.Name != browserCookie || cookie.Path != "/" || cookie.SameSite != http.SameSiteLaxMode || !cookie.HttpOnly || cookie.Secure {
		t.Fatalf("unexpected root session cookie attributes: %+v", cookie)
	}
	if w := sendBrowserRequest(b, "/workbench", nil, cookie); w.Code != http.StatusOK {
		t.Fatalf("second controller rejected the first controller's cookie: %d", w.Code)
	}
	logout := sendBrowserRequest(b, browserTestTaskPath, url.Values{"action": {"logout"}}, cookie)
	deleted := browserResponseCookie(t, logout, browserTestTaskPath)
	if deleted.Name != cookie.Name || deleted.Path != cookie.Path || deleted.MaxAge >= 0 {
		t.Fatalf("logout did not delete the session cookie: %+v", deleted)
	}
	if w := sendBrowserRequest(b, "/workbench", nil, cookie); w.Code != http.StatusUnauthorized {
		t.Fatalf("logout replay on the same controller returned %d", w.Code)
	}
	if w := sendBrowserRequest(a, "/workbench", nil, cookie); w.Code != http.StatusOK {
		t.Fatalf("local logout affected another controller: %d", w.Code)
	}

	alice.Token = "rotated-alice-secret-token"
	first.Config.Principals["alice"] = alice
	if w := sendBrowserRequest(a, "/workbench", nil, cookie); w.Code != http.StatusUnauthorized {
		t.Fatalf("rotated token left the old cookie valid: %d", w.Code)
	}
	login = sendBrowserRequest(a, "/workbench", url.Values{"action": {"login"}, "credential": {alice.Token}})
	cookie = browserResponseCookie(t, login, "/workbench")
	if w := sendBrowserRequest(a, "/workbench", nil, cookie); w.Code != http.StatusOK {
		t.Fatalf("sign-in after rotation returned %d", w.Code)
	}
	firstRepo.active = false
	if w := sendBrowserRequest(a, "/workbench", nil, cookie); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked project identity left the session active: %d", w.Code)
	}
}

func TestBrowserSessionValidation(t *testing.T) {
	_, b := testBrowserService()
	alice := b.service.Config.Principals["alice"]
	rec := httptest.NewRecorder()
	if !b.login(rec, alice, true) {
		t.Fatal("login failed")
	}
	cookie := rec.Result().Cookies()[0]
	if !cookie.Secure {
		t.Fatal("HTTPS login omitted the Secure attribute")
	}
	read := func(value string) (auth.Principal, browserSession) {
		req := httptest.NewRequest(http.MethodGet, browserTestOrigin+"/workbench", nil)
		req.AddCookie(&http.Cookie{Name: cookie.Name, Value: value})
		return b.principal(req, catalog.ProjectList)
	}
	p, session := read(cookie.Value)
	if p.Name != alice.Name || session.ExpiresAt-session.IssuedAt != int64(browserLifetime/time.Second) ||
		cookie.Expires.Unix() != session.ExpiresAt || strings.Contains(cookie.Value, alice.Token) {
		t.Fatal("incorrect signed session")
	}

	payload, signature, _ := strings.Cut(cookie.Value, ".")
	encoded := base64.RawURLEncoding
	signed, err := encoded.DecodeString(signature)
	if err != nil {
		t.Fatal(err)
	}
	signed[0] ^= 1
	if p, _ := read(payload + "." + encoded.EncodeToString(signed)); p.Name != "" {
		t.Fatal("accepted a tampered signature")
	}

	sign := func(t *testing.T, claims browserSession) string {
		t.Helper()
		raw, err := json.Marshal(claims)
		if err != nil {
			t.Fatal(err)
		}
		payload := encoded.EncodeToString(raw)
		return payload + "." + encoded.EncodeToString(browserSessionMAC(payload, alice.Token))
	}
	claims := session
	claims.IssuedAt += 10
	claims.ExpiresAt += 10
	if p, _ := read(sign(t, claims)); p.Name != alice.Name {
		t.Fatal("rejected a session from a controller with small clock skew")
	}

	for _, tt := range []struct {
		name   string
		change func(*browserSession)
	}{
		{"expired", func(s *browserSession) {
			lifetime := int64(browserLifetime / time.Second)
			s.IssuedAt -= lifetime
			s.ExpiresAt -= lifetime
		}},
		{"future issue time", func(s *browserSession) {
			s.IssuedAt += 3600
			s.ExpiresAt += 3600
		}},
		{"wrong lifetime", func(s *browserSession) { s.ExpiresAt++ }},
		{"wrong version", func(s *browserSession) { s.Version++ }},
		{"wrong principal", func(s *browserSession) { s.Principal = "bob" }},
		{"missing nonce", func(s *browserSession) { s.Nonce = "" }},
		{"negative subsecond", func(s *browserSession) { s.IssuedNS = -1 }},
		{"overflow subsecond", func(s *browserSession) { s.IssuedNS = int32(time.Second) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claims := session
			tt.change(&claims)
			if p, _ := read(sign(t, claims)); p.Name != "" {
				t.Fatal("accepted invalid claims")
			}
		})
	}
}

func TestNormalizeBasePath(t *testing.T) {
	maxSeg := "/" + strings.Repeat("a", contract.MaxBasePathSegmentLen)
	overSeg := "/" + strings.Repeat("a", contract.MaxBasePathSegmentLen+1)
	for input, want := range map[string]string{
		"": "", "/": "", "/cluster": "/cluster", "/cluster/": "/cluster", "/ato.v2_~edge-1": "/ato.v2_~edge-1", maxSeg: maxSeg,
	} {
		if got, err := NormalizeBasePath(input); got != want || err != nil {
			t.Errorf("NormalizeBasePath(%q) = %q, %v, want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"cluster", "//", "/cluster//", "/cluster/sub", "/.", "/../", "/%2e%2e", "/bad\\path", "/x y", "/x?y", "/x#y", "/x\n", overSeg} {
		if _, err := NormalizeBasePath(input); err == nil {
			t.Errorf("NormalizeBasePath accepted %q", input)
		}
	}

	// Verify browser login + subsequent GET succeeds at contract.MaxBasePathSegmentLen.
	svc, _ := testBrowserService()
	configureProjectCapabilities(svc.Gateway, &application.Projects{Repository: &browserProjectRepository{active: true}})
	svc.BasePath = maxSeg
	h := svc.NewHandler()
	wbPath := maxSeg + "/workbench"
	login := sendBrowserRequest(h, wbPath, url.Values{"action": {"login"}, "credential": {svc.Config.Principals["alice"].Token}})
	cookie := browserResponseCookie(t, login, wbPath)
	if w := sendBrowserRequest(h, wbPath, nil, cookie); w.Code != http.StatusOK {
		t.Fatalf("login cookie failed at max BasePath length: %d", w.Code)
	}
}

func browserTestBoardAssets(t *testing.T) *ExecutionBoardAssets {
	t.Helper()
	release, err := workbench.Release()
	if err != nil {
		t.Fatal(err)
	}
	assets, err := LoadExecutionBoardAssets(release)
	if err != nil {
		t.Fatal(err)
	}
	return assets
}

func TestBrowserBasePathIsolation(t *testing.T) {
	rootService, _ := testBrowserService()
	clusterService, _ := testBrowserService()
	configureProjectCapabilities(rootService.Gateway, &application.Projects{Repository: &browserProjectRepository{active: true}})
	configureProjectCapabilities(clusterService.Gateway, &application.Projects{Repository: &browserProjectRepository{active: true}})
	clusterService.BasePath = "/cluster/"
	clusterService.Config.ExecutionBoardEnabled = true
	clusterService.ExecutionBoardAssets = browserTestBoardAssets(t)
	root, cluster := rootService.NewHandler(), clusterService.NewHandler()
	const rootPath, clusterPath = "/workbench", "/cluster/workbench"

	if w := sendBrowserRequest(cluster, clusterPath, nil); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `action="/cluster/workbench"`) {
		t.Fatalf("invalid mounted login form: %d %s", w.Code, w.Body)
	}
	for _, path := range []string{rootPath, "/clustered/workbench", "/%63luster/workbench", "/cluster/workbenc%68"} {
		if w := sendBrowserRequest(cluster, path, nil); w.Code != http.StatusNotFound {
			t.Errorf("mounted service handled %q with status %d", path, w.Code)
		}
	}
	if w := sendBrowserRequest(root, rootPath, nil); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `action="/workbench"`) {
		t.Fatalf("invalid root login form: %d %s", w.Code, w.Body)
	}
	const project = "project-00000000000000000000000000000001"
	if w := sendBrowserRequest(cluster, clusterPath+"?project="+project, nil); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `name="project_id" value="`+project+`"`) {
		t.Fatalf("mounted login discarded the project link: %d %s", w.Code, w.Body)
	}

	form := url.Values{"action": {"login"}, "credential": {rootService.Config.Principals["alice"].Token}, "issue_id": {browserTestIssue}}
	rootCookie := browserResponseCookie(t, sendBrowserRequest(root, rootPath, form), rootPath+"?issue="+browserTestIssue)
	form.Set("credential", clusterService.Config.Principals["bob"].Token)
	clusterCookie := browserResponseCookie(t, sendBrowserRequest(cluster, clusterPath, form, rootCookie), clusterPath+"?issue="+browserTestIssue)
	form.Del("issue_id")
	form.Set("project_id", project)
	browserResponseCookie(t, sendBrowserRequest(cluster, clusterPath, form), clusterPath+"?project="+project)
	if rootCookie.Path != "/" || clusterCookie.Path != "/cluster" || rootCookie.Name == clusterCookie.Name {
		t.Fatalf("cookies are not isolated: root %q at %q, cluster %q at %q",
			rootCookie.Name, rootCookie.Path, clusterCookie.Name, clusterCookie.Path)
	}
	copied := *rootCookie
	copied.Name = clusterCookie.Name
	if w := sendBrowserRequest(cluster, clusterPath, nil, &copied); w.Code != http.StatusUnauthorized {
		t.Fatalf("renamed root cookie authenticated on cluster: %d", w.Code)
	}
	copied = *clusterCookie
	copied.Name = rootCookie.Name
	if w := sendBrowserRequest(root, rootPath, nil, &copied); w.Code != http.StatusUnauthorized {
		t.Fatalf("renamed cluster cookie authenticated on root: %d", w.Code)
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	rootURL := &url.URL{Scheme: "http", Host: "127.0.0.1:8787", Path: rootPath}
	clusterURL := &url.URL{Scheme: rootURL.Scheme, Host: rootURL.Host, Path: clusterPath}
	jar.SetCookies(rootURL, []*http.Cookie{rootCookie})
	jar.SetCookies(clusterURL, []*http.Cookie{clusterCookie})
	if cookies := jar.Cookies(rootURL); len(cookies) != 1 || cookies[0].Name != rootCookie.Name {
		t.Fatalf("root cookie jar contains %v", cookies)
	}
	cookies := jar.Cookies(clusterURL)
	if len(cookies) != 2 {
		t.Fatalf("cluster requests should carry both cookies, got %d", len(cookies))
	}
	w := sendBrowserRequest(cluster, clusterPath, nil, cookies...)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "bob") ||
		!strings.Contains(w.Body.String(), `href="/cluster/workbench/board/"`) ||
		strings.Contains(w.Body.String(), "<script") {
		t.Fatalf("invalid mounted workbench: %d %s", w.Code, w.Body)
	}
	for _, script := range []string{"/ui.js", "/delivery.js", "/team.js"} {
		if got := sendBrowserRequest(root, rootPath+script, nil); got.Code != http.StatusNotFound {
			t.Errorf("retired root script %s returned %d", script, got.Code)
		}
		if got := sendBrowserRequest(cluster, clusterPath+script, nil, cookies...); got.Code != http.StatusNotFound {
			t.Errorf("retired mounted script %s returned %d", script, got.Code)
		}
	}
	if w := sendBrowserRequest(cluster, clusterPath+"/board/", nil, cookies...); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `<script type="module" src="/cluster/workbench/board/assets/`) {
		t.Fatalf("mounted React board did not load: %d %s", w.Code, w.Body)
	}
	if w := sendBrowserRequest(cluster, clusterPath+"/api/v1/projects", nil, cookies...); w.Code != http.StatusOK {
		t.Fatalf("mounted workbench API did not authenticate: %d %s", w.Code, w.Body)
	}
	req := httptest.NewRequest(http.MethodGet, browserTestOrigin+"/cluster/api/v1/openapi.json", nil)
	req.Header.Set("Authorization", "Bearer "+clusterService.Config.Principals["bob"].Token)
	w = httptest.NewRecorder()
	cluster.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("mounted REST API did not route: %d %s", w.Code, w.Body)
	}
	var schema struct {
		Data struct {
			Servers []struct{ URL string }
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &schema); err != nil || len(schema.Data.Servers) != 1 || schema.Data.Servers[0].URL != "/cluster" {
		t.Fatalf("mounted OpenAPI server URL is incorrect: %v, %v", schema.Data.Servers, err)
	}

	taskPath := "/cluster" + browserTestTaskPath
	form = url.Values{"action": {"login"}, "credential": {clusterService.Config.Principals["bob"].Token}, "question_id": {browserTestQuestion}}
	if w := sendBrowserRequest(cluster, taskPath+"?question="+browserTestQuestion, nil); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `action="`+taskPath+`"`) {
		t.Fatalf("invalid mounted task login form: %d %s", w.Code, w.Body)
	}
	taskCookie := browserResponseCookie(t, sendBrowserRequest(cluster, taskPath, form), taskPath+"?question="+browserTestQuestion+"#"+browserTestQuestion)
	if taskCookie.Path != clusterCookie.Path || taskCookie.Name != clusterCookie.Name {
		t.Fatalf("task and workbench cookie attributes differ: %+v", taskCookie)
	}
	if w := sendBrowserRequest(cluster, clusterPath, nil, taskCookie); w.Code != http.StatusOK {
		t.Fatalf("mounted workbench rejected the mounted task session: %d", w.Code)
	}
	browserResponseCookie(t, sendBrowserRequest(cluster, taskPath, url.Values{"action": {"logout"}}, taskCookie), taskPath)

	logout := sendBrowserRequest(cluster, clusterPath, url.Values{"action": {"logout"}}, cookies...)
	deleted := browserResponseCookie(t, logout, clusterPath)
	if deleted.Path != clusterCookie.Path || deleted.Name != clusterCookie.Name || deleted.MaxAge >= 0 {
		t.Fatalf("logout did not delete the cluster cookie: %+v", deleted)
	}
	if w := sendBrowserRequest(cluster, clusterPath, nil, cookies...); w.Code != http.StatusUnauthorized {
		t.Fatalf("mounted workbench accepted a replay after logout: %d", w.Code)
	}
	jar.SetCookies(clusterURL, []*http.Cookie{deleted})
	rootCookies := jar.Cookies(rootURL)
	if w := sendBrowserRequest(root, rootPath, nil, rootCookies...); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), "alice") || !strings.Contains(w.Body.String(), "执行看板未启用。") ||
		strings.Contains(w.Body.String(), `href="/workbench/board/"`) || !strings.Contains(w.Body.String(), `value="logout"`) {
		t.Fatalf("standalone shell with the board disabled: %d %s", w.Code, w.Body)
	}
	if w := sendBrowserRequest(root, rootPath+"/board/", nil, rootCookies...); w.Code != http.StatusNotFound {
		t.Fatalf("disabled board returned %d", w.Code)
	}
}

func TestMountedTaskPageLinks(t *testing.T) {
	task := ports.TaskID("task-00000000000000000000000000000001")
	parent := ports.TaskID("task-00000000000000000000000000000002")
	member := ports.TaskID("task-00000000000000000000000000000003")
	run := ports.RunID("run-00000000000000000000000000000004")
	generation := ports.Generation(2)
	view := &presentation.TaskSurface{
		Task: presentation.TaskSurfaceRow{
			ID: task, Parent: &parent, DependsOn: []presentation.TaskDependency{{Task: member}},
			Actions: []presentation.TaskSurfaceAction{{Name: "resume"}},
		},
		AcceptanceProgress: &presentation.TaskAcceptanceProgress{Passed: 0, Total: 1},
		Members: []presentation.TaskSurfaceRow{{ID: member, Parent: &task, Run: &run, Generation: &generation, TimelineRun: &run,
			Progress: &presentation.TaskProgress{Stage: "verify", Step: "checks", Attempt: 2, ChildProcess: "running"}}},
	}
	for _, base := range []string{"", "/cluster"} {
		w := httptest.NewRecorder()
		renderTaskPage(w, http.StatusOK, taskPageData{BasePath: base, ID: task, Principal: "alice", View: view})
		body := w.Body.String()
		for _, id := range []ports.TaskID{task, parent, member} {
			link := `href="` + base + "/tasks/" + string(id) + `"`
			if !strings.Contains(body, link) {
				t.Errorf("missing rendered link %q", link)
			}
		}
		memberLink := `href="` + base + "/tasks/" + string(member) + `"`
		if strings.Count(body, memberLink) != 2 {
			t.Errorf("expected links for both the member and dependency at %q", memberLink)
		}
		action := `action="` + base + browserTestTaskPath + `"`
		if !strings.Contains(body, action) || !strings.Contains(body, `value="resume"`) {
			t.Errorf("missing rendered task form at %q", action)
		}
		link := `href="` + base + "/tasks/" + string(member) + "?run_id=" + string(run) + `"`
		progress := `id="progress-` + string(member) + "-" + string(run) + `-2-verify-checks-2"`
		if !strings.Contains(body, link) || strings.Count(body, progress) != 1 ||
			!strings.Contains(body, "子任务已验收 <strong>0 / 1</strong>") || !strings.Contains(body, "verify · checks") {
			t.Errorf("rendered page lost its run-bound step or independent acceptance count: %s", body)
		}
		settled := *view
		settled.Members = []presentation.TaskSurfaceRow{view.Members[0]}
		settled.Members[0].Progress = &presentation.TaskProgress{State: "settled", Source: "run_ledger"}
		w = httptest.NewRecorder()
		renderTaskPage(w, http.StatusOK, taskPageData{BasePath: base, ID: task, Principal: "alice", View: &settled})
		body = w.Body.String()
		if !strings.Contains(body, link) || !strings.Contains(body, "运行已结算") || !strings.Contains(body, "状态（父任务记录）") ||
			strings.Contains(body, "当前步骤未知") || strings.Contains(body, "子进程") || strings.Contains(body, "verify · checks") {
			t.Errorf("rendered page lost the settlement or showed live activity: %s", body)
		}
	}
}

type browserTimelineQueries struct {
	ports.TaskQueries
	trace func(ports.Caller, ports.TraceRequest) (ports.TraceView, error)
}

func (q browserTimelineQueries) Trace(_ context.Context, c ports.Caller, req ports.TraceRequest) (ports.TraceView, error) {
	return q.trace(c, req)
}

func TestTaskTimelineLoginRetainsHistoricalRun(t *testing.T) {
	const run ports.RunID = "run-00000000000000000000000000000002"
	const cursor = "fixture-historical-page"
	svc, b := testBrowserService()
	svc.BasePath, b.basePath = "/cluster", "/cluster"
	path := svc.BasePath + browserTestTaskPath
	query := url.Values{"run_id": {string(run)}, "page_cursor": {cursor}}
	location := path + "?" + query.Encode()
	principal := svc.Config.Principals["alice"]
	now := time.Now().Add(-time.Minute)
	raw, err := json.Marshal(browserSession{
		Version: browserSessionVersion, Principal: principal.Name, BasePath: svc.BasePath,
		IssuedAt: now.Add(-browserLifetime).Unix(), ExpiresAt: now.Unix(), Nonce: "fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	expired := b.sessionCookie(false)
	expired.Value = payload + "." + base64.RawURLEncoding.EncodeToString(browserSessionMAC(payload, principal.Token))
	calls, allowed := 0, true
	svc.Gateway.Backend.Projector = presentation.New()
	svc.Gateway.Backend.Queries = browserTimelineQueries{trace: func(c ports.Caller, req ports.TraceRequest) (ports.TraceView, error) {
		calls++
		if c.Principal != principal.Name || req.Target.TaskID != "task-00000000000000000000000000000001" ||
			req.Timeline == nil || req.Timeline.RunID == nil || *req.Timeline.RunID != run ||
			req.Timeline.PageCursor == nil || *req.Timeline.PageCursor != cursor {
			t.Fatalf("incorrect historical trace request: %+v %+v", c, req)
		}
		if !allowed {
			return ports.TraceView{}, &ports.APIError{Code: ports.ErrForbidden}
		}
		return ports.TraceView{Timeline: &ports.TimelinePage{Version: ports.TimelineVersion,
			TaskID: req.Target.TaskID, RunID: req.Timeline.RunID, Events: []ports.TimelineEvent{}}}, nil
	}}
	h := svc.NewHandler()
	hasTarget := func(w *httptest.ResponseRecorder) bool {
		body := w.Body.String()
		return strings.Contains(body, `name="run_id" value="`+string(run)+`"`) &&
			strings.Contains(body, `name="page_cursor" value="`+cursor+`"`)
	}
	if w := sendBrowserRequest(h, location, nil, expired); w.Code != http.StatusUnauthorized || !hasTarget(w) || calls != 0 {
		t.Fatalf("expired session lost its return target or read the timeline: %d %s", w.Code, w.Body)
	}
	form := url.Values{"action": {"login"}, "credential": {"invalid"}, "run_id": {string(run)}, "page_cursor": {cursor}}
	if w := sendBrowserRequest(h, path, form, expired); w.Code != http.StatusUnauthorized || !hasTarget(w) || calls != 0 {
		t.Fatalf("failed login lost its return target: %d %s", w.Code, w.Body)
	}
	form.Set("credential", principal.Token)
	login := sendBrowserRequest(h, path, form, expired)
	cookie := browserResponseCookie(t, login, location)
	if w := sendBrowserRequest(h, location, nil, cookie); w.Code != http.StatusOK || calls != 1 ||
		!strings.Contains(w.Body.String(), "运行时间线") || !strings.Contains(w.Body.String(), string(run)) {
		t.Fatalf("login did not reopen the historical timeline: %d %s", w.Code, w.Body)
	}
	allowed = false
	if w := sendBrowserRequest(h, location, nil, cookie); w.Code != http.StatusForbidden || calls != 2 {
		t.Fatalf("redirected timeline did not reauthorize: %d %s", w.Code, w.Body)
	}
	form.Set("run_id", "//outside.invalid")
	if w := sendBrowserRequest(h, path, form, expired); w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
		t.Fatalf("invalid timeline target accepted: %d %s", w.Code, w.Body)
	}
}
