package webhook

import (
	"bytes"
	"net/http"
	"net/http/httptest"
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
