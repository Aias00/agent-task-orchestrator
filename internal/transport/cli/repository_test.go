package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepositoryAdd(t *testing.T) {
	root := canonicalTempDir(t)
	cfg := standaloneReloadConfig(t, root)
	const token = "ATO_SERVER_TOKEN_REPO_TEST"
	t.Setenv(token, strings.Repeat("S", 32))
	alice := cfg.Principals["alice"]
	alice.TokenEnv = token
	cfg.Principals["alice"] = alice
	path := filepath.Join(root, "server.json")
	writeReloadConfig(t, path, cfg)
	checkout := filepath.Join(root, "another checkout")
	if err := exec.Command("git", "init", "-q", checkout).Run(); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(checkout, "subdir")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	call := func(config, alias, repo string, confirm, success bool, want string) {
		t.Helper()
		args := []string{"repository", "add", "--config", config, "--alias", alias, "--repo", repo}
		if confirm {
			args = append(args, "--confirm")
		}
		var out bytes.Buffer
		code, handled := RunStandalone(t.Context(), Options{Out: &out, Err: &out}, args)
		if !handled || (code == 0) != success || !strings.Contains(out.String(), want) ||
			strings.Contains(out.String(), root) || strings.Contains(out.String(), os.Getenv(token)) {
			t.Fatalf("unexpected registration result: %d %s", code, &out)
		}
	}
	read := func() []byte {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := read()
	call(path, "new", checkout, false, true, `"saved":false`)
	call(path, "demo", checkout, true, false, "alias already registered")
	call(path, "new", cfg.Repositories["demo"], true, false, "checkout is already registered")
	call(path, "bad;name", checkout, true, false, "ASCII letters")
	for _, invalid := range []string{subdir, root, filepath.Join(root, "absent")} {
		call(path, "new", invalid, true, false, "primary Git checkout")
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	call(link, "new", checkout, true, false, "standalone configuration")
	if !bytes.Equal(before, read()) {
		t.Fatal("preview or failure modified configuration")
	}
	call(path, "new", checkout, true, true, `"saved":true`)
	got, err := LoadServerConfig(t.Context(), path)
	if err != nil || got.Repositories["new"].Root != checkout || got.Repositories["demo"].Root != cfg.Repositories["demo"] {
		t.Fatal("repository mapping not preserved")
	}
	if grants := got.Principals["alice"].Repos; len(grants) != 1 || !grants["demo"] {
		t.Fatal("registration changed principal grants")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("configuration permissions changed")
	}
	// A task-workspace-only configuration can register its first checkout.
	writeReloadConfig(t, path, map[string]any{
		"allowed_hosts": []string{"fixture.invalid"},
		"principals": map[string]any{"bot": map[string]any{
			"token_env": token, "scopes": []string{"control"}, "task_workspaces": true,
		}},
	})
	call(path, "first", checkout, true, true, `"saved":true`)
	got, err = LoadServerConfig(t.Context(), path)
	if err != nil || got.Repositories["first"].Root != checkout || len(got.Principals["bot"].Repos) != 0 {
		t.Fatal("unexpected first repository or grants")
	}
}
