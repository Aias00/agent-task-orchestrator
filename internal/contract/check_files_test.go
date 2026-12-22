package contract_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestNPMCheckFilesInference(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "/usr/bin/git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = root
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	files := map[string]string{
		"package.json":                `{"scripts":{"test":"node --test test/runner.js test/fixtures/input.json"}}`,
		"test/runner.js":              "require('./fixtures/imported.json'); require('../src/product.js');\n",
		"test/fixtures/input.json":    "{}\n",
		"test/fixtures/imported.json": "{}\n",
		"test/unused.test.js":         "console.log('unused')\n",
		"src/product.js":              "export const product = true\n",
	}
	for name, data := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()}
	repo, err := codec.ResolveRepository(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	repo.Alias = "fixture"
	raw := map[string]any{
		"schema_version": 1, "repo": repo.Alias, "base_ref": base,
		"check_files": []string{"test/unused.test.js"},
		"worker_contract": map[string]any{
			"objective": "fixture", "scope": "fixture", "authorization": "fixture",
			"acceptance": []any{map[string]any{"id": "test", "kind": "command", "description": "npm", "checks": []any{[]any{"npm", "test"}}}},
		},
	}
	doc, err := contract.Encode(raw)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := codec.NormalizeTask(t.Context(), ports.SpecNormalization{Repository: repo, Source: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: doc}})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(spec.CheckFiles.Files))
	for _, file := range spec.CheckFiles.Files {
		got = append(got, file.Path)
	}
	want := []string{"package.json", "test/fixtures/imported.json", "test/fixtures/input.json", "test/runner.js", "test/unused.test.js"}
	if !slices.Equal(got, want) {
		t.Fatalf("inferred files = %v, want %v", got, want)
	}
	for _, file := range got {
		if file == "src/product.js" {
			t.Fatal("product source was frozen by npm inference")
		}
	}
}

func TestNPMCheckFilesInferenceRejectsDynamicAndUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		script string
		extra  map[string]string
	}{
		"unknown":      {script: "custom-runner test/*.js", extra: map[string]string{"test/a.test.js": ""}},
		"dynamic":      {script: "node test/runner.js", extra: map[string]string{"test/runner.js": "await import(name)\n"}},
		"dynamic_from": {script: "node test/runner.js", extra: map[string]string{"test/runner.js": "import value from moduleName\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			script, extra := tc.script, tc.extra
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "/usr/bin/git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
				cmd.Dir = root
				cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"scripts":{"test":"`+script+`"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			for file, data := range extra {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(root, file)), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, file), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			git("init", "-q")
			git("add", ".")
			git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")
			base := git("rev-parse", "HEAD")
			codec := contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()}
			repo, err := codec.ResolveRepository(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			repo.Alias = "fixture"
			raw := map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": base, "check_files": []string{}, "worker_contract": map[string]any{
				"objective": "fixture", "scope": "fixture", "authorization": "fixture",
				"acceptance": []any{map[string]any{"id": "test", "kind": "command", "description": "npm", "checks": []any{[]any{"npm", "test"}}}},
			}}
			doc, err := contract.Encode(raw)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := codec.NormalizeTask(t.Context(), ports.SpecNormalization{Repository: repo, Source: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: doc}}); err == nil || contract.PublicError(err).Code != ports.ErrInvalidSpec {
				t.Fatalf("unsafe npm script accepted: %v", err)
			}
		})
	}
}
