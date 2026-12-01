package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const toolPath = "/usr/bin:/bin"

func TestPythonInstallShellAndDistribution(t *testing.T) {
	source := distributionRepoRoot(t)
	script := filepath.Join(source, "install.sh")
	if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("shell syntax: %v\n%s", err, out)
	}

	t.Run("stdin decoy", func(t *testing.T) {
		f := newPythonInstallFixture(t, source, "venv")
		decoys := map[string]string{"sh": "#!/bin/sh\n", "pyproject.toml": "[project]\nname='decoy'\n"}
		for file, text := range decoys {
			requireNoError(t, os.WriteFile(filepath.Join(f.root, file), []byte(text), 0600))
		}
		requireNoError(t, os.Mkdir(filepath.Join(f.root, "ato"), 0700))
		for _, tc := range []struct {
			name, want string
			env, args  []string
		}{
			{name: "git unavailable", want: "ATO requires Git.", env: append(slices.Clone(f.env), "PATH="+filepath.Join(f.root, "missing-bin"))},
			{name: "decoy is not a checkout", want: "--editable requires running install.sh from a local checkout", env: f.env, args: []string{"-s", "--", "--editable"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cmd := f.command(t, "/bin/sh", tc.args...)
				cmd.Env = tc.env
				cmd.Stdin = bytes.NewReader(readDistributionFile(t, script))
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.TrimSpace(string(out)) != tc.want {
					t.Fatalf("stdin installer = %v, %q, want exit 1 and %q", err, out, tc.want)
				}
				requireDistributionAbsent(t, filepath.Join(f.home, ".local"), f.bin, f.venv, f.skills, f.gitMarker)
				for file, want := range decoys {
					if got := readDistributionFile(t, filepath.Join(f.root, file)); string(got) != want {
						t.Errorf("stdin installer modified decoy %s", file)
					}
				}
			})
		}
	})

	t.Run("editable", func(t *testing.T) {
		f := newPythonInstallFixture(t, source, "venv")
		site := f.install(t, true)
		requireDistributionAbsent(t, filepath.Join(site, "ato"))
	})
	t.Run("installed", func(t *testing.T) {
		f := newPythonInstallFixture(t, source, "venv")
		site := f.install(t, false)
		guard := filepath.Join("ato", "adapters", "pi-path-guard.mjs")
		if !bytes.Equal(readDistributionFile(t, filepath.Join(site, guard)), readDistributionFile(t, filepath.Join(source, guard))) {
			t.Error("installed Pi path guard differs from the package source")
		}
		requireDistributionAbsent(t, filepath.Join(f.venv, "share/ato/integrations"), filepath.Join(site, "ato_editable.pth"))
	})
}

func TestPythonInstallModeSwitchAndQuotedLauncher(t *testing.T) {
	source := distributionRepoRoot(t)
	// All substitutions are inert path text. Their marker files detect shell evaluation.
	f := newPythonInstallFixture(t, source, "venv '$(touch launcher-injected) `touch backtick-injected` \"quoted\" ")
	site := f.install(t, false)
	distInfo := filepath.Join(site, "agent_task_orchestrator-2.0.dist-info")
	staleEditable := []string{
		filepath.Join(site, "__editable__.agent_task_orchestrator-2.0.pth"),
		filepath.Join(site, "__editable___agent_task_orchestrator_2_0_finder.py"),
	}
	seedEditableMetadata := func() {
		t.Helper()
		for _, file := range staleEditable {
			requireNoError(t, os.WriteFile(file, nil, 0600))
		}
		requireNoError(t, os.Mkdir(distInfo, 0700))
	}
	staleSkills := []string{
		filepath.Join(f.skills, "ato", "references", "stale.md"),
		filepath.Join(f.skills, "ato", "templates", "stale.md"),
	}
	for _, file := range staleSkills {
		requireNoError(t, os.WriteFile(file, nil, 0700))
	}
	requireNoError(t, os.Chmod(filepath.Join(f.skills, "ato", "SKILL.md"), 0700))

	seedEditableMetadata()
	f.install(t, true)
	pth := filepath.Join(site, "ato_editable.pth")
	if got := strings.TrimSpace(string(readDistributionFile(t, pth))); got != source {
		t.Errorf("editable .pth = %q, want %q", got, source)
	}
	requireDistributionAbsent(t, filepath.Join(site, "ato"), distInfo)
	requireDistributionAbsent(t, staleEditable...)
	requireDistributionAbsent(t, staleSkills...)

	seedEditableMetadata()
	f.install(t, false)
	info, err := os.Stat(filepath.Join(site, "ato"))
	requireNoError(t, err)
	if !info.IsDir() {
		t.Error("installed mode must restore the copied ato package")
	}
	requireDistributionAbsent(t, distInfo, pth)
	requireDistributionAbsent(t, staleEditable...)
	requireDistributionAbsent(t, staleSkills...)
}

