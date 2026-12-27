package webhook

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultWebhookSourceBurst  = 120
	defaultWebhookSourceRate   = 20.0 // tokens per second per source IP + route
	defaultWebhookSenderBurst  = 60
	defaultWebhookSenderRate   = 5.0 // tokens per second per verified sender + chat
	defaultWebhookLimitBuckets = 4096
)

type tokenBucket struct {
	tokens   float64
	lastSeen time.Time
}

type ingressRateLimiter struct {
	burst      float64
	ratePerSec float64
	maxBuckets int
	now        func() time.Time
	mu         sync.Mutex
	buckets    map[string]tokenBucket
}

func newIngressRateLimiter(burst int, ratePerSec float64, maxBuckets int, now func() time.Time) *ingressRateLimiter {
	if burst <= 0 {
		burst = defaultWebhookSenderBurst
	}
	if ratePerSec <= 0 {
		ratePerSec = defaultWebhookSenderRate
	}
	if maxBuckets <= 0 {
		maxBuckets = defaultWebhookLimitBuckets
	}
	if now == nil {
		now = time.Now
	}
	return &ingressRateLimiter{
		burst:      float64(burst),
		ratePerSec: ratePerSec,
		maxBuckets: maxBuckets,
		now:        now,
		buckets:    make(map[string]tokenBucket),
	}
}

func (l *ingressRateLimiter) allow(key string) (time.Duration, bool) {
	if l == nil || key == "" {
		return 0, true
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string]tokenBucket)
	}
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxBuckets {
			l.pruneLocked(now)
			if len(l.buckets) >= l.maxBuckets {
				var oldestKey string
				var oldestTime time.Time
				for k, v := range l.buckets {
					if oldestKey == "" || v.lastSeen.Before(oldestTime) {
						oldestKey, oldestTime = k, v.lastSeen
					}
				}
				if oldestKey != "" {
					delete(l.buckets, oldestKey)
				}
			}
		}
		b = tokenBucket{tokens: l.burst, lastSeen: now}
	} else {
		elapsed := now.Sub(b.lastSeen).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(l.burst, b.tokens+elapsed*l.ratePerSec)
			b.lastSeen = now
		}
	}
	if b.tokens < 1.0 {
		deficit := 1.0 - b.tokens
		wait := time.Duration(math.Ceil((deficit / l.ratePerSec) * float64(time.Second)))
		if wait < time.Second {
			wait = time.Second
		}
		l.buckets[key] = b
		return wait, false
	}
	b.tokens -= 1.0
	l.buckets[key] = b
	return 0, true
}

func (l *ingressRateLimiter) pruneLocked(now time.Time) {
	stale := time.Duration(math.Ceil(l.burst/l.ratePerSec)) * time.Second
	if stale < time.Minute {
		stale = time.Minute
	}
	for k, v := range l.buckets {
		if now.Sub(v.lastSeen) > stale {
			delete(l.buckets, k)
		}
	}
}

func webhookSourceKey(r *http.Request) string {
	addr := strings.TrimSpace(r.RemoteAddr)
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil && h != "" {
		host = h
	}
	if host == "" {
		host = "local"
	}
	return r.URL.Path + ":" + host
}

func writeRateLimitExceeded(w http.ResponseWriter, wait time.Duration) {
	sec := int(math.Ceil(wait.Seconds()))
	if sec < 1 {
		sec = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(sec))
	http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
}
