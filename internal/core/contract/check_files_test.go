package contract_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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
		"package.json":                `{"scripts":{"pretest":"node test/pretest.js","test":"node --test test/runner.js test/fixtures/input.json","posttest":"node test/posttest.js"}}`,
		"test/pretest.js":             "require('./fixtures/pre.json');\n",
		"test/fixtures/pre.json":      "{}\n",
		"test/runner.js":              "require('./fixtures/imported.json'); require('../src/product.js');\n",
		"test/fixtures/input.json":    "{}\n",
		"test/fixtures/imported.json": "{}\n",
		"test/posttest.js":            "require('./fixtures/post.json');\n",
		"test/fixtures/post.json":     "{}\n",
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
	want := []string{"package.json", "test/fixtures/imported.json", "test/fixtures/input.json", "test/fixtures/post.json", "test/fixtures/pre.json", "test/posttest.js", "test/pretest.js", "test/runner.js", "test/unused.test.js"}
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
		"unknown":                {script: "custom-runner test/*.js", extra: map[string]string{"test/a.test.js": ""}},
		"dynamic":                {script: "node test/runner.js", extra: map[string]string{"test/runner.js": "await import(name)\n"}},
		"dynamic_import_newline": {script: "node test/runner.js", extra: map[string]string{"test/runner.js": "await import\n(name)\n"}},
		"dynamic_from":           {script: "node test/runner.js", extra: map[string]string{"test/runner.js": "import value from moduleName\n"}},
		"dynamic_require_concat": {script: "node test/runner.js", extra: map[string]string{"test/runner.js": "require('./' + name)\n"}},
		"multiline_script":       {script: "node test/runner.js\nnode test/other.js", extra: map[string]string{"test/runner.js": "console.log('ok')\n", "test/other.js": "console.log('ok')\n"}},
		"node_options":           {script: "NODE_OPTIONS=--require ./bootstrap.js node test/runner.js", extra: map[string]string{"bootstrap.js": "", "test/runner.js": "console.log('ok')\n"}},
		"node_options_shell":     {script: "sh scripts/test.sh", extra: map[string]string{"scripts/test.sh": "export NODE_OPTIONS=--require ./bootstrap.js\nnode test/runner.js\n", "bootstrap.js": "", "test/runner.js": "console.log('ok')\n"}},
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