type pythonInstallFixture struct {
	root, home, source, bin, venv, skills, gitMarker, python string
	env                                                      []string
}

func newPythonInstallFixture(t *testing.T, source, venvName string) pythonInstallFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	f := pythonInstallFixture{
		root: root, source: source, home: filepath.Join(root, "home"),
		bin: filepath.Join(root, "bin"), venv: filepath.Join(root, venvName), skills: filepath.Join(root, "skills"),
		gitMarker: filepath.Join(root, "git-called"), python: distributionPython(t),
	}
	tools := filepath.Join(root, "tools")
	requireNoError(t, os.Mkdir(f.home, 0700))
	requireNoError(t, os.Mkdir(tools, 0700))
	// Git is required on PATH. A local install must never invoke the remote fallback.
	requireNoError(t, os.WriteFile(filepath.Join(tools, "git"), []byte("#!/bin/sh\n: > \"$ATO_TEST_GIT_MARKER\"\nexit 99\n"), 0700))
	f.env = []string{
		"PATH=" + tools + string(os.PathListSeparator) + toolPath, "HOME=" + f.home, "TMPDIR=" + root,
		"ATO_HOME=" + filepath.Join(root, "ato-state"), "CODEX_HOME=" + filepath.Join(root, "codex"),
		"ATO_INSTALL_PYTHON=" + f.python, "ATO_TEST_GIT_MARKER=" + f.gitMarker,
		"PIP_NO_INDEX=1", "PIP_CONFIG_FILE=" + os.DevNull, "PYTHONDONTWRITEBYTECODE=1", "PYTHONNOUSERSITE=1",
	}
	return f
}

func (f pythonInstallFixture) command(t *testing.T, exe string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), exe, args...)
	cmd.Dir, cmd.Env = f.root, f.env
	return cmd
}

func (f pythonInstallFixture) install(t *testing.T, editable bool) string {
	t.Helper()
	args := []string{filepath.Join(f.source, "install.sh"), "--bin-dir", f.bin, "--venv-dir", f.venv, "--skills-dir", f.skills}
	if editable {
		args = append(args, "--editable")
	}
	if out, err := f.command(t, "/bin/sh", args...).CombinedOutput(); err != nil {
		t.Fatalf("installer (editable=%t): %v\n%s", editable, err, out)
	}
	launcher := filepath.Join(f.bin, "ato")
	siteDirs, err := filepath.Glob(filepath.Join(f.venv, "lib", "python*", "site-packages"))
	requireNoError(t, err)
	if len(siteDirs) != 1 {
		t.Fatalf("venv site-packages directories = %q, want exactly one", siteDirs)
	}
	site := siteDirs[0]
	version := pythonOutput(t, f.command(t, f.python, "-IB", "-c",
		"import sys; sys.path.insert(0, sys.argv[1]); import ato; print(ato.__version__)", f.source))
	if out := pythonOutput(t, f.command(t, launcher, "--version")); out != "ato "+version {
		t.Errorf("launcher version = %q, want %q", out, "ato "+version)
	}
	pkg := site
	if editable {
		pkg = f.source
	}
	loaded := pythonOutput(t, f.command(t, filepath.Join(f.venv, "bin", "python"), "-IB", "-c", "import ato; print(ato.__file__)"))
	if want := filepath.Join(pkg, "ato", "__init__.py"); loaded != want {
		t.Errorf("package loaded from %q, want %q", loaded, want)
	}
	requireDistributionFileMode(t, launcher, 0755)
	requireDistributionAbsent(t, filepath.Join(f.bin, "ato.tmp"), f.gitMarker,
		filepath.Join(f.root, "launcher-injected"), filepath.Join(f.root, "backtick-injected"))

	bundle := filepath.Join(f.source, skillBundle)
	copied := filepath.Join(f.skills, "ato")
	requireDistributionFileMode(t, filepath.Join(copied, "SKILL.md"), 0644)
	requireNoError(t, filepath.WalkDir(bundle, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(bundle, file)
		if err != nil {
			return err
		}
		installed := filepath.Join(copied, relative)
		if !bytes.Equal(readDistributionFile(t, file), readDistributionFile(t, installed)) {
			t.Errorf("installed skill file %s differs from source", relative)
		}
		return nil
	}))
	requireNoError(t, filepath.WalkDir(copied, func(file string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			requireDistributionFileMode(t, file, 0644)
		}
		return err
	}))
	return site
}

