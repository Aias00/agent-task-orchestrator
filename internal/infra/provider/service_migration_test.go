package provider

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestEmbeddedPiGuardResolvesSymlinksBeforeParentSegments(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to execute the shipped Pi extension")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("ATO_HOME", filepath.Join(dir, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	root := filepath.Join(dir, "repo")
	for _, path := range []string{filepath.Join(root, "inside"), filepath.Join(dir, "external", "nested")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "inside", "ok"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"internal": "inside", "absolute": filepath.Join(root, "inside"), "y": filepath.Join(dir, "external", "nested"), "x": "y/../outside", "sensitive": ".GIT/../inside", "loop": "loop"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	guard, err := asset(dir, "pi-path-guard.mjs")
	if err != nil {
		t.Fatal(err)
	}
	const js = `
import {pathToFileURL} from 'node:url'
import assert from 'node:assert/strict'
const [guard,root]=process.argv.slice(1)
const {allowed}=await import(pathToFileURL(guard))
for(const p of ['x','y/../outside','.GIT/config','.ENV','.cursor/mcp.json','.CuRsOr/mcp.json','sensitive/ok','loop','../outside','inside/../../outside','bad\u0000name'])
  assert.equal(allowed(root,p,'write',false),false,p)
for(const p of ['inside/ok','internal/ok','internal/../new','absolute/ok','new/path',root+'/internal/ok'])
  assert.equal(allowed(root,p,'write',false),true,p)
assert.equal(allowed(root,'internal/ok','write',true),false)
`
	cmd := exec.CommandContext(t.Context(), node, "--input-type=module", "-e", js, guard, root)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("embedded guard: %s %v", out, err)
	}
}
