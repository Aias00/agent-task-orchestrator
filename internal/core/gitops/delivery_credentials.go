package gitops

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"unicode"
)

// hostCredentialHelper is a host-installed Git credential helper. Argv runs
// with the action appended. Only fixed absolute paths are considered.
type hostCredentialHelper struct {
	Argv []string
}

// hostCredentialHelpers lists the trusted helpers in lookup order. Existing
// GitHub CLI logins come first, then the macOS Git Keychain.
var hostCredentialHelpers = func() []hostCredentialHelper {
	helpers := []hostCredentialHelper{
		{Argv: []string{"/opt/homebrew/bin/gh", "auth", "git-credential"}},
		{Argv: []string{"/usr/local/bin/gh", "auth", "git-credential"}},
		{Argv: []string{"/usr/bin/gh", "auth", "git-credential"}},
	}
	if runtime.GOOS == "darwin" {
		helpers = append(helpers, hostCredentialHelper{Argv: []string{"/usr/bin/git", "credential-osxkeychain"}})
	}
	return helpers
}

// Only ordinary GitHub repository URLs on the default HTTPS port may use
// host credentials. Other origins keep Git's isolated anonymous transport.
var githubDeliveryURL = regexp.MustCompile(`^(?i:https://github\.com)(?::443)?/[A-Za-z0-9-]+/[A-Za-z0-9_.-]+/?$`)

var hostDeliverySettings = githubDeliverySettings

func githubDeliverySettings(address, protocol string) []string {
	if protocol != "https" || !githubDeliveryURL.MatchString(address) {
		return nil
	}
	repo := filepath.Base(address)
	if repo == "." || repo == ".." {
		return nil
	}
	// Both spellings of the default port use the same GitHub login.
	return credentialSettings(address, "github.com")
}

// Scope the helper to the repository URL in this single, isolated Git
// invocation. Never use the origin's configuration or Git's input as shell code.
func credentialSettings(address, host string) []string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) || strings.ContainsFunc(home, unicode.IsControl) {
		return nil
	}
	var settings []string
	key := "credential." + address + ".helper="
	for _, helper := range hostCredentialHelpers() {
		if len(helper.Argv) == 0 {
			continue
		}
		path, ok := trustedHostExecutable(helper.Argv[0])
		if !ok {
			continue
		}
		argv := append([]string{path}, helper.Argv[1:]...)
		settings = append(settings, "-c", key+credentialHelperCommand(host, home, argv))
	}
	return settings
}

// Git invokes helpers for get, store and erase. Only issue a fixed get;
// credentials travel from the helper to Git over the pipe.
func credentialHelperCommand(host, home string, argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellQuote(arg)
	}
	env := "HOME=" + shellQuote(home) + " GH_PROMPT_DISABLED=1 GH_NO_UPDATE_NOTIFIER=1 GH_SPINNER_DISABLED=1"
	return `!f() { test "$1" = get || exit 0; cat >/dev/null; ` +
		`printf 'protocol=https\nhost=%s\n\n' ` + shellQuote(host) + ` | ` + env + ` ` + strings.Join(quoted, " ") +
		` get 2>/dev/null | grep -E '^(username|password)='; }; f`
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// trustedHostExecutable resolves a fixed helper path. The file and every
// directory leading to it must be owned by root or this user, and must not be
// writable by other users. On macOS, the admin group may also write.
func trustedHostExecutable(path string) (string, bool) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsFunc(path, unicode.IsControl) {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || !trustedHostEntry(info) {
		return "", false
	}
	for _, start := range []string{filepath.Dir(path), filepath.Dir(resolved)} {
		dir, err := filepath.EvalSymlinks(start)
		if err != nil {
			return "", false
		}
		for {
			info, err := os.Lstat(dir)
			if err != nil || !info.IsDir() || !trustedHostEntry(info) {
				return "", false
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return resolved, true
}

func trustedHostEntry(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 && int(st.Uid) != os.Geteuid() {
		return false
	}
	mode := info.Mode()
	if mode.Perm()&0002 != 0 {
		return false
	}
	if mode.Perm()&0020 != 0 {
		gid := int(st.Gid)
		return runtime.GOOS == "darwin" && gid == 80 && mode.IsDir()
	}
	return true
}

// Redacted reasons for failed remote access. They describe the transport only.
// A push that fails with one of them still has an unknown remote effect.
const (
	deliveryCredentialsMissing  = "origin credentials are unavailable"
	deliveryCredentialsRejected = "origin rejected the credentials"
	deliveryNetworkUnavailable  = "origin is unreachable"
)

// diagnoseDelivery classifies Git's stderr. Git runs with LC_ALL=C.
func diagnoseDelivery(stderr []byte) string {
	text := strings.ToLower(string(stderr))
	has := func(patterns ...string) bool {
		for _, p := range patterns {
			if strings.Contains(text, p) {
				return true
			}
		}
		return false
	}
	switch {
	case has("could not read username", "could not read password", "terminal prompts disabled"):
		return deliveryCredentialsMissing
	case has("authentication failed", "returned error: 401", "returned error: 403", "invalid username or password",
		"invalid username or token", "permission denied (publickey"):
		return deliveryCredentialsRejected
	case has("could not resolve host", "could not resolve hostname", "failed to connect", "couldn't connect",
		"connection refused", "connection timed out", "operation timed out", "network is unreachable",
		"connection reset", "no route to host", "ssl_connect", "ssl connect error", "empty reply from server"):
		return deliveryNetworkUnavailable
	}
	return ""
}

// diagnosticBuffer keeps a bounded prefix of Git's stderr for classification.
// It accepts all writes so a verbose child never blocks or fails.
type diagnosticBuffer struct{ buf bytes.Buffer }

func (b *diagnosticBuffer) Write(p []byte) (int, error) {
	if room := 16<<10 - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func withDiagnosis(message, diagnosis string) string {
	if diagnosis == "" {
		return message
	}
	return message + ": " + diagnosis
}
