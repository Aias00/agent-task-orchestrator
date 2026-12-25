package webhook

import (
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
	if !cache.accept("100", "one", now, expires) {
		t.Fatal("first nonce was rejected")
	}
	if cache.accept("100", "one", now, expires) {
		t.Fatal("duplicate nonce was accepted")
	}
	if !cache.accept("100", "two", now, expires) {
		t.Fatal("second nonce was rejected")
	}
	if cache.accept("100", "three", now, expires) {
		t.Fatal("nonce was accepted after cache became full")
	}
	later := time.Unix(expires, 0)
	if !cache.accept("101", "three", later, later.Unix()+int64(signatureSkew/time.Second)+1) {
		t.Fatal("expired entries were not pruned")
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.seen) != 1 {
		t.Fatalf("expected only the live entry after pruning, got %d", len(cache.seen))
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
