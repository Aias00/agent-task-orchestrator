package integrationtests

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestLocalParentCLIValidateAndReplay(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("set ATO_INTEGRATION_GIT=1 to enable isolated Git fixtures")
	}
	root := isolated(t)
	repo := filepath.Join(root, "repo")
	must(t, os.Mkdir(repo, 0o700))
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo,
			"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = []string{"HOME=" + root, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init")
	git("commit", "--allow-empty", "-m", "base")
	base := git("rev-parse", "HEAD")
	stub := filepath.Join(root, ".local/share/ctask-agent-clis/node_modules/.bin/codex")
	must(t, os.MkdirAll(filepath.Dir(stub), 0o700))
	must(t, os.WriteFile(stub, []byte("#!/bin/sh\nexit 99\n"), 0o700))
	_, err := host.Maintenance(t.Context(), host.LayoutFromEnv(), "initialize", "local")
	must(t, err)
	services, err := host.Bootstrap(t.Context())
	must(t, err)
	t.Cleanup(func() { must(t, services.Close()) })
	raw, err := os.ReadFile(filepath.Join("..", "..", "examples", "parent-task.json"))
	must(t, err)
	doc := decode[map[string]any](t, raw)
	doc["repo"] = "../repo"
	spec := filepath.Join(root, "specs", "parent.json")
	must(t, os.Mkdir(filepath.Dir(spec), 0o700))
	writeSpec := func() {
		t.Helper()
		raw, err := json.Marshal(doc)
		must(t, err)
		must(t, os.WriteFile(spec, raw, 0o600))
	}
	writeSpec()

	call := func(code ports.ErrorCode, args ...string) json.RawMessage {
		t.Helper()
		var out, stderr bytes.Buffer
		exit := cli.Run(t.Context(), cli.Options{Host: services, Gateway: services.Gateway, Out: &out, Err: &stderr}, args)
		reply := decode[envelope.Result](t, out.Bytes())
		requireReply(t, reply, code)
		want := 0
		if code != "" {
			want = envelope.ExitCode(code)
		}
		if exit != want {
			t.Fatalf("exit = %d, stderr: %s", exit, &stderr)
		}
		return reply.Data
	}
	flags := []string{"--repo", repo, "--spec", spec}
	preview := decode[struct {
		Valid       bool     `json:"valid"`
		Role        string   `json:"role"`
		Backend     string   `json:"backend"`
		Repo        string   `json:"repo"`
		Base        string   `json:"base_commit"`
		Digest      string   `json:"spec_sha256"`
		MaxParallel int      `json:"max_parallel"`
		Order       []string `json:"order"`
		Children    []struct {
			Key        string                `json:"child_key"`
			Scope      ports.ValidationScope `json:"validation_scope"`
			Acceptance []struct{ Checks [][]string }
		}
	}](t, call("", append([]string{"project", "validate"}, flags...)...))
	if !preview.Valid || preview.Role != "parent" || preview.Backend != "local" || preview.Repo != repo ||
		preview.Base != base || preview.MaxParallel != 3 {
		t.Fatalf("unexpected parent preview: %+v", preview)
	}
	if len(preview.Children) != 4 || preview.Children[0].Key != "alpha" || preview.Children[0].Scope != ports.ValidationFocused ||
		len(preview.Children[0].Acceptance) != 1 || len(preview.Children[0].Acceptance[0].Checks) != 1 {
		t.Fatalf("CLI preview lost the example's declared scope or checks: %+v", preview.Children)
	}
	ids, err := services.Parents.LocalParentIDs(t.Context())
	must(t, err)
	if len(ids) != 0 {
		t.Fatalf("validation created %v", ids)
	}

	run := append([]string{"run", "--request-id", "parent-cli-fixture"}, flags...)
	first := call("", run...)
	receipt := decode[ports.SubmissionReceipt](t, first)
	p, err := services.Parents.Parent(t.Context(), receipt.Task.ID)
	must(t, err)
	definition := decode[struct {
		Order []string `json:"order"`
	}](t, p.Definition.Document)
	if string(p.Definition.Digest) != preview.Digest || p.Definition.Spec.Base != ports.GitOID(base) ||
		p.Task.Repository.Root != repo || !reflect.DeepEqual(preview.Order, []string{"alpha", "beta", "gamma", "join"}) ||
		!reflect.DeepEqual(preview.Order, definition.Order) ||
		len(p.Children) != 4 || receipt.Final == nil {
		t.Fatalf("stored parent differs from preview or receipt: %s", p.Task.ID)
	}
	call("", "system", "drain", "--mode", "drain")
	if replay := call("", run...); !bytes.Equal(first, replay) {
		t.Fatalf("parent replay changed the receipt: %s", replay)
	}
	doc["max_parallel"] = float64(2)
	writeSpec()
	call(ports.ErrRequestConflict, run...)
	doc["children"] = []any{}
	writeSpec()
	call(ports.ErrInvalidSpec, append([]string{"project", "validate"}, flags...)...)
	call(ports.ErrRequestConflict, run...)
	call(ports.ErrInvalidSpec, append([]string{"run", "--request-id", "invalid-parent-cli-fixture"}, flags...)...)
	ids, err = services.Parents.LocalParentIDs(t.Context())
	must(t, err)
	if !reflect.DeepEqual(ids, []ports.TaskID{receipt.Task.ID}) {
		t.Fatalf("expected only the original parent, got %v", ids)
	}
}
