package http

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func newLoginLimitTestBrowser(t *testing.T, now *time.Time, cfg LoginRateLimit) (*taskBrowser, auth.Principal) {
	t.Helper()
	alice := auth.Principal{
		Name:      "alice",
		Token:     "alice-valid-token-for-login-rate-limit-tests-0123456",
		Authority: ports.LocalAuthority,
		Personal:  true,
		Scopes:    map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true},
	}
	svc := &Service{
		Config: auth.Config{
			Principals:            map[ports.PrincipalID]auth.Principal{alice.Name: alice},
			AllowedHosts:          map[string]bool{"127.0.0.1:8765": true},
			AllowedOrigins:        map[string]bool{"http://127.0.0.1:8765": true},
			MaxBodyBytes:          32 << 10,
			ExecutionBoardEnabled: true,
		},
		Gateway:        &gateway.Gateway{},
		LoginRateLimit: cfg,
	}
	b := &taskBrowser{
		service: svc,
		limiter: newLoginRateLimiter(cfg, func() time.Time { return *now }),
	}
	return b, alice
}

func makeLoginPost(remoteAddr, credential string) *http.Request {
	form := url.Values{"action": {"login"}, "credential": {credential}}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/workbench", strings.NewReader(form.Encode()))
	req.Host = "127.0.0.1:8765"
	req.RemoteAddr = remoteAddr
	req.Header.Set("Origin", "http://127.0.0.1:8765")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	_ = req.ParseForm()
	return req
}

func TestBrowserLoginRateLimitsRepeatedFailures(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	b, alice := newLoginLimitTestBrowser(t, &now, LoginRateLimit{
		MaxFailures: 3,
		Window:      time.Minute,
		BaseLockout: 10 * time.Second,
		MaxLockout:  time.Minute,
		MaxEntries:  64,
	})

	for i := range 3 {
		rec := httptest.NewRecorder()
		status := b.handleBrowserLogin(rec, makeLoginPost("10.0.0.1:1234", "wrong-token"), browserSession{}, false, ports.OpTaskSurface)
		if status != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, status)
		}
	}

	// 4th attempt from same IP must be throttled with 429 and Retry-After.
	rec := httptest.NewRecorder()
	status := b.handleBrowserLogin(rec, makeLoginPost("10.0.0.1:4321", alice.Token), browserSession{}, false, ports.OpTaskSurface)
	if status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after exceeding max failures, got %d", status)
	}
	retryAfter, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if err != nil || retryAfter < 1 {
		t.Fatalf("expected positive Retry-After header, got %q", rec.Header().Get("Retry-After"))
	}

	// Different source IP is unaffected and succeeds.
	otherRec := httptest.NewRecorder()
	if status := b.handleBrowserLogin(otherRec, makeLoginPost("10.0.0.2:1234", alice.Token), browserSession{}, false, ports.OpTaskSurface); status != http.StatusOK {
		t.Fatalf("expected other IP login 200, got %d", status)
	}

	// Advancing past lockout restores login and resets counter on success.
	now = now.Add(11 * time.Second)
	okRec := httptest.NewRecorder()
	if status := b.handleBrowserLogin(okRec, makeLoginPost("10.0.0.1:9999", alice.Token), browserSession{}, false, ports.OpTaskSurface); status != http.StatusOK {
		t.Fatalf("expected login to recover after lockout, got %d", status)
	}

	// The first failure alone would return 401 even with a stale counter.
	// A successful login must restore the entire allowance.
	for i := range 3 {
		rec := httptest.NewRecorder()
		status := b.handleBrowserLogin(rec, makeLoginPost("10.0.0.1:9999", "wrong"), browserSession{}, false, ports.OpTaskSurface)
		if status != http.StatusUnauthorized {
			t.Fatalf("attempt %d after reset: expected 401, got %d", i+1, status)
		}
	}
	rec = httptest.NewRecorder()
	if status := b.handleBrowserLogin(rec, makeLoginPost("10.0.0.1:9999", alice.Token), browserSession{}, false, ports.OpTaskSurface); status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after consuming the restored allowance, got %d", status)
	}
}

func TestBoardLoginRateLimitsRepeatedFailures(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	b, _ := newLoginLimitTestBrowser(t, &now, LoginRateLimit{
		MaxFailures: 2,
		Window:      time.Minute,
		BaseLockout: 15 * time.Second,
		MaxLockout:  time.Minute,
	})

	postBoard := func(remoteAddr string) *httptest.ResponseRecorder {
		form := url.Values{"action": {"login"}, "credential": {"bad-credential"}}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/workbench/board/", strings.NewReader(form.Encode()))
		req.Host = "127.0.0.1:8765"
		req.RemoteAddr = remoteAddr
		req.Header.Set("Origin", "http://127.0.0.1:8765")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		b.serveBoard(rec, req)
		return rec
	}

	for i := range 2 {
		if rec := postBoard("10.0.0.9:1111"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("board attempt %d: expected 401, got %d", i+1, rec.Code)
		}
	}
	throttled := postBoard("10.0.0.9:2222")
	if throttled.Code != http.StatusTooManyRequests {
		t.Fatalf("expected board login 429 after limit, got %d", throttled.Code)
	}
	if throttled.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 board login")
	}
}

