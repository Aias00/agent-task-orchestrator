package http

import (
	"math"
	"net"
	"net/http"
	"net/netip"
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

func (b *taskBrowser) loginClientKey(r *http.Request) string {
	var trusted []netip.Prefix
	trustUnix := false
	if b.service != nil {
		trustUnix = b.service.TrustUnixSocketProxy
		cfg := b.service.requestConfig(r.Context())
		if cfg.TrustUnixSocketProxy {
			trustUnix = true
		}
		switch {
		case len(b.service.TrustedProxyCIDRs) == 0:
			trusted = cfg.TrustedProxies
		case len(cfg.TrustedProxies) == 0:
			trusted = b.service.TrustedProxyCIDRs
		default:
			trusted = make([]netip.Prefix, 0, len(b.service.TrustedProxyCIDRs)+len(cfg.TrustedProxies))
			trusted = append(trusted, b.service.TrustedProxyCIDRs...)
			trusted = append(trusted, cfg.TrustedProxies...)
		}
	}
	return loginClientKey(r, trusted, trustUnix)
}

func loginClientKey(r *http.Request, trustedProxies []netip.Prefix, trustUnixSocket bool) string {
	addr := strings.TrimSpace(r.RemoteAddr)
	fallback := "local"
	trustedPeer := false
	if addr == "" || addr == "@" {
		if addr == "@" {
			fallback = "@"
		}
		trustedPeer = trustUnixSocket
	} else {
		host := addr
		if h, _, err := net.SplitHostPort(addr); err == nil && h != "" {
			host = h
		}
		if peer, err := parseClientAddr(host); err == nil {
			fallback = peer.String()
			trustedPeer = matchesTrustedProxy(peer, trustedProxies)
		} else {
			fallback = host
		}
	}
	if !trustedPeer {
		return fallback
	}
	if forwarded := forwardedClientAddr(r.Header, trustedProxies); forwarded.IsValid() {
		return forwarded.String()
	}
	return fallback
}

func parseClientAddr(raw string) (netip.Addr, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, net.InvalidAddrError("empty")
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Unmap(), nil
	}
	if host, _, err := net.SplitHostPort(s); err == nil && host != "" {
		addr, err := netip.ParseAddr(host)
		if err == nil {
			return addr.Unmap(), nil
		}
	}
	return netip.Addr{}, net.InvalidAddrError(s)
}

func matchesTrustedProxy(addr netip.Addr, trusted []netip.Prefix) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// forwardedClientAddr resolves the client IP from trusted proxy headers by
// walking X-Forwarded-For right-to-left and stopping at the rightmost address
// outside trustedProxies (defeating client-spoofed leftmost entries).
func forwardedClientAddr(h http.Header, trustedProxies []netip.Prefix) netip.Addr {
	var hops []string
	for _, line := range h.Values("X-Forwarded-For") {
		for _, part := range strings.Split(line, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				hops = append(hops, trimmed)
			}
		}
	}
	var leftmostTrusted netip.Addr
	validChain := len(hops) > 0
	for i := len(hops) - 1; i >= 0; i-- {
		addr, err := parseClientAddr(hops[i])
		if err != nil {
			validChain = false
			break
		}
		if !matchesTrustedProxy(addr, trustedProxies) {
			return addr
		}
		leftmostTrusted = addr
	}
	if len(hops) > 0 {
		if validChain && leftmostTrusted.IsValid() {
			return leftmostTrusted
		}
		return netip.Addr{}
	}
	if vals := h.Values("X-Real-IP"); len(vals) == 1 {
		if addr, err := parseClientAddr(vals[0]); err == nil {
			return addr
		}
	}
	return netip.Addr{}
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
