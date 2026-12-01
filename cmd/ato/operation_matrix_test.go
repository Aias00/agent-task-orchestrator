package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestOperationMatrixStdio(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	exe, err := os.Executable()
	requireNoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	env := []string{"HOME=" + root, "ATO_HOME=" + filepath.Join(root, "ato"),
		"CODEX_HOME=" + filepath.Join(root, "codex"), "PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"ATO_SERVER_TOKEN_MATRIX=" + strings.Repeat("p", 32)}
	cmd := func(bin string, args ...string) *exec.Cmd {
		p := exec.CommandContext(ctx, bin, args...)
		p.Dir, p.Env = root, env
		return p
	}
	run := func(bin string, args ...string) {
		t.Helper()
		if out, err := cmd(bin, args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	repo := filepath.Join(root, "repo")
	run("git", "init", "--quiet", "--template=", repo)
	run(exe, "--ato-cli-fixture", "system", "initialize", "--confirm")
	config := filepath.Join(root, "config.json")
	data := map[string]any{
		"allowed_hosts":   []string{"fixture.invalid"},
		"repositories":    map[string]string{"demo": repo},
		"stdio_principal": "reader",
		"principals": map[string]any{"reader": map[string]any{
			"token_env": "ATO_SERVER_TOKEN_MATRIX", "scopes": []string{"read"}, "repositories": []string{"demo"},
		}},
	}
	raw, err := json.Marshal(data)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(config, raw, 0o600))
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "matrix-fixture", Version: "1"}, nil)
	process := cmd(exe, "--ato-cli-fixture", "mcp", "--stdio", "--config", config)
	var stderr bytes.Buffer
	process.Stderr = &stderr
	session, err := client.Connect(ctx, &mcpsdk.CommandTransport{Command: process}, nil)
	if err != nil {
		t.Fatalf("stdio initialize: %v\n%s", err, &stderr)
	}
	defer func() { requireNoError(t, session.Close()) }()
	if init := session.InitializeResult(); init == nil || init.ServerInfo.Name != "ato" {
		t.Fatalf("unexpected stdio handshake: %+v", init)
	}
	tools, err := session.ListTools(ctx, nil)
	requireNoError(t, err)
	seen := map[string]bool{}
	for _, tool := range tools.Tools {
		seen[tool.Name] = true
	}
	if !seen["ato_repositories"] || seen["ato_submit"] || seen["ato_answer"] {
		t.Fatalf("stdio uses wrong principal: %+v", seen)
	}
	result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "ato_repositories", Arguments: map[string]any{}})
	requireNoError(t, err)
	got, err := json.Marshal(result.StructuredContent)
	requireNoError(t, err)
	var output struct {
		OK   bool
		Data struct{ Repositories []struct{ Alias string } }
	}
	requireNoError(t, json.Unmarshal(got, &output))
	if result.IsError || !output.OK || len(output.Data.Repositories) != 1 || output.Data.Repositories[0].Alias != "demo" {
		t.Fatalf("unexpected stdio tool result: %s", got)
	}
}
