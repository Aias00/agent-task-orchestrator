package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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
	bob := auth.Principal{
		Name:      "bob",
		Token:     "bob-secret-token-for-revocation-tests-0123456789ab",
		Authority: ports.LocalAuthority,
		Personal:  true,
		Scopes:    map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true},
	}
	return &Service{
		Config: auth.Config{
			Principals:            map[ports.PrincipalID]auth.Principal{alice.Name: alice, bob.Name: bob},
			AllowedHosts:          map[string]bool{"127.0.0.1:8765": true},
			AllowedOrigins:        map[string]bool{"http://127.0.0.1:8765": true},
			MaxBodyBytes:          32 << 10,
			ExecutionBoardEnabled: true,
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

func cookieRequest(cookie *http.Cookie) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/workbench", nil)
	req.AddCookie(cookie)
	return req
}

func TestBrowserRevocationPersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	svc1 := newRevocationTestService(t, path)
	b1 := newTaskBrowser(svc1, "")
	alice := svc1.Config.Principals["alice"]

	cookie, session := mintTestCookie(t, b1, alice)
	if err := b1.revoke(session); err != nil {
		t.Fatalf("revoke failed: %v", err)
	}

	if got, _ := b1.principal(cookieRequest(cookie), ""); got.Name != "" {
		t.Fatalf("expected revoked cookie rejected before restart, got %q", got.Name)
	}

	svc2 := newRevocationTestService(t, path)
	b2 := newTaskBrowser(svc2, "")
	if got, _ := b2.principal(cookieRequest(cookie), ""); got.Name != "" {
		t.Fatalf("expected revoked cookie to stay rejected after restart, got %q", got.Name)
	}

	freshCookie, _ := mintTestCookie(t, b2, alice)
	if got, _ := b2.principal(cookieRequest(freshCookie), ""); got.Name != "alice" {
		t.Fatalf("expected fresh login accepted after restart, got %q", got.Name)
	}
}

func TestBrowserRevocationPreservesIndependentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	svcA := newRevocationTestService(t, path)
	svcB := newRevocationTestService(t, path)
	// Initialize both independent instances before either writes.
	browserA := newTaskBrowser(svcA, "")
	browserB := newTaskBrowser(svcB, "")

	alice := svcA.Config.Principals["alice"]
	bob := svcB.Config.Principals["bob"]

	cookieA, sessionA := mintTestCookie(t, browserA, alice)
	cookieB, sessionB := mintTestCookie(t, browserB, bob)

	if err := browserA.revoke(sessionA); err != nil {
		t.Fatalf("browserA revoke failed: %v", err)
	}
	if err := browserB.revoke(sessionB); err != nil {
		t.Fatalf("browserB revoke failed: %v", err)
	}

	// Both live instances and a fresh reload must reject both revoked cookies.
	if got, _ := browserA.principal(cookieRequest(cookieB), ""); got.Name != "" {
		t.Fatalf("expected browserA to observe browserB revocation, got %q", got.Name)
	}
	if got, _ := browserB.principal(cookieRequest(cookieA), ""); got.Name != "" {
		t.Fatalf("expected browserB to preserve browserA revocation, got %q", got.Name)
	}

	reloaded := newTaskBrowser(newRevocationTestService(t, path), "")
	if got, _ := reloaded.principal(cookieRequest(cookieA), ""); got.Name != "" {
		t.Fatalf("reloaded instance accepted cookieA: %q", got.Name)
	}
	if got, _ := reloaded.principal(cookieRequest(cookieB), ""); got.Name != "" {
		t.Fatalf("reloaded instance accepted cookieB: %q", got.Name)
	}
}

func TestBrowserRevocationWriteFailureAndRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "browser-revocations.json")

	svc := newRevocationTestService(t, path)
	b := newTaskBrowser(svc, "")
	alice := svc.Config.Principals["alice"]
	bob := svc.Config.Principals["bob"]

	cookieAlice, _ := mintTestCookie(t, b, alice)
	cookieBob, _ := mintTestCookie(t, b, bob)

	// Block durable revocation writes by replacing the lock file with a directory
	// (open O_RDWR fails with EISDIR even when tests run as root).
	lockPath := path + ".lock"
	_ = os.Remove(lockPath)
	if err := os.MkdirAll(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}

	postLogout := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		form := url.Values{"action": {"logout"}}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/workbench/board/", strings.NewReader(form.Encode()))
		req.Host = "127.0.0.1:8765"
		req.Header.Set("Origin", "http://127.0.0.1:8765")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		b.serveBoard(rec, req)
		return rec
	}

	// Durable write fails: flow must surface 503 rather than reporting 303/200 success.
	failedRec := postLogout(cookieAlice)
	if failedRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on failed durable logout, got %d", failedRec.Code)
	}
	// In-memory revocation must still hold immediately.
	if got, _ := b.principal(cookieRequest(cookieAlice), ""); got.Name != "" {
		t.Fatalf("expected in-memory revocation preserved after write failure, got %q", got.Name)
	}

	// Remove the blocker so durable persistence can recover.
	if err := os.RemoveAll(lockPath); err != nil {
		t.Fatal(err)
	}
	recoveredRec := postLogout(cookieBob)
	if recoveredRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 after persistence recovery, got %d", recoveredRec.Code)
	}

	// Reload must reject BOTH Alice (recovered from in-memory state) and Bob.
	reloaded := newTaskBrowser(newRevocationTestService(t, path), "")
	if got, _ := reloaded.principal(cookieRequest(cookieAlice), ""); got.Name != "" {
		t.Fatalf("expected Alice revocation persisted on recovery, got %q", got.Name)
	}
	if got, _ := reloaded.principal(cookieRequest(cookieBob), ""); got.Name != "" {
		t.Fatalf("expected Bob revocation persisted on recovery, got %q", got.Name)
	}
}

func TestBrowserRevocationPrunesExpiredAndCompactsCutoff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	now := time.Now().Unix()
	cutNS := time.Now().Add(-time.Second).UnixNano()

	_, _, err := saveBrowserRevocationsUnlocked(path, map[string]revokedSession{
		"expired-nonce": {principal: "alice", issuedNS: now*int64(time.Second) - int64(browserLifetime) - 10, expiresAt: now - 10},
		"active-nonce":  {principal: "alice", issuedNS: cutNS + int64(time.Millisecond), expiresAt: now + 3600},
	}, map[ports.PrincipalID]int64{
		"alice": cutNS,
	}, 0)
	if err != nil {
		t.Fatalf("save failed: %v", err)
	}

	snap, corrupt := loadBrowserRevocationsLocked(path, now)
	if corrupt {
		t.Fatal("expected valid revocation file")
	}
	if _, ok := snap.revoked["expired-nonce"]; ok {
		t.Fatal("expired nonce was not pruned")
	}
	if _, ok := snap.revoked["active-nonce"]; !ok {
		t.Fatal("active nonce should be retained")
	}
	if snap.cutoff["alice"] != cutNS {
		t.Fatalf("cutoff mismatch: got %d want %d", snap.cutoff["alice"], cutNS)
	}
}

