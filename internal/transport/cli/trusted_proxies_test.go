package cli

import (
	"net/netip"
	"testing"
)

func TestListenerPolicyTrustedProxiesValidation(t *testing.T) {
	base := listenerPolicy{
		AllowedHosts: []string{"127.0.0.1:8765"},
		MaxBodyBytes: 32 << 10,
	}

	valid := base
	valid.TrustedProxies = []string{"127.0.0.1", "10.0.0.0/24", "::1", "unix"}
	cfg, err := valid.boundary()
	if err != nil {
		t.Fatalf("expected valid trusted_proxies, got error: %v", err)
	}
	if !cfg.TrustUnixSocketProxy {
		t.Fatal("expected unix entry to set TrustUnixSocketProxy")
	}
	if len(cfg.TrustedProxies) != 3 {
		t.Fatalf("expected 3 parsed prefixes, got %d", len(cfg.TrustedProxies))
	}
	if !cfg.TrustedProxies[0].Contains(netip.MustParseAddr("127.0.0.1")) {
		t.Fatalf("expected loopback prefix to match 127.0.0.1, got %v", cfg.TrustedProxies[0])
	}

	for _, bad := range [][]string{{""}, {"not-an-ip"}, {"10.0.0.1/99"}} {
		invalid := base
		invalid.TrustedProxies = bad
		if _, err := invalid.boundary(); err == nil {
			t.Fatalf("expected error for invalid trusted_proxies=%v", bad)
		}
	}
}