func TestNPMCheckFilesConfigStillIncludesDefaultTests(t *testing.T) {
	got, err := normalizeNPMFixture(t, "jest --config jest.config.js", map[string]string{
		"jest.config.js":    "module.exports = {testMatch: ['<rootDir>/test/**/*.test.js']}\n",
		"test/kept.test.js": "console.log('ok')\n",
		"test/ignored.txt":  "not a test\n",
	}, []string{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"jest.config.js", "package.json", "test/ignored.txt", "test/kept.test.js"}
	if !slices.Equal(got, want) {
		t.Fatalf("inferred files = %v, want %v", got, want)
	}
}

func TestNPMCheckFilesExplicitManifestCannotBypassInference(t *testing.T) {
	_, err := normalizeNPMFixture(t, "node test/runner.js", map[string]string{
		"test/runner.js": "require('./' + name)\n",
	}, []string{"package.json"})
	if err == nil || contract.PublicError(err).Code != ports.ErrInvalidSpec {
		t.Fatalf("unsafe npm script accepted with explicit manifest: %v", err)
	}
}

func TestGoCheckFilesInference(t *testing.T) {
	files := map[string]string{
		"go.mod":      "module example.com/demo\n\ngo 1.27.4\n",
		"add.go":      "package demo\n\nfunc Add(a, b int) int { return a + b }\n",
		"add_test.go": "package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n",
	}
	got, err := normalizeCheckFixture(t, files, []string{"add_test.go"}, []any{[]any{"go", "test", "-race", "./..."}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"add_test.go", "go.mod"}
	if !slices.Equal(got, want) {
		t.Fatalf("inferred files = %v, want %v", got, want)
	}
}

func TestGoCheckFilesInferenceEmptyDeclared(t *testing.T) {
	files := map[string]string{
		"go.mod":      "module example.com/demo\n\ngo 1.27.4\n",
		"add.go":      "package demo\n\nfunc Add(a, b int) int { return a + b }\n",
		"add_test.go": "package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n",
	}
	got, err := normalizeCheckFixture(t, files, []string{}, []any{[]any{"go", "test", "-race", "./..."}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"go.mod"}; !slices.Equal(got, want) {
		t.Fatalf("inferred files = %v, want %v", got, want)
	}
}

func TestGoCheckFilesInferenceSkipsDirectoryChange(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"-C", []string{"go", "test", "-C", "subdir", "./..."}},
		{"--C=", []string{"go", "test", "--C=subdir", "./..."}},
		{"-modfile", []string{"go", "test", "-modfile", "other.mod", "./..."}},
		{"--modfile=", []string{"go", "test", "--modfile=other.mod", "./..."}},
		{"-overlay", []string{"go", "test", "-overlay", "overlay.json", "./..."}},
		{"--overlay=", []string{"go", "test", "--overlay=overlay.json", "./..."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := normalizeCheckFixture(t, map[string]string{
				"go.mod": "module example.com/demo\n\ngo 1.27.4\n",
			}, []string{}, []any{tc.argv})
			if err == nil {
				t.Fatalf("go test %v accepted without declared check_files", tc.argv)
			}
			api := contract.PublicError(err)
			if api.Code != ports.ErrInvalidSpec ||
				api.Message != "check_files requires command acceptance and 1 to 64 declared or inferred files." {
				t.Fatalf("go test %v rejected for %s (%s), want missing inferred files", tc.argv, api.Code, api.Message)
			}
		})
	}
}

func TestGoCheckFilesInferenceKeepsOnlyDeclaredFileForFlaggedRuns(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"-C", []string{"go", "test", "-C", "subdir", "./..."}},
		{"--C=", []string{"go", "test", "--C=subdir", "./..."}},
		{"-modfile", []string{"go", "test", "-modfile", "other.mod", "./..."}},
		{"--modfile=", []string{"go", "test", "--modfile=other.mod", "./..."}},
		{"-overlay", []string{"go", "test", "-overlay", "overlay.json", "./..."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeCheckFixture(t, map[string]string{
				"go.mod":             "module example.com/demo\n\ngo 1.27.4\n",
				"subdir/sub_test.go": "package subdir\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) {}\n",
			}, []string{"subdir/sub_test.go"}, []any{tc.argv})
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"subdir/sub_test.go"}; !slices.Equal(got, want) {
				t.Fatalf("files = %v, want %v", got, want)
			}
		})
	}
}

func TestGoCheckFilesSymlinkRootGoModRejected(t *testing.T) {
	_, err := normalizeCheckFixture(t, map[string]string{
		"target.mod":  "module example.com/demo\n\ngo 1.27.4\n",
		"sub_test.go": "package demo\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) {}\n",
	}, []string{"sub_test.go"}, []any{[]any{"go", "test", "./..."}}, func(root string) {
		if err := os.Symlink("target.mod", filepath.Join(root, "go.mod")); err != nil {
			t.Fatal(err)
		}
	})
	if err == nil || contract.PublicError(err).Code != ports.ErrInvalidSpec {
		t.Fatalf("symlink go.mod accepted: %v", err)
	}
}