func TestBrowserRevocationKeepsRecoveryCutoffAcrossSecondRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	svc1 := newRevocationTestService(t, "")
	b1 := newTaskBrowser(svc1, "")
	alice := svc1.Config.Principals["alice"]

	preCorruptCookie, _ := mintTestCookie(t, b1, alice)
	time.Sleep(5 * time.Millisecond)

	if err := os.WriteFile(path, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}

	// First restart after corruption: pre-corruption cookie is rejected, fresh login works,
	// and the recovery cutoff is persisted immediately.
	b2 := newTaskBrowser(newRevocationTestService(t, path), "")
	snap, corrupt := loadBrowserRevocationsLocked(path, time.Now().Unix())
	if corrupt || snap.globalCutoffNS <= 0 {
		t.Fatalf("expected recovery cutoff persisted after corrupt startup, corrupt=%v cutoff=%d", corrupt, snap.globalCutoffNS)
	}
	if got, _ := b2.principal(cookieRequest(preCorruptCookie), ""); got.Name != "" {
		t.Fatalf("expected pre-corruption cookie rejected on first restart, got %q", got.Name)
	}
	freshCookie1, freshSession1 := mintTestCookie(t, b2, alice)
	keptCookie, _ := mintTestCookie(t, b2, alice)
	if got, _ := b2.principal(cookieRequest(freshCookie1), ""); got.Name != "alice" {
		t.Fatalf("expected fresh login accepted after corrupt startup, got %q", got.Name)
	}
	if got, _ := b2.principal(cookieRequest(keptCookie), ""); got.Name != "alice" {
		t.Fatalf("expected second fresh login accepted after corrupt startup, got %q", got.Name)
	}

	// Next successful save MUST persist the original recovery cutoff without
	// advancing it to the save time and invalidating newer fresh logins.
	time.Sleep(5 * time.Millisecond)
	if err := b2.revoke(freshSession1); err != nil {
		t.Fatalf("revoke after recovery failed: %v", err)
	}
	if got, _ := b2.principal(cookieRequest(keptCookie), ""); got.Name != "alice" {
		t.Fatalf("expected unrelated fresh login to remain usable after recovery save, got %q", got.Name)
	}

	// Second restart: both pre-corruption cookie and revoked fresh cookie remain rejected,
	// while unrelated fresh logins and brand-new logins remain usable.
	b3 := newTaskBrowser(newRevocationTestService(t, path), "")
	if got, _ := b3.principal(cookieRequest(preCorruptCookie), ""); got.Name != "" {
		t.Fatalf("expected pre-corruption cookie still rejected after second restart, got %q", got.Name)
	}
	if got, _ := b3.principal(cookieRequest(freshCookie1), ""); got.Name != "" {
		t.Fatalf("expected revoked cookie still rejected after second restart, got %q", got.Name)
	}
	if got, _ := b3.principal(cookieRequest(keptCookie), ""); got.Name != "alice" {
		t.Fatalf("expected fresh login to remain usable after second restart, got %q", got.Name)
	}
	freshCookie2, _ := mintTestCookie(t, b3, alice)
	if got, _ := b3.principal(cookieRequest(freshCookie2), ""); got.Name != "alice" {
		t.Fatalf("expected new login accepted after second restart, got %q", got.Name)
	}
}