func requireDistributionFileMode(t *testing.T, file string, mode fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(file)
	requireNoError(t, err)
	if info.Mode() != mode {
		t.Errorf("%s mode = %s, want regular file with mode %04o", file, info.Mode(), mode)
	}
}

func requireDistributionAbsent(t *testing.T, files ...string) {
	t.Helper()
	for _, file := range files {
		if _, err := os.Lstat(file); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s should be absent, stat error = %v", file, err)
		}
	}
}

func distributionPython(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"python3.12", "python3", "python3.13", "python3.14"} {
		exe, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		cmd := exec.CommandContext(t.Context(), exe, "-IBS", "-c", "import sys; raise SystemExit(sys.version_info < (3, 12))")
		cmd.Env = []string{"PATH=" + toolPath, "HOME=" + t.TempDir()}
		if err := cmd.Run(); err == nil {
			return exe
		}
	}
	t.Fatal("Python 3.12+ is required to test the Python distribution")
	return ""
}

func pythonOutput(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("%s: %v\n%s", cmd.Path, err, exit.Stderr)
		}
		t.Fatalf("%s: %v", cmd.Path, err)
	}
	return strings.TrimSpace(string(out))
}

func TestPythonPackageTopLevelImportsAreAcyclic(t *testing.T) {
	python := distributionPython(t)
	requireNoError(t, checkPythonTopLevelImportCycles(t, python, distributionRepoRoot(t)))

	root := t.TempDir()
	pkg := filepath.Join(root, "ato")
	requireNoError(t, os.Mkdir(pkg, 0700))
	requireNoError(t, os.WriteFile(filepath.Join(pkg, "first.py"), []byte("import ato.second\n"), 0600))
	second := filepath.Join(pkg, "second.py")
	requireNoError(t, os.WriteFile(second, []byte("def deferred():\n    from ato.first import name\n"), 0600))
	requireNoError(t, checkPythonTopLevelImportCycles(t, python, root))
	requireNoError(t, os.WriteFile(second, []byte("from ato.first import name\n"), 0600))
	if err := checkPythonTopLevelImportCycles(t, python, root); err == nil || err.Error() != "circular top-level import: ato.second -> ato.first" {
		t.Fatalf("import cycle for the two-module fixture = %v", err)
	}
}

func checkPythonTopLevelImportCycles(t *testing.T, python, root string) error {
	t.Helper()
	// Ask Python only for the imports represented by its AST. Go owns module
	// names, graph construction, traversal, and all assertions.
	const readImports = `
import ast
import json
import sys
from pathlib import Path

def imports(filename):
    result = []
    for node in ast.parse(Path(filename).read_text(encoding="utf-8"), filename).body:
        if isinstance(node, ast.ImportFrom) and node.module:
            result.append(node.module)
        elif isinstance(node, ast.Import):
            result.extend(alias.name for alias in node.names)
    return result

print(json.dumps([imports(filename) for filename in sys.argv[1:]]))
`
	var files, modules []string
	requireNoError(t, filepath.WalkDir(filepath.Join(root, "ato"), func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(file) != ".py" {
			return err
		}
		relative, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		module := strings.TrimSuffix(filepath.ToSlash(relative), ".py")
		module = strings.TrimSuffix(module, "/__init__")
		files = append(files, file)
		modules = append(modules, strings.ReplaceAll(module, "/", "."))
		return nil
	}))
	if len(modules) == 0 {
		t.Fatal("no Python package modules found")
	}
	cmd := exec.CommandContext(t.Context(), python, append([]string{"-IBS", "-c", readImports}, files...)...)
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + toolPath, "HOME=" + t.TempDir()}
	var imports [][]string
	requireNoError(t, json.Unmarshal([]byte(pythonOutput(t, cmd)), &imports))
	if len(imports) != len(modules) {
		t.Fatalf("Python AST returned imports for %d files, want %d", len(imports), len(modules))
	}

	graph := make(map[string][]string, len(modules))
	for i, module := range modules {
		graph[module] = imports[i]
	}
	visiting, visited := make(map[string]bool), make(map[string]bool)
	var visit func(string) error
	visit = func(module string) error {
		visiting[module] = true
		for _, dependency := range graph[module] {
			if visiting[dependency] {
				return fmt.Errorf("circular top-level import: %s -> %s", module, dependency)
			}
			if _, local := graph[dependency]; local && !visited[dependency] {
				if err := visit(dependency); err != nil {
					return err
				}
			}
		}
		delete(visiting, module)
		visited[module] = true
		return nil
	}
	for _, module := range modules {
		if !visited[module] {
			if err := visit(module); err != nil {
				return err
			}
		}
	}
	return nil
}
