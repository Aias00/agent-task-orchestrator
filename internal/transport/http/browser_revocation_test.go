package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func newRevocationTestService(t *testing.T, revocationPath string) *Service {
	t.Helper()
	alice := auth.Principal{
		Name:      "alice",
		Token:     "alice-secret-token-for-revocation-tests-0123456789",
		Authority: ports.LocalAuthority,
		Personal:  true,
		Scopes:    map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true},
	}
	return &Service{
		Config: auth.Config{
			Principals: map[ports.PrincipalID]auth.Principal{alice.Name: alice},
		},
		Gateway:               &gateway.Gateway{},
		BrowserRevocationPath: revocationPath,
	}
}

func mintTestCookie(t *testing.T, b *taskBrowser, p auth.Principal) (*http.Cookie, browserSession) {
	t.Helper()
	rec := httptest.NewRecorder()
	if !b.login(rec, p, false) {
		t.Fatal("login failed")
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	req := httptest.NewRequest(http.MethodGet, "/workbench", nil)
	req.AddCookie(cookies[0])
	gotP, session := b.principal(req, "")
	if gotP.Name != p.Name {
		t.Fatalf("expected principal %q before logout, got %q", p.Name, gotP.Name)
	}
	return cookies[0], session
}

func TestBrowserRevocationPersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	svc1 := newRevocationTestService(t, path)
	b1 := newTaskBrowser(svc1, "")
	alice := svc1.Config.Principals["alice"]

	cookie, session := mintTestCookie(t, b1, alice)
	b1.revoke(session)

	req := httptest.NewRequest(http.MethodGet, "/workbench", nil)
	req.AddCookie(cookie)
	if got, _ := b1.principal(req, ""); got.Name != "" {
		t.Fatalf("expected revoked cookie rejected before restart, got %q", got.Name)
	}

	// Simulate a full service restart with a brand new Service and taskBrowser.
	svc2 := newRevocationTestService(t, path)
	b2 := newTaskBrowser(svc2, "")
	if got, _ := b2.principal(req, ""); got.Name != "" {
		t.Fatalf("expected revoked cookie to stay rejected after restart, got %q", got.Name)
	}

	// Fresh login after restart must still work.
	freshCookie, _ := mintTestCookie(t, b2, alice)
	freshReq := httptest.NewRequest(http.MethodGet, "/workbench", nil)
	freshReq.AddCookie(freshCookie)
	if got, _ := b2.principal(freshReq, ""); got.Name != "alice" {
		t.Fatalf("expected fresh login accepted after restart, got %q", got.Name)
	}
}

func TestBrowserRevocationPrunesExpiredAndCompactsCutoff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	now := time.Now().Unix()
	cutNS := time.Now().Add(-time.Second).UnixNano()

	err := saveBrowserRevocations(path, map[string]revokedSession{
		"expired-nonce": {principal: "alice", issuedNS: now*int64(time.Second) - int64(browserLifetime) - 10, expiresAt: now - 10},
		"active-nonce":  {principal: "alice", issuedNS: cutNS + int64(time.Millisecond), expiresAt: now + 3600},
	}, map[ports.PrincipalID]int64{
		"alice": cutNS,
	})
	if err != nil {
		t.Fatalf("save failed: %v", err)
	}

	revoked, cutoff, corrupt := loadBrowserRevocations(path, now)
	if corrupt {
		t.Fatal("expected valid revocation file")
	}
	if _, ok := revoked["expired-nonce"]; ok {
		t.Fatal("expired nonce was not pruned")
	}
	if _, ok := revoked["active-nonce"]; !ok {
		t.Fatal("active nonce should be retained")
	}
	if cutoff["alice"] != cutNS {
		t.Fatalf("cutoff mismatch: got %d want %d", cutoff["alice"], cutNS)
	}
}

func TestBrowserRevocationCorruptFileFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	svc1 := newRevocationTestService(t, "")
	b1 := newTaskBrowser(svc1, "")
	alice := svc1.Config.Principals["alice"]

	preRestartCookie, _ := mintTestCookie(t, b1, alice)
	time.Sleep(5 * time.Millisecond)

	if err := os.WriteFile(path, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}

	svc2 := newRevocationTestService(t, path)
	b2 := newTaskBrowser(svc2, "")

	req := httptest.NewRequest(http.MethodGet, "/workbench", nil)
	req.AddCookie(preRestartCookie)
	if got, _ := b2.principal(req, ""); got.Name != "" {
		t.Fatalf("expected pre-restart cookie rejected when revocation file is corrupt, got %q", got.Name)
	}

	// Fresh login minted after restart gets issuedNS > corruptCutoffNS and succeeds.
	freshCookie, _ := mintTestCookie(t, b2, alice)
	freshReq := httptest.NewRequest(http.MethodGet, "/workbench", nil)
	freshReq.AddCookie(freshCookie)
	if got, _ := b2.principal(freshReq, ""); got.Name != "alice" {
		t.Fatalf("expected fresh login accepted after corrupt-file fail-closed startup, got %q", got.Name)
	}
}

func TestBrowserRevocationConcurrentLogouts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	svc := newRevocationTestService(t, path)
	b := newTaskBrowser(svc, "")
	now := time.Now()

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			b.revoke(browserSession{
				Version:   browserSessionVersion,
				Principal: "alice",
				IssuedAt:  now.Unix(),
				IssuedNS:  int32(idx + 1),
				ExpiresAt: now.Unix() + int64(browserLifetime/time.Second),
				Nonce:     fmt.Sprintf("nonce-%02d", idx),
			})
		}(i)
	}
	wg.Wait()

	revoked, _, corrupt := loadBrowserRevocations(path, now.Unix())
	if corrupt {
		t.Fatal("revocation file corrupted under concurrent logouts")
	}
	if len(revoked) != 20 {
		t.Fatalf("expected 20 persisted revocations, got %d", len(revoked))
	}
}