func TestBrowserRevocationPreservesRecoveryCutoffAfterFailedStartupRewrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "browser-revocations.json")
	svc0 := newRevocationTestService(t, "")
	b0 := newTaskBrowser(svc0, "")
	alice := svc0.Config.Principals["alice"]
	preCorruptCookie, _ := mintTestCookie(t, b0, alice)
	time.Sleep(5 * time.Millisecond)
	if err := os.WriteFile(path, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Block the lock file so the startup rewrite of the corrupt file fails.
	lockPath := path + ".lock"
	if err := os.MkdirAll(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	b1 := newTaskBrowser(newRevocationTestService(t, path), "")
	if got, _ := b1.principal(cookieRequest(preCorruptCookie), ""); got.Name != "" {
		t.Fatalf("expected pre-corruption cookie rejected after failed recovery rewrite, got %q", got.Name)
	}
	keptCookie, _ := mintTestCookie(t, b1, alice)
	if got, _ := b1.principal(cookieRequest(keptCookie), ""); got.Name != "alice" {
		t.Fatalf("expected fresh login accepted after failed recovery rewrite, got %q", got.Name)
	}

	time.Sleep(5 * time.Millisecond)
	if err := os.RemoveAll(lockPath); err != nil {
		t.Fatal(err)
	}
	victimCookie, victimSession := mintTestCookie(t, b1, alice)
	if err := b1.revoke(victimSession); err != nil {
		t.Fatalf("revoke after recovery failed: %v", err)
	}
	if got, _ := b1.principal(cookieRequest(keptCookie), ""); got.Name != "alice" {
		t.Fatalf("expected earlier fresh login usable after delayed recovery save, got %q", got.Name)
	}

	reloaded := newTaskBrowser(newRevocationTestService(t, path), "")
	if got, _ := reloaded.principal(cookieRequest(preCorruptCookie), ""); got.Name != "" {
		t.Fatalf("expected pre-corruption cookie rejected after reload, got %q", got.Name)
	}
	if got, _ := reloaded.principal(cookieRequest(victimCookie), ""); got.Name != "" {
		t.Fatalf("expected revoked cookie rejected after reload, got %q", got.Name)
	}
	if got, _ := reloaded.principal(cookieRequest(keptCookie), ""); got.Name != "alice" {
		t.Fatalf("expected earlier fresh login usable after reload, got %q", got.Name)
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
			if err := b.revoke(browserSession{
				Version:   browserSessionVersion,
				Principal: "alice",
				IssuedAt:  now.Unix(),
				IssuedNS:  int32(idx + 1),
				ExpiresAt: now.Unix() + int64(browserLifetime/time.Second),
				Nonce:     fmt.Sprintf("nonce-%02d", idx),
			}); err != nil {
				t.Errorf("concurrent revoke %d failed: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	snap, corrupt := loadBrowserRevocationsLocked(path, now.Unix())
	if corrupt {
		t.Fatal("revocation file corrupted under concurrent logouts")
	}
	if len(snap.revoked) != 20 {
		t.Fatalf("expected 20 persisted revocations, got %d", len(snap.revoked))
	}
}

func TestBrowserRevocationRuntimeRecoveryPersistsWithoutLogout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	svc := newRevocationTestService(t, path)
	b := newTaskBrowser(svc, "")
	if err := os.WriteFile(path, []byte("{incomplete"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Login discovers corruption while the server is running. No logout or
	// other write should be needed before a restart.
	fresh, _ := mintTestCookie(t, b, svc.Config.Principals["alice"])
	snap, corrupt := loadBrowserRevocationsLocked(path, time.Now().Unix())
	if corrupt || snap.globalCutoffNS == 0 || snap.globalCutoffNS != b.globalCutoffNS {
		t.Fatalf("runtime recovery not persisted: corrupt=%v disk=%d memory=%d", corrupt, snap.globalCutoffNS, b.globalCutoffNS)
	}
	restarted := newTaskBrowser(svc, "")
	if got, _ := restarted.principal(cookieRequest(fresh), ""); got.Name != "alice" {
		t.Fatal("new login lost after restart")
	}
}

func TestBrowserRevocationBoundsMergedSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-revocations.json")
	b := newTaskBrowser(newRevocationTestService(t, path), "")
	now := time.Now()
	// A pending in-memory update after a failed write and a full snapshot
	// published by another writer must both be represented after sync.
	b.revoked["pending"] = revokedSession{principal: "alice", issuedNS: now.UnixNano(), expiresAt: now.Unix() + 3600}
	disk := make(map[string]revokedSession, maxBrowserRevocations)
	for i := range maxBrowserRevocations {
		disk[fmt.Sprint(i)] = revokedSession{principal: "bob", issuedNS: now.UnixNano() - int64(i), expiresAt: now.Unix() + 3600}
	}
	if _, _, err := saveBrowserRevocationsUnlocked(path, disk, nil, 0); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.syncFromDiskLocked(now)
	if len(b.revoked) > maxBrowserRevocations {
		t.Fatalf("merged cache has %d entries, limit %d", len(b.revoked), maxBrowserRevocations)
	}
	if _, ok := b.revoked["pending"]; !ok {
		t.Fatal("pending update was lost")
	}
	for nonce, entry := range disk {
		if _, ok := b.revoked[nonce]; !ok && b.cutoff[entry.principal] < entry.issuedNS {
			t.Fatalf("compaction lost record %s", nonce)
		}
	}
}
