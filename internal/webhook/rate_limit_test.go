package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

type stubAdapter struct {
	msg *message
}

func (s stubAdapter) decode(_ http.Header, _ []byte, _ time.Time) (delivery, error) {
	if s.msg == nil {
		return delivery{}, nil
	}
	copyMsg := *s.msg
	return delivery{message: &copyMsg}, nil
}

func TestWebhookSourceLimiterBlocksBeforeSlots(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	h := &ingress{
		adapters:      map[string]adapter{feishuPath: stubAdapter{}},
		slots:         make(chan struct{}, 1),
		sourceLimiter: newIngressRateLimiter(2, 1.0, 64, func() time.Time { return now }),
		senderLimiter: newIngressRateLimiter(10, 1.0, 64, func() time.Time { return now }),
	}
	// Pre-fill the single global slot so any request reaching the slot check gets 503.
	h.slots <- struct{}{}

	send := func(remoteAddr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, feishuPath, bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// First 2 requests pass source limiter and hit the occupied slot (503).
	for i := range 2 {
		if rec := send("192.0.2.10:5000"); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("request %d: expected 503 from full slot, got %d", i+1, rec.Code)
		}
	}
	// 3rd request from the same IP is rejected with 429 BEFORE touching slots.
	rec := send("192.0.2.10:5001")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 from source limiter before slots, got %d", rec.Code)
	}
	if sec, err := strconv.Atoi(rec.Header().Get("Retry-After")); err != nil || sec < 1 {
		t.Fatalf("expected positive Retry-After header, got %q", rec.Header().Get("Retry-After"))
	}

	// Free the slot: a different source IP succeeds immediately with 200.
	<-h.slots
	if okRec := send("192.0.2.20:5000"); okRec.Code != http.StatusOK {
		t.Fatalf("expected different source IP 200, got %d", okRec.Code)
	}

	// Refilling after 2 seconds restores the throttled IP.
	now = now.Add(2 * time.Second)
	if recovered := send("192.0.2.10:5002"); recovered.Code != http.StatusOK {
		t.Fatalf("expected throttled IP to recover after refill, got %d", recovered.Code)
	}
}

func TestWebhookSenderLimiterIsolatesNoisySender(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	current := &message{provider: "feishu", chat: "oc_chat1", sender: "ou_noisy", id: "om_1"}
	h := &ingress{
		adapters:      map[string]adapter{feishuPath: stubAdapter{msg: current}},
		slots:         make(chan struct{}, 32),
		sourceLimiter: newIngressRateLimiter(100, 10.0, 64, func() time.Time { return now }),
		senderLimiter: newIngressRateLimiter(2, 0.5, 64, func() time.Time { return now }),
	}

	sendAs := func(sender string) *httptest.ResponseRecorder {
		current.sender = sender
		h.adapters[feishuPath] = stubAdapter{msg: current}
		req := httptest.NewRequest(http.MethodPost, feishuPath, bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "192.0.2.50:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for i := range 2 {
		if rec := sendAs("ou_noisy"); rec.Code != http.StatusOK {
			t.Fatalf("noisy sender request %d: expected 200, got %d", i+1, rec.Code)
		}
	}
	throttled := sendAs("ou_noisy")
	if throttled.Code != http.StatusTooManyRequests {
		t.Fatalf("expected noisy sender 429, got %d", throttled.Code)
	}
	if throttled.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on throttled sender")
	}

	// Another sender in the same chat from the same ingress IP is unaffected.
	if other := sendAs("ou_other"); other.Code != http.StatusOK {
		t.Fatalf("expected other sender unaffected (200), got %d", other.Code)
	}

	// After refill window, noisy sender is accepted again.
	now = now.Add(3 * time.Second)
	if recovered := sendAs("ou_noisy"); recovered.Code != http.StatusOK {
		t.Fatalf("expected noisy sender recovered after refill (200), got %d", recovered.Code)
	}
}

