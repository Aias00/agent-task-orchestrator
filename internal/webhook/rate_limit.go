package webhook

import (
	"errors"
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

func parseWebhookTrustedProxies(entries []string) ([]netip.Prefix, bool, error) {
	if len(entries) > 64 {
		return nil, false, errors.New("trusted_proxies accepts at most 64 entries")
	}
	var prefixes []netip.Prefix
	trustUnix := false
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return nil, false, errors.New("trusted_proxies entries must be IP addresses, CIDRs, or \"unix\"")
		}
		if entry == "unix" {
			trustUnix = true
			continue
		}
		if strings.Contains(entry, "/") {
			p, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, false, errors.New("trusted_proxies contains an invalid CIDR")
			}
			addr := p.Addr().Unmap()
			bits := p.Bits()
			if p.Addr().Is4In6() {
				bits -= 96
				if bits < 0 {
					return nil, false, errors.New("trusted_proxies contains an invalid CIDR")
				}
			}
			prefixes = append(prefixes, netip.PrefixFrom(addr, bits).Masked())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, false, errors.New("trusted_proxies contains an invalid IP address")
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, trustUnix, nil
}

func parseWebhookAddr(raw string) (netip.Addr, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, net.InvalidAddrError("empty")
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Unmap(), nil
	}
	if host, _, err := net.SplitHostPort(s); err == nil && host != "" {
		if addr, err := netip.ParseAddr(host); err == nil {
			return addr.Unmap(), nil
		}
	}
	return netip.Addr{}, net.InvalidAddrError(s)
}

func matchesWebhookTrustedProxy(addr netip.Addr, trusted []netip.Prefix) bool {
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

func forwardedWebhookAddr(h http.Header, trusted []netip.Prefix) netip.Addr {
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
		addr, err := parseWebhookAddr(hops[i])
		if err != nil {
			validChain = false
			break
		}
		if !matchesWebhookTrustedProxy(addr, trusted) {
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
		if addr, err := parseWebhookAddr(vals[0]); err == nil {
			return addr
		}
	}
	return netip.Addr{}
}

func webhookSourceKey(r *http.Request, trustedProxies []netip.Prefix, trustUnixSocket bool) string {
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
		if peer, err := parseWebhookAddr(host); err == nil {
			fallback = peer.String()
			trustedPeer = matchesWebhookTrustedProxy(peer, trustedProxies)
		} else {
			fallback = host
		}
	}
	if trustedPeer {
		if forwarded := forwardedWebhookAddr(r.Header, trustedProxies); forwarded.IsValid() {
			return r.URL.Path + ":" + forwarded.String()
		}
	}
	return r.URL.Path + ":" + fallback
}

func writeRateLimitExceeded(w http.ResponseWriter, wait time.Duration) {
	sec := int(math.Ceil(wait.Seconds()))
	if sec < 1 {
		sec = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(sec))
	http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
}