func TestBrowserLoginTrustedProxyIsolatesClients(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	b, alice := newLoginLimitTestBrowser(t, &now, LoginRateLimit{
		MaxFailures: 2,
		Window:      time.Minute,
		BaseLockout: 10 * time.Second,
		MaxLockout:  time.Minute,
	})
	b.service.TrustUnixSocketProxy = true
	b.service.Config.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

	sendProxied := func(remoteAddr, xff, cred string) *httptest.ResponseRecorder {
		req := makeLoginPost(remoteAddr, cred)
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		status := b.handleBrowserLogin(rec, req, browserSession{}, false, ports.OpTaskSurface)
		rec.Code = status
		return rec
	}

	// Behind a Unix-socket proxy (RemoteAddr "@"), client A fails twice and is throttled.
	for i := range 2 {
		if rec := sendProxied("@", "203.0.113.10", "bad"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("uds client A attempt %d: expected 401, got %d", i+1, rec.Code)
		}
	}
	// Spoofing a leftmost X-Forwarded-For hop cannot bypass client A's throttle.
	if rec := sendProxied("@", "1.2.3.4, 203.0.113.10", alice.Token); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected spoofed leftmost XFF to remain throttled (429), got %d", rec.Code)
	}
	// Client B through the same Unix-socket proxy is unaffected.
	if rec := sendProxied("@", "203.0.113.20", alice.Token); rec.Code != http.StatusOK {
		t.Fatalf("expected distinct client B behind UDS proxy to succeed (200), got %d", rec.Code)
	}

	// Behind a configured trusted TCP proxy (127.0.0.1/32), trusted hops are peeled right-to-left.
	for i := range 2 {
		if rec := sendProxied("127.0.0.1:41000", "9.9.9.9, 198.51.100.7, 127.0.0.1", "bad"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("tcp proxy client C attempt %d: expected 401, got %d", i+1, rec.Code)
		}
	}
	if rec := sendProxied("127.0.0.1:41001", "8.8.8.8, 198.51.100.7", alice.Token); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected client C behind trusted TCP proxy throttled (429), got %d", rec.Code)
	}
	if rec := sendProxied("127.0.0.1:41002", "198.51.100.8", alice.Token); rec.Code != http.StatusOK {
		t.Fatalf("expected distinct client D behind trusted TCP proxy to succeed (200), got %d", rec.Code)
	}
}

func TestBrowserLoginTrustedProxyUsesXRealIP(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	b, alice := newLoginLimitTestBrowser(t, &now, LoginRateLimit{
		MaxFailures: 2,
		Window:      time.Minute,
		BaseLockout: 10 * time.Second,
		MaxLockout:  time.Minute,
	})
	b.service.TrustUnixSocketProxy = true

	sendProxied := func(realIP, cred string) int {
		req := makeLoginPost("@", cred)
		if realIP != "" {
			req.Header.Set("X-Real-IP", realIP)
		}
		rec := httptest.NewRecorder()
		return b.handleBrowserLogin(rec, req, browserSession{}, false, ports.OpTaskSurface)
	}

	for i := range 2 {
		if status := sendProxied("203.0.113.30", "bad"); status != http.StatusUnauthorized {
			t.Fatalf("x-real-ip client attempt %d: expected 401, got %d", i+1, status)
		}
	}
	if status := sendProxied("203.0.113.30", alice.Token); status != http.StatusTooManyRequests {
		t.Fatalf("expected x-real-ip client throttled (429), got %d", status)
	}
	if status := sendProxied("203.0.113.31", alice.Token); status != http.StatusOK {
		t.Fatalf("expected distinct x-real-ip client to succeed (200), got %d", status)
	}
}

func TestBrowserLoginDirectConnectionIgnoresSpoofedHeaders(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	b, alice := newLoginLimitTestBrowser(t, &now, LoginRateLimit{
		MaxFailures: 2,
		Window:      time.Minute,
		BaseLockout: 10 * time.Second,
		MaxLockout:  time.Minute,
	})

	// Direct untrusted peer rotates X-Forwarded-For and X-Real-IP on every request;
	// headers must be ignored and throttling must still key on RemoteAddr.
	for i, spoof := range []string{"203.0.113.1", "203.0.113.2"} {
		req := makeLoginPost("198.51.100.42:55000", "wrong")
		req.Header.Set("X-Forwarded-For", spoof)
		req.Header.Set("X-Real-IP", spoof)
		rec := httptest.NewRecorder()
		if status := b.handleBrowserLogin(rec, req, browserSession{}, false, ports.OpTaskSurface); status != http.StatusUnauthorized {
			t.Fatalf("direct attempt %d: expected 401, got %d", i+1, status)
		}
	}
	req := makeLoginPost("198.51.100.42:55001", alice.Token)
	req.Header.Set("X-Forwarded-For", "203.0.113.3")
	req.Header.Set("X-Real-IP", "203.0.113.3")
	rec := httptest.NewRecorder()
	if status := b.handleBrowserLogin(rec, req, browserSession{}, false, ports.OpTaskSurface); status != http.StatusTooManyRequests {
		t.Fatalf("expected direct connection throttled (429) despite spoofed headers, got %d", status)
	}
}