func TestWebhookTrustedProxyAndDirectHeaderHandling(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	// Direct connection with no trusted proxies must ignore spoofed forwarding headers.
	direct := &ingress{
		adapters:      map[string]adapter{feishuPath: stubAdapter{}},
		slots:         make(chan struct{}, 8),
		sourceLimiter: newIngressRateLimiter(2, 0.5, 64, func() time.Time { return now }),
		senderLimiter: newIngressRateLimiter(10, 1.0, 64, func() time.Time { return now }),
	}
	for i, spoof := range []string{"203.0.113.1", "203.0.113.2"} {
		req := httptest.NewRequest(http.MethodPost, feishuPath, bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "198.51.100.55:4000"
		req.Header.Set("X-Forwarded-For", spoof)
		req.Header.Set("X-Real-IP", spoof)
		rec := httptest.NewRecorder()
		direct.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("direct request %d: expected 200, got %d", i+1, rec.Code)
		}
	}
	spoofedReq := httptest.NewRequest(http.MethodPost, feishuPath, bytes.NewReader([]byte(`{}`)))
	spoofedReq.RemoteAddr = "198.51.100.55:4001"
	spoofedReq.Header.Set("X-Forwarded-For", "203.0.113.3")
	spoofedRec := httptest.NewRecorder()
	direct.ServeHTTP(spoofedRec, spoofedReq)
	if spoofedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected direct peer throttled (429) despite rotated XFF, got %d", spoofedRec.Code)
	}

	// Behind a configured trusted proxy, distinct forwarded clients are isolated and
	// spoofed leftmost entries cannot evade throttling.
	proxied := &ingress{
		cfg:           settings{trustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}},
		adapters:      map[string]adapter{feishuPath: stubAdapter{}},
		slots:         make(chan struct{}, 8),
		sourceLimiter: newIngressRateLimiter(2, 0.5, 64, func() time.Time { return now }),
		senderLimiter: newIngressRateLimiter(10, 1.0, 64, func() time.Time { return now }),
	}
	sendProxied := func(xff string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, feishuPath, bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "127.0.0.1:41000"
		req.Header.Set("X-Forwarded-For", xff)
		rec := httptest.NewRecorder()
		proxied.ServeHTTP(rec, req)
		return rec
	}
	for i := range 2 {
		if rec := sendProxied("203.0.113.10"); rec.Code != http.StatusOK {
			t.Fatalf("proxied client A request %d: expected 200, got %d", i+1, rec.Code)
		}
	}
	if rec := sendProxied("9.9.9.9, 203.0.113.10"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected proxied client A throttled (429) despite spoofed leftmost XFF, got %d", rec.Code)
	}
	if rec := sendProxied("203.0.113.20"); rec.Code != http.StatusOK {
		t.Fatalf("expected distinct proxied client B unaffected (200), got %d", rec.Code)
	}
	sendRealIP := func(realIP string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, feishuPath, bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "127.0.0.1:42000"
		req.Header.Set("X-Real-IP", realIP)
		rec := httptest.NewRecorder()
		proxied.ServeHTTP(rec, req)
		return rec
	}
	for i := range 2 {
		if rec := sendRealIP("203.0.113.30"); rec.Code != http.StatusOK {
			t.Fatalf("x-real-ip proxied client request %d: expected 200, got %d", i+1, rec.Code)
		}
	}
	if rec := sendRealIP("203.0.113.30"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected x-real-ip proxied client throttled (429), got %d", rec.Code)
	}
	if rec := sendRealIP("203.0.113.31"); rec.Code != http.StatusOK {
		t.Fatalf("expected distinct x-real-ip proxied client unaffected (200), got %d", rec.Code)
	}

	// Validate trusted_proxies parser accepts IP/CIDR/"unix" and rejects invalid input.
	if prefixes, unixOK, err := parseWebhookTrustedProxies([]string{"127.0.0.1", "10.0.0.0/24", "unix"}); err != nil || !unixOK || len(prefixes) != 2 {
		t.Fatalf("expected valid trusted_proxies parsed, got prefixes=%v unix=%v err=%v", prefixes, unixOK, err)
	}
	if _, _, err := parseWebhookTrustedProxies([]string{"not-an-ip"}); err == nil {
		t.Fatal("expected invalid trusted_proxies entry to fail validation")
	}
}

