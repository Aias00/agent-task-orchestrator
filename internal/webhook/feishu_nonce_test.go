package webhook

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestFeishuSignatureNonceReplayRejected(t *testing.T) {
	now := time.Unix(1760000000, 0)
	a := fixtureFeishu()
	raw := []byte(challengeBody)
	headers := webhooktest.SignNonce(raw, now, "replay-nonce")
	if result, err := a.decode(headers, raw, now); err != nil || result.challenge["challenge"] != `demo"value` {
		t.Fatalf("first signed request failed: %+v %v", result, err)
	}
	if _, err := a.decode(headers, raw, now); err != errUnverified {
		t.Fatalf("replayed signed request was not rejected: %v", err)
	}
	if result, err := a.decode(webhooktest.SignNonce(raw, now, "fresh-nonce"), raw, now); err != nil || result.challenge["challenge"] != `demo"value` {
		t.Fatalf("request with a fresh nonce failed: %+v %v", result, err)
	}
	if result, err := a.decode(webhooktest.SignNonce(raw, now.Add(time.Second), "replay-nonce"), raw, now); err != nil || result.challenge["challenge"] != `demo"value` {
		t.Fatalf("same nonce with a different timestamp failed: %+v %v", result, err)
	}
}

func TestFeishuNonceCacheBoundsAndExpiry(t *testing.T) {
	now := time.Unix(1760000000, 0)
	expires := now.Unix() + int64(signatureSkew/time.Second) + 1
	cache := newFeishuNonceCache(2)
	if err := cache.accept("100", "one", now, expires); err != nil {
		t.Fatalf("first nonce was rejected: %v", err)
	}
	if err := cache.accept("100", "one", now, expires); err != errUnverified {
		t.Fatalf("duplicate nonce got %v, want %v", err, errUnverified)
	}
	if err := cache.accept("100", "two", now, expires); err != nil {
		t.Fatalf("second nonce was rejected: %v", err)
	}
	if err := cache.accept("100", "three", now, expires); err != errReceiverBusy {
		t.Fatalf("full cache got %v, want %v", err, errReceiverBusy)
	}
	later := time.Unix(expires, 0)
	if err := cache.accept("101", "three", later, later.Unix()+int64(signatureSkew/time.Second)+1); err != nil {
		t.Fatalf("expired entries were not pruned: %v", err)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.seen) != 1 {
		t.Fatalf("expected only the live entry after pruning, got %d", len(cache.seen))
	}
}

func TestFeishuIngressNonceReplayAndCapacity(t *testing.T) {
	adapter := fixtureFeishu()
	adapter.nonces = newFeishuNonceCache(1)
	h := newIngress(nil, settings{feishu: adapter})
	raw := []byte(challengeBody)
	now := time.Now()
	send := func(headers http.Header) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, feishuPath, bytes.NewReader(raw))
		req.Header = headers.Clone()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	first := webhooktest.SignNonce(raw, now, "ingress-replay")
	if code := send(first); code != http.StatusOK {
		t.Fatalf("first signed request returned %d, want 200", code)
	}
	if code := send(first); code != http.StatusUnauthorized {
		t.Fatalf("replayed signed request returned %d, want 401", code)
	}
	if code := send(webhooktest.SignNonce(raw, now, "ingress-overflow")); code != http.StatusServiceUnavailable {
		t.Fatalf("full nonce cache returned %d, want 503", code)
	}
}

func TestFeishuSignatureNonceConcurrent(t *testing.T) {
	now := time.Unix(1760000000, 0)
	a := fixtureFeishu()
	raw := []byte(challengeBody)
	headers := webhooktest.SignNonce(raw, now, "concurrent-nonce")
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := a.decode(headers, raw, now); err == nil {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := accepted.Load(); got != 1 {
		t.Fatalf("accepted %d concurrent replays, want 1", got)
	}
}
