package http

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
	defaultLoginMaxFailures = 10
	defaultLoginWindow      = 5 * time.Minute
	defaultLoginBaseLockout = 2 * time.Second
	defaultLoginMaxLockout  = 5 * time.Minute
	defaultLoginMaxEntries  = 4096
)

// LoginRateLimit configures bounded browser login failure throttling.
// Zero values fall back to conservative defaults.
type LoginRateLimit struct {
	MaxFailures int
	Window      time.Duration
	BaseLockout time.Duration
	MaxLockout  time.Duration
	MaxEntries  int
}

func (c LoginRateLimit) withDefaults() LoginRateLimit {
	if c.MaxFailures <= 0 {
		c.MaxFailures = defaultLoginMaxFailures
	}
	if c.Window <= 0 {
		c.Window = defaultLoginWindow
	}
	if c.BaseLockout <= 0 {
		c.BaseLockout = defaultLoginBaseLockout
	}
	if c.MaxLockout <= 0 {
		c.MaxLockout = defaultLoginMaxLockout
	}
	if c.MaxEntries <= 0 {
		c.MaxEntries = defaultLoginMaxEntries
	}
	return c
}

type loginLimitEntry struct {
	failures     int
	windowStart  time.Time
	blockedUntil time.Time
	lastSeen     time.Time
}

type loginRateLimiter struct {
	cfg     LoginRateLimit
	now     func() time.Time
	mu      sync.Mutex
	entries map[string]loginLimitEntry
}

func newLoginRateLimiter(cfg LoginRateLimit, now func() time.Time) *loginRateLimiter {
	if now == nil {
		now = time.Now
	}
	return &loginRateLimiter{
		cfg:     cfg.withDefaults(),
		now:     now,
		entries: make(map[string]loginLimitEntry),
	}
}

func loginClientKey(r *http.Request) string {
	addr := strings.TrimSpace(r.RemoteAddr)
	if addr == "" {
		return "local"
	}
	if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
		return host
	}
	return addr
}

func (l *loginRateLimiter) allow(key string) (time.Duration, bool) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.entries[key]
	if !ok {
		return 0, true
	}
	if entry.blockedUntil.After(now) {
		return entry.blockedUntil.Sub(now), false
	}
	if now.Sub(entry.windowStart) > l.cfg.Window {
		delete(l.entries, key)
	}
	return 0, true
}

func (l *loginRateLimiter) recordFailure(key string) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = make(map[string]loginLimitEntry)
	}
	entry := l.entries[key]
	if entry.windowStart.IsZero() || now.Sub(entry.windowStart) > l.cfg.Window {
		entry = loginLimitEntry{windowStart: now}
	}
	entry.failures++
	entry.lastSeen = now
	if entry.failures >= l.cfg.MaxFailures {
		shift := min(entry.failures-l.cfg.MaxFailures, 8)
		lockout := l.cfg.BaseLockout << shift
		if lockout > l.cfg.MaxLockout || lockout <= 0 {
			lockout = l.cfg.MaxLockout
		}
		entry.blockedUntil = now.Add(lockout)
	}
	if _, exists := l.entries[key]; !exists && len(l.entries) >= l.cfg.MaxEntries {
		l.pruneLocked(now)
		if len(l.entries) >= l.cfg.MaxEntries {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range l.entries {
				if oldestKey == "" || v.lastSeen.Before(oldestTime) {
					oldestKey, oldestTime = k, v.lastSeen
				}
			}
			if oldestKey != "" {
				delete(l.entries, oldestKey)
			}
		}
	}
	l.entries[key] = entry
}

func (l *loginRateLimiter) reset(key string) {
	l.mu.Lock()
	delete(l.entries, key)
	l.mu.Unlock()
}

func (l *loginRateLimiter) pruneLocked(now time.Time) {
	for k, v := range l.entries {
		if !v.blockedUntil.After(now) && now.Sub(v.windowStart) > l.cfg.Window {
			delete(l.entries, k)
		}
	}
}

func writeRetryAfter(w http.ResponseWriter, d time.Duration) {
	sec := int(math.Ceil(d.Seconds()))
	if sec < 1 {
		sec = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(sec))
}