func TestGitHubWebhookServeHTTPDeliveryDedupAndRateLimits(t *testing.T) {
	t.Setenv("ATO_GITHUB_TEST_SECRET", githubTestSecret)
	t.Setenv("ATO_GITHUB_TEST_TOKEN", githubTestToken)
	ghSettings, err := compileGitHub(githubConfig{
		WebhookSecretEnv: "ATO_GITHUB_TEST_SECRET",
		TokenEnv:         "ATO_GITHUB_TEST_TOKEN",
		Repositories: map[string]githubRepoEntry{
			"acme/demo": {
				Repo:    "demo",
				Senders: []string{"alice", "bob"},
				Triggers: githubTriggers{
					IssueLabel: &githubLabelTrigger{Labels: []string{"ato:run"}, Spec: json.RawMessage(githubIssueSpec)},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("compileGitHub: %v", err)
	}
	ghSettings.trustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir stateDir: %v", err)
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatalf("chmod stateDir: %v", err)
	}
	db, err := openStore(context.Background(), stateDir, "http://127.0.0.1:8787/api/v1/tasks", "token-0123456789")
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer db.close()

	recv, err := openGitHubReceiver(db, ghSettings, newSubmitter("http://127.0.0.1:8787/api/v1/tasks", "token-0123456789"), "token-0123456789", "", func() time.Time { return now })
	if err != nil {
		t.Fatalf("openGitHubReceiver: %v", err)
	}
	recv.sourceLimiter = newIngressRateLimiter(3, 0.5, 64, func() time.Time { return now })
	recv.senderLimiter = newIngressRateLimiter(2, 0.5, 64, func() time.Time { return now })

	sendGitHub := func(remoteAddr, xff, deliveryID, sender string, issueNum int) *httptest.ResponseRecorder {
		payload := `{"action":"labeled","repository":{"full_name":"acme/demo"},"sender":{"login":"` + sender + `"},"label":{"name":"ato:run"},"issue":{"number":` + strconv.Itoa(issueNum) + `,"title":"Bug","body":"Details","html_url":"https://github.com/acme/demo/issues/` + strconv.Itoa(issueNum) + `","labels":[{"name":"ato:run"}]}}`
		raw := []byte(payload)
		req := httptest.NewRequest(http.MethodPost, githubPath, bytes.NewReader(raw))
		req.RemoteAddr = remoteAddr
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		req.Header.Set("X-GitHub-Event", "issues")
		req.Header.Set("X-GitHub-Delivery", deliveryID)
		mac := hmac.New(sha256.New, []byte(githubTestSecret))
		mac.Write(raw)
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		rec := httptest.NewRecorder()
		recv.ServeHTTP(rec, req)
		return rec
	}

	countRows := func() int {
		var n int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM github_tasks`).Scan(&n); err != nil {
			t.Fatalf("count github_tasks: %v", err)
		}
		return n
	}

	// 1. Normal signed delivery is admitted.
	if rec := sendGitHub("127.0.0.1:5000", "203.0.113.10", "del-1", "alice", 10); rec.Code != http.StatusOK {
		t.Fatalf("expected normal GitHub delivery 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if n := countRows(); n != 1 {
		t.Fatalf("expected 1 admitted github_tasks row, got %d", n)
	}

	// 2. Duplicate delivery ID is accepted and deduplicated without creating a second row.
	if rec := sendGitHub("127.0.0.1:5001", "203.0.113.10", "del-1", "alice", 10); rec.Code != http.StatusOK {
		t.Fatalf("expected duplicate GitHub delivery 200, got %d", rec.Code)
	}
	if n := countRows(); n != 1 {
		t.Fatalf("expected duplicate delivery to keep 1 github_tasks row, got %d", n)
	}

	// 3. Alice's 3rd request hits sender limiter (burst=2) -> 429 with Retry-After.
	throttledSender := sendGitHub("127.0.0.1:5002", "203.0.113.10", "del-2", "alice", 11)
	if throttledSender.Code != http.StatusTooManyRequests {
		t.Fatalf("expected GitHub sender limiter 429 for alice, got %d", throttledSender.Code)
	}
	if throttledSender.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on GitHub sender 429")
	}

	// 4. 4th request from 203.0.113.10 hits source limiter (burst=3) -> 429 even for bob.
	throttledSource := sendGitHub("127.0.0.1:5003", "203.0.113.10", "del-3", "bob", 12)
	if throttledSource.Code != http.StatusTooManyRequests {
		t.Fatalf("expected GitHub source limiter 429 for 203.0.113.10, got %d", throttledSource.Code)
	}

	// 5. Bob arriving from a different proxied source IP succeeds and admits a second job.
	if rec := sendGitHub("127.0.0.1:5004", "203.0.113.20", "del-3", "bob", 12); rec.Code != http.StatusOK {
		t.Fatalf("expected bob from distinct proxied IP to succeed (200), got %d", rec.Code)
	}
	if n := countRows(); n != 2 {
		t.Fatalf("expected 2 admitted github_tasks rows, got %d", n)
	}
}
