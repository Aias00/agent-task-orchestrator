package gitops

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const fixtureDeliverySecret = "fixture-delivery-secret-7f3a"

// authOrigin serves a bare repository through git http-backend over TLS and
// requires Basic authentication when token is set.
type authOrigin struct {
	t      *testing.T
	srv    *httptest.Server
	bare   string
	url    string
	host   string
	mu     sync.Mutex
	pushes int
}

func newAuthOrigin(t *testing.T, source, token string) *authOrigin {
	t.Helper()
	dir := t.TempDir()
	o := &authOrigin{t: t, bare: filepath.Join(dir, "origin.git")}
	if _, err := git(t.Context(), source, deliveryEnvironment("file"), nil, "clone", "--bare", "--template=", "--", source, o.bare); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), o.bare, nil, nil, "config", "http.receivepack", "true"); err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: "/usr/bin/git", Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + dir, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "PATH=/usr/bin:/bin"}}
	o.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			o.mu.Lock()
			o.pushes++
			o.mu.Unlock()
		}
		if token != "" {
			if _, password, ok := r.BasicAuth(); !ok || password != token {
				w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(o.srv.Close)
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: o.srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	o.url = o.srv.URL + "/origin.git"
	o.host = strings.TrimPrefix(o.srv.URL, "https://")
	// Bind only this fixture to its own TLS server. No production helper
	// or production host is available to the local HTTP tests.
	installHelpers(t)
	previous := hostDeliverySettings
	hostDeliverySettings = func(address, protocol string) []string {
		if address != o.url || protocol != "https" {
			return nil
		}
		return append([]string{"-c", "http.sslCAInfo=" + ca}, credentialSettings(address, o.host)...)
	}
	t.Cleanup(func() { hostDeliverySettings = previous })
	if _, err := git(t.Context(), source, nil, nil, "config", "remote.origin.url", o.url); err != nil {
		t.Fatal(err)
	}
	return o
}

func (o *authOrigin) receivePacks() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.pushes
}

func (o *authOrigin) head(ref string) string {
	o.t.Helper()
	out, err := gitText(o.t.Context(), o.bare, nil, "rev-parse", "--verify", ref)
	if err != nil {
		o.t.Fatal(err)
	}
	return out
}

// fakeHelper installs a trusted host helper that answers with secret and
// records its arguments, HOME and request.
type fakeHelper struct {
	log, input, home string
}

func installHelpers(t *testing.T, helpers ...hostCredentialHelper) {
	t.Helper()
	previous := hostCredentialHelpers
	hostCredentialHelpers = func() []hostCredentialHelper { return helpers }
	t.Cleanup(func() { hostCredentialHelpers = previous })
}

func newFakeHelper(t *testing.T, secret string) (*fakeHelper, hostCredentialHelper) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHelper{log: filepath.Join(dir, "calls"), input: filepath.Join(dir, "input"), home: filepath.Join(dir, "home")}
	if err := os.Mkdir(h.home, 0700); err != nil {
		t.Fatal(err)
	}
	// A user-level helper must stay unused even though HOME reaches the host helper.
	user := "[credential]\n\thelper = \"!f() { echo used > " + filepath.Join(dir, "user-config-used") + "; echo password=decoy; }; f\"\n"
	if err := os.WriteFile(filepath.Join(h.home, ".gitconfig"), []byte(user), 0600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s|%%s\\n' \"$*\" \"$HOME\" >> %s\ncat >> %s\nprintf 'host=other.invalid\\nusername=fixture\\npassword=%%s\\n' %s\n",
		shellQuote(h.log), shellQuote(h.input), shellQuote(secret))
	path := filepath.Join(dir, "gh")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", h.home)
	return h, hostCredentialHelper{Argv: []string{"/bin/sh", path, "auth", "git-credential"}}
}

func (h *fakeHelper) calls(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(h.log)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func requireAuthIntegration(t *testing.T) {
	t.Helper()
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires ATO_INTEGRATION_GIT=1")
	}
}

func requireUnresolved(t *testing.T, err error, want string) {
	t.Helper()
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrRequestUnresolved || !strings.Contains(api.Message, want) {
		t.Fatalf("expected unresolved %q, got %v", want, err)
	}
}