func TestGoCheckFilesInferenceStopsAtArgsBoundary(t *testing.T) {
	files := map[string]string{
		"go.mod":      "module example.com/demo\n\ngo 1.27.4\n",
		"add.go":      "package demo\n\nfunc Add(a, b int) int { return a + b }\n",
		"add_test.go": "package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n",
	}
	for _, argv := range [][]any{
		{"go", "test", "./...", "-args", "-modfile", "fixture"},
		{"go", "test", "./...", "--args", "--modfile", "fixture"},
	} {
		got, err := normalizeCheckFixture(t, files, []string{"add_test.go"}, []any{argv})
		if err != nil {
			t.Fatalf("go test %v: %v", argv, err)
		}
		if want := []string{"add_test.go", "go.mod"}; !slices.Equal(got, want) {
			t.Fatalf("go test %v files = %v, want %v", argv, got, want)
		}
	}
}

func TestGoCheckFilesWorkspaceDeclaredFiles(t *testing.T) {
	files := map[string]string{
		"go.work":          "go 1.27.4\n\nuse ./sub\n",
		"sub/go.mod":       "module example.com/sub\n\ngo 1.27.4\n",
		"sub/main.go":      "package main\n\nfunc main() {}\n",
		"sub/main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestMain(t *testing.T) {}\n",
	}
	declared := []string{"go.work", "sub/go.mod", "sub/main_test.go"}
	got, err := normalizeCheckFixture(t, files, declared, []any{[]any{"go", "test", "./sub/..."}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"go.work", "sub/go.mod", "sub/main_test.go"}; !slices.Equal(got, want) {
		t.Fatalf("workspace files = %v, want %v", got, want)
	}
}

func TestGoCheckFilesWorkspaceWithoutRootGoModRejected(t *testing.T) {
	_, err := normalizeCheckFixture(t, map[string]string{
		"go.work":          "go 1.27.4\n\nuse ./sub\n",
		"sub/go.mod":       "module example.com/sub\n\ngo 1.27.4\n",
		"sub/main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestMain(t *testing.T) {}\n",
	}, []string{}, []any{[]any{"go", "test", "./sub/..."}})
	if err == nil || contract.PublicError(err).Code != ports.ErrInvalidSpec {
		t.Fatalf("workspace without declared check_files accepted: %v", err)
	}
}

func TestGoCheckFilesExplicitMissingFileStillRejected(t *testing.T) {
	_, err := normalizeCheckFixture(t, map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.27.4\n",
	}, []string{"missing.txt"}, []any{[]any{"go", "test", "./..."}})
	if err == nil || contract.PublicError(err).Code != ports.ErrInvalidSpec {
		t.Fatalf("explicit missing check file accepted: %v", err)
	}
}

func normalizeNPMFixture(t *testing.T, script string, files map[string]string, declared []string) ([]string, error) {
	t.Helper()
	files["package.json"] = `{"scripts":{"test":"` + script + `"}}`
	return normalizeCheckFixture(t, files, declared, []any{[]any{"npm", "test"}})
}

func normalizeCheckFixture(t *testing.T, files map[string]string, declared []string, checks []any, setup ...func(string)) ([]string, error) {
	t.Helper()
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
	for name, data := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, fn := range setup {
		fn(root)
	}
	git("init", "-q")
	git("add", ".")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()}
	repo, err := codec.ResolveRepository(t.Context(), root)
	if err != nil {
		return nil, err
	}
	repo.Alias = "fixture"
	raw := map[string]any{
		"schema_version": 1, "repo": repo.Alias, "base_ref": base, "check_files": declared,
		"worker_contract": map[string]any{
			"objective": "fixture", "scope": "fixture", "authorization": "fixture",
			"acceptance": []any{map[string]any{"id": "test", "kind": "command", "description": "check", "checks": checks}},
		},
	}
	doc, err := contract.Encode(raw)
	if err != nil {
		return nil, err
	}
	spec, err := codec.NormalizeTask(t.Context(), ports.SpecNormalization{Repository: repo, Source: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: doc}})
	if err != nil {
		return nil, err
	}
	got := make([]string, 0, len(spec.CheckFiles.Files))
	for _, file := range spec.CheckFiles.Files {
		got = append(got, file.Path)
	}
	return got, nil
}