// assertNoSecret checks durable and returned evidence for the helper secret.
func assertNoSecret(t *testing.T, f *landingFixture, values ...any) {
	t.Helper()
	for _, value := range values {
		if strings.Contains(fmt.Sprintf("%+v", value), fixtureDeliverySecret) {
			t.Fatalf("secret leaked into %T", value)
		}
	}
	for _, dir := range []string{f.repo.ArtifactsDir, f.wt.Task.Repository.Root} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.Type().IsRegular() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				if strings.Contains(string(data), fixtureDeliverySecret) {
					t.Fatalf("secret leaked into %s", path)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func pushFixture(t *testing.T, token string) (*landingFixture, *authOrigin, ports.LandingPush) {
	t.Helper()
	f := newLandingFixture(t)
	f.publish()
	o := newAuthOrigin(t, f.root, token)
	_, push, err := f.repo.prepareLandingPush(t.Context(), f.wt, f.c, nil, false)
	if err != nil || push == nil || push.Remote != landingOrigin(f.wt.Task.Repository, o.url, "https") {
		t.Fatalf("landing push: %+v, %v", push, err)
	}
	return f, o, *push
}

// Regression: ATO isolates the user's Git configuration, so an HTTPS origin
// that needs credentials failed with "could not read Username" even though
// the host had a working gh or Keychain login.
func TestHostDeliveryAuthPushUsesTrustedHelper(t *testing.T) {
	requireAuthIntegration(t)
	f, o, push := pushFixture(t, fixtureDeliverySecret)
	repo := f.wt.Task.Repository
	marker := filepath.Join(t.TempDir(), "repo-config-used")
	f.git("config", "credential.helper", "!f() { echo used > "+marker+"; echo password=decoy; }; f")
	base := o.head("refs/heads/main")

	installHelpers(t)
	receipt, err := sendLanding(t.Context(), repo, push, nil)
	requireUnresolved(t, err, deliveryCredentialsMissing)
	if receipt.Push != "" || o.head("refs/heads/main") != base || o.receivePacks() != 0 {
		t.Fatalf("unauthenticated push changed state: %+v", receipt)
	}

	h, helper := newFakeHelper(t, fixtureDeliverySecret)
	untrusted := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(untrusted, []byte("#!/bin/sh\necho password="+fixtureDeliverySecret+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(untrusted, 0777); err != nil {
		t.Fatal(err)
	}
	installHelpers(t, hostCredentialHelper{Argv: []string{untrusted, "auth", "git-credential"}}, hostCredentialHelper{Argv: []string{"gh", "auth", "git-credential"}})
	_, err = sendLanding(t.Context(), repo, push, nil)
	requireUnresolved(t, err, deliveryCredentialsMissing)

	installHelpers(t, helper)
	receipt, err = sendLanding(t.Context(), repo, push, nil)
	if err != nil || receipt.Push != "pushed" || o.head("refs/heads/main") != string(push.Head) {
		t.Fatalf("authenticated push: %+v, %v", receipt, err)
	}
	head, fingerprint, err := fetchLandingHead(t.Context(), repo, "refs/heads/main", push.Head)
	if err != nil || head != push.Head || fingerprint != push.Remote {
		t.Fatalf("authenticated landing fetch: %s %s %v", head, fingerprint, err)
	}
	calls := h.calls(t)
	for _, line := range strings.Split(strings.TrimSpace(calls), "\n") {
		if line != "auth git-credential get|"+h.home {
			t.Fatalf("helper received an unexpected action or environment: %q", calls)
		}
	}
	input, err := os.ReadFile(h.input)
	if err != nil || string(input) != strings.Repeat("protocol=https\nhost="+o.host+"\n\n", strings.Count(calls, "\n")) {
		t.Fatalf("helper request was not bound to the origin: %q %v", input, err)
	}
	for _, used := range []string{marker, filepath.Join(filepath.Dir(h.home), "user-config-used")} {
		if _, err := os.Stat(used); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("an isolated Git configuration helper ran: %s", used)
		}
	}
	assertNoSecret(t, f, receipt, err, hostDeliverySettings(o.url, "https"))
}

// A push whose outcome was unknown is settled by the original recovery entry
// after the operator pushes the same commit, without a second host send.
func TestHostDeliveryAuthRecoveryObservesManualPush(t *testing.T) {
	requireAuthIntegration(t)
	f := newLandingFixture(t)
	spec, err := f.repo.FrozenSpec(t.Context(), f.wt.Task)
	if err != nil {
		t.Fatal(err)
	}
	spec.Contract.PushOnCompletion = true
	f.repo.FrozenSpec = func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }
	o := newAuthOrigin(t, f.root, fixtureDeliverySecret)
	installHelpers(t)
	pub, send, err := f.repo.PreparePublicationPush(t.Context(), f.c, "", true)
	if err != nil || send == nil || pub.State != ports.EffectApplied {
		t.Fatalf("prepare: %+v %+v %v", pub, send, err)
	}
	p := ports.PublicationPush{LandingPush: *send, Run: f.c.Run.RunID, ID: contract.SHA256([]byte("fixture intent"))}
	receipt, err := f.repo.DeliverPublication(t.Context(), f.c, p, true)
	requireUnresolved(t, err, deliveryCredentialsMissing)
	if receipt != nil {
		t.Fatalf("unknown send produced a receipt: %+v", receipt)
	}
	saved, err := f.repo.PushReceipt(f.c)
	if err != nil || saved != nil {
		t.Fatalf("unknown send was settled: %+v %v", saved, err)
	}
	_, err = f.repo.DeliverPublication(t.Context(), f.c, p, false)
	requireUnresolved(t, err, deliveryCredentialsMissing)

	h, helper := newFakeHelper(t, fixtureDeliverySecret)
	installHelpers(t, helper)
	// An endpoint change must prevent even credential lookup on recovery.
	changed := p
	changed.Remote = landingOrigin(f.wt.Task.Repository, o.url+"/changed", "https")
	_, err = f.repo.DeliverPublication(t.Context(), f.c, changed, false)
	requireUnresolved(t, err, "original publication endpoint is unavailable")
	if h.calls(t) != "" {
		t.Fatal("recovery used a helper for a different endpoint")
	}
	_, err = f.repo.DeliverPublication(t.Context(), f.c, p, false)
	requireUnresolved(t, err, "does not contain the landed commit")

	// The operator pushes the original landing commit in the foreground.
	if _, err := git(t.Context(), f.root, deliveryEnvironment("file"), nil, "push", "--", o.bare, string(p.Head)+":refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	receipt, err = f.repo.DeliverPublication(t.Context(), f.c, p, false)
	if err != nil || receipt == nil || receipt.Push != "observed" || receipt.Intent != p.ID || receipt.Head != p.Head || receipt.Target != p.Target {
		t.Fatalf("recovery did not observe the manual push: %+v %v", receipt, err)
	}
	if _, err := f.repo.ObservePublicationLanding(t.Context(), f.c, receipt); err != nil {
		t.Fatal(err)
	}
	again, err := f.repo.DeliverPublication(t.Context(), f.c, p, false)
	if err != nil || *again != *receipt || o.receivePacks() != 0 {
		t.Fatalf("recovery resent the push: %+v %v, %d", again, err, o.receivePacks())
	}
	assertNoSecret(t, f, receipt, again)
}

func TestHostDeliveryAuthDiagnostics(t *testing.T) {
	requireAuthIntegration(t)
	f, o, push := pushFixture(t, fixtureDeliverySecret)
	repo := f.wt.Task.Repository
	base := o.head("refs/heads/main")
	h, wrong := newFakeHelper(t, "wrong-"+fixtureDeliverySecret)
	installHelpers(t, wrong)

	receipt, err := sendLanding(t.Context(), repo, push, nil)
	requireUnresolved(t, err, deliveryCredentialsRejected)
	if receipt.Push != "" || o.head("refs/heads/main") != base || h.calls(t) == "" {
		t.Fatalf("rejected credentials changed state: %+v", receipt)
	}
	_, err = observeLandingPush(t.Context(), repo, push)
	requireUnresolved(t, err, deliveryCredentialsRejected)
	_, _, err = fetchLandingHead(t.Context(), repo, "refs/heads/main", push.Head)
	if err == nil || !strings.Contains(err.Error(), deliveryCredentialsRejected) {
		t.Fatalf("fetch diagnosis: %v", err)
	}
	assertNoSecret(t, f, receipt, err)

	_, helper := newFakeHelper(t, fixtureDeliverySecret)
	installHelpers(t, helper)
	missing := push
	missing.Target = "refs/heads/absent"
	_, err = observeLandingPush(t.Context(), repo, missing)
	requireUnresolved(t, err, "absent from origin")

	o.srv.Close()
	receipt, err = sendLanding(t.Context(), repo, push, nil)
	requireUnresolved(t, err, deliveryNetworkUnavailable)
	if receipt.Push != "" {
		t.Fatalf("network failure produced a definitive receipt: %+v", receipt)
	}
	_, err = observeLandingPush(t.Context(), repo, push)
	requireUnresolved(t, err, deliveryNetworkUnavailable)
}

// Public HTTPS origins keep working without helpers, and helpers are only
// consulted when the origin asks for credentials.
func TestHostDeliveryAuthAnonymousHTTPS(t *testing.T) {
	requireAuthIntegration(t)
	f, o, push := pushFixture(t, "")
	repo := f.wt.Task.Repository
	h, helper := newFakeHelper(t, fixtureDeliverySecret)
	installHelpers(t, helper)
	if receipt, err := sendLanding(t.Context(), repo, push, nil); err != nil || receipt.Push != "pushed" {
		t.Fatalf("anonymous push: %+v %v", receipt, err)
	}
	if got := observeRemoteDelivery(t.Context(), filepath.Join(string(repo.Key), "objects"), o.url, "https", push.Head, push.Target); got.State != "verified" {
		t.Fatalf("anonymous observation: %+v", got)
	}
	if calls := h.calls(t); calls != "" {
		t.Fatalf("helper ran without an authentication challenge: %q", calls)
	}
}

func TestHostDeliveryAuthSettingsScope(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(dir, "open")
	if err := os.Mkdir(open, 0700); err != nil {
		t.Fatal(err)
	}
	inOpen := filepath.Join(open, "gh")
	if err := os.WriteFile(inOpen, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0777); err != nil {
		t.Fatal(err)
	}
	writable := filepath.Join(dir, "writable")
	if err := os.WriteFile(writable, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(inOpen, link); err != nil {
		t.Fatal(err)
	}
	resolved, ok := trustedHostExecutable("/usr/bin/git")
	if !ok {
		t.Fatal("system git was rejected")
	}
	// Group-writable executables must not inherit trust from the user's primary group.
	if err := os.Chmod(writable, 0770); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(writable); err != nil || trustedHostEntry(st) {
		t.Fatal("group-writable helper was not rejected")
	}
	for _, path := range []string{"gh", "../gh", dir + "/./gh", inOpen, writable, plain, link, filepath.Join(dir, "missing")} {
		if _, ok := trustedHostExecutable(path); ok {
			t.Errorf("untrusted helper accepted: %s", path)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	installHelpers(t, hostCredentialHelper{Argv: []string{"/usr/bin/git", "credential-osxkeychain"}}, hostCredentialHelper{Argv: []string{writable}}, hostCredentialHelper{})
	for _, address := range []string{"git@github.com:owner/repo.git", "ssh://git@github.com/owner/repo.git", "/srv/origin.git"} {
		protocol := "ssh"
		if strings.HasPrefix(address, "/") {
			protocol = "file"
		}
		if got := hostDeliverySettings(address, protocol); got != nil {
			t.Errorf("%s received credential settings: %q", protocol, got)
		}
	}
	for _, address := range []string{"https://GitHub.com/owner/repo.git", "https://github.com:443/owner/repo.git", "https://github.com/org/repo"} {
		got := hostDeliverySettings(address, "https")
		if len(got) != 2 || got[0] != "-c" || !strings.HasPrefix(got[1], "credential."+address+".helper=!") {
			t.Fatalf("%s settings: %q", address, got)
		}
		for _, part := range []string{`test "$1" = get || exit 0`, "host=%s", shellQuote("github.com"), shellQuote(resolved), "HOME=" + shellQuote(home), "grep -E '^(username|password)='"} {
			if !strings.Contains(got[1], part) {
				t.Errorf("%s helper lacks %q: %s", address, part, got[1])
			}
		}
	}
	for _, address := range []string{
		"https://user@github.com/owner/repo.git", "https://example.invalid/owner/repo.git",
		"https://github.com.example.invalid/owner/repo.git", "https://github.com:8443/owner/repo.git",
		"https://github.com/owner/../repo", "https://github.com/owner/..", "https://github.com/owner/repo?x",
	} {
		if got := hostDeliverySettings(address, "https"); got != nil {
			t.Errorf("unexpected credential settings for %s", address)
		}
	}
}

func TestHostDeliveryAuthDiagnosisIsRedacted(t *testing.T) {
	for stderr, want := range map[string]string{
		"fatal: could not read Username for 'https://github.com': terminal prompts disabled\n":                 deliveryCredentialsMissing,
		"remote: Invalid username or token.\nfatal: Authentication failed for 'https://github.com/o/r.git/'\n": deliveryCredentialsRejected,
		"fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403\n":       deliveryCredentialsRejected,
		"fatal: unable to access 'https://github.com/o/r.git/': Could not resolve host: github.com\n":          deliveryNetworkUnavailable,
		"fatal: unable to access 'https://127.0.0.1:1/r.git/': Failed to connect to 127.0.0.1 port 1\n":        deliveryNetworkUnavailable,
		"error: failed to push some refs\n": "",
	} {
		if got := diagnoseDelivery([]byte(stderr)); got != want {
			t.Errorf("%q: got %q, want %q", stderr, got, want)
		}
	}
	var b diagnosticBuffer
	if n, err := b.Write(make([]byte, 64<<10)); n != 64<<10 || err != nil || b.buf.Len() != 16<<10 {
		t.Fatalf("diagnostic buffer: %d %v %d", n, err, b.buf.Len())
	}
}
