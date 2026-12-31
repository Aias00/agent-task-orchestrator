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

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestLocalParentCLIValidateAndReplay(t *testing.T) {
	requireGitIntegration(t)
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
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "examples", "parent-task.json"))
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

func TestParentValidateEvidencePlan(t *testing.T) {
	requireGitIntegration(t)
	f, raw := prepareGitGraph(t, 2, "true", false, graphChild{name: "beta"}, graphChild{name: "alpha"})
	f.app.Codec = f.executor.Codec
	services := &host.Services{App: f.app, Queries: f.queries}
	specPath := filepath.Join(f.root, "parent.json")
	validate := func(t *testing.T, spec map[string]any, wantCode ports.ErrorCode) envelope.Result {
		t.Helper()
		encoded, err := json.Marshal(spec)
		must(t, err)
		must(t, os.WriteFile(specPath, encoded, 0o600))
		var out, stderr bytes.Buffer
		exit := cli.Run(f.ctx, cli.Options{Host: services, Gateway: f.gw, Out: &out, Err: &stderr},
			[]string{"project", "validate", "--repo", f.repo.Root, "--spec", specPath})
		reply := decode[envelope.Result](t, out.Bytes())
		requireReply(t, reply, wantCode)
		want := 0
		if wantCode != "" {
			want = envelope.ExitCode(wantCode)
		}
		if exit != want {
			t.Fatalf("validate exit = %d, want %d. stderr: %s", exit, want, &stderr)
		}
		return reply
	}

	type contribution struct {
		ChildKey    string              `json:"child_key"`
		CriterionID string              `json:"criterion_id"`
		Kind        ports.CriterionKind `json:"kind"`
	}
	type planEntry struct {
		ID            string              `json:"criterion_id"`
		Kind          ports.CriterionKind `json:"kind"`
		Status        string              `json:"status"`
		Hint          string              `json:"hint"`
		Contributions []contribution      `json:"contributions"`
	}
	type preview struct {
		Digest       ports.SHA256      `json:"spec_sha256"`
		EvidencePlan []planEntry       `json:"evidence_plan"`
		Order        []string          `json:"order"`
		Acceptance   []ports.Criterion `json:"acceptance"`
		Children     []struct {
			Key        string            `json:"child_key"`
			Acceptance []ports.Criterion `json:"acceptance"`
		} `json:"children"`
	}

	spec := decode[map[string]any](t, raw)
	spec["repo"] = f.repo.Root
	t.Run("legacy", func(t *testing.T) {
		reply := validate(t, spec, "")
		fields := decode[map[string]json.RawMessage](t, reply.Data)
		delete(fields, "evidence_plan")
		comparisons := decode[[]contract.ChildComparison](t, fields["scope_comparisons"])
		if len(comparisons) != 1 || comparisons[0].Left != "alpha" || comparisons[0].Right != "beta" ||
			comparisons[0].Status != "scope_unknown" || !comparisons[0].ReadScopeUnknown || len(comparisons[0].Overlaps) != 0 {
			t.Fatalf("unexpected comparison for undeclared scopes: %+v", comparisons)
		}
		delete(fields, "scope_comparisons")
		wantKeys := []string{"valid", "role", "repo", "spec_sha256", "base_commit", "max_parallel",
			"execution_policy", "execution_deadline", "backend", "order", "dependency_graph",
			"intervention_destination", "intervention_next_step"}
		if len(fields) != len(wantKeys) {
			t.Fatalf("legacy summary fields changed: %s", reply.Data)
		}
		for _, key := range wantKeys {
			if _, present := fields[key]; !present {
				t.Fatalf("legacy summary lost %q: %s", key, reply.Data)
			}
		}
		delivery := decode[ports.InterventionDelivery](t, fields["intervention_destination"])
		if delivery.Destination != "workbench" || delivery.State != ports.NoticeUnsupported ||
			delivery.Reason != "NO_ORIGIN_DESTINATION" || decode[string](t, fields["intervention_next_step"]) == "" {
			t.Fatalf("missing workbench fallback for local preview: %s", reply.Data)
		}
		got := decode[preview](t, reply.Data)
		if !reflect.DeepEqual(got.Order, []string{"alpha", "beta"}) ||
			len(got.EvidencePlan) != 1 || got.EvidencePlan[0].ID != "check" ||
			got.EvidencePlan[0].Status != "unmapped" || got.EvidencePlan[0].Hint == "" {
			t.Fatalf("legacy plan inferred a mapping from identical criterion IDs: %s", reply.Data)
		}
	})

	worker := spec["worker_contract"].(map[string]any)
	marker := filepath.Join(f.root, "check-executed")
	check := worker["acceptance"].([]any)[0].(map[string]any)
	check["description"] = "Run at final acceptance"
	check["checks"] = [][]string{{"/bin/sh", "-c", "touch \"$1\"", "fixture", marker}}
	worker["acceptance"] = []any{
		map[string]any{"id": "integrated", "kind": "manual", "description": "Verify the integration"},
		map[string]any{"id": "final-review", "kind": "manual", "description": "Review the integrated product", "final_only": true},
		check,
	}
	children := spec["children"].([]any)
	beta := children[0].(map[string]any)["worker_contract"].(map[string]any)
	betaCriterion := beta["acceptance"].([]any)[0].(map[string]any)
	betaCriterion["covers_parent"] = []string{"integrated"}
	alpha := children[1].(map[string]any)["worker_contract"].(map[string]any)
	alpha["acceptance"] = append(alpha["acceptance"].([]any), map[string]any{
		"id": "inspect", "kind": "manual", "description": "Inspect alpha", "covers_parent": []string{"integrated"},
	})
	alpha["acceptance"].([]any)[0].(map[string]any)["covers_parent"] = []string{"integrated"}
	t.Run("declared_plan", func(t *testing.T) {
		reply := validate(t, spec, "")
		got := decode[preview](t, reply.Data)
		if len(got.EvidencePlan) != 3 {
			t.Fatalf("preview lost a parent acceptance criterion: %s", reply.Data)
		}
		hint := got.EvidencePlan[2].Hint
		want := []planEntry{
			{ID: "integrated", Kind: ports.ManualCriterion, Status: "child_mapped", Contributions: []contribution{
				{ChildKey: "alpha", CriterionID: "check", Kind: ports.CommandCriterion},
				{ChildKey: "alpha", CriterionID: "inspect", Kind: ports.ManualCriterion},
				{ChildKey: "beta", CriterionID: "check", Kind: ports.CommandCriterion},
			}},
			{ID: "final-review", Kind: ports.ManualCriterion, Status: "final_only", Contributions: []contribution{}},
			{ID: "check", Kind: ports.CommandCriterion, Status: "unmapped", Hint: hint, Contributions: []contribution{}},
		}
		if !reflect.DeepEqual(got.EvidencePlan, want) || !strings.Contains(hint, "covers_parent") || !strings.Contains(hint, "final_only") {
			t.Fatalf("unexpected evidence plan: %s", reply.Data)
		}
		if len(got.Acceptance) != 3 || !got.Acceptance[1].FinalOnly || len(got.Children) != 2 || got.Children[0].Key != "alpha" ||
			len(got.Children[0].Acceptance) != 2 ||
			!reflect.DeepEqual(got.Children[0].Acceptance[0].Checks, [][]string{{"/bin/sh", "-c", "test -f alpha.txt"}}) {
			t.Fatalf("summary lost the verification details: %s", reply.Data)
		}
		source, err := os.ReadFile(specPath)
		must(t, err)
		definition, err := f.executor.Codec.NormalizeParent(f.ctx, ports.SpecNormalization{
			Source: ports.SpecSource{LocalRepoPath: f.repo.Root, RawSpec: source},
		})
		must(t, err)
		if got.Digest != definition.Digest {
			t.Fatalf("preview digest = %s, dispatch digest = %s", got.Digest, definition.Digest)
		}
		reloaded, err := contract.ReadFrozenParent(definition.Document, definition.Digest, definition.Spec.Repo)
		must(t, err)
		if !reflect.DeepEqual(reloaded.Spec.Contract.Acceptance, got.Acceptance) {
			t.Fatalf("frozen parent acceptance differs from the preview: %+v", reloaded.Spec.Contract.Acceptance)
		}
	})

	for _, tc := range []struct {
		name string
		refs []string
	}{
		{name: "unknown_reference", refs: []string{"absent"}},
		{name: "duplicate_reference", refs: []string{"integrated", "integrated"}},
		{name: "conflicting_final_only_reference", refs: []string{"final-review"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			betaCriterion["covers_parent"] = tc.refs
			validate(t, spec, ports.ErrInvalidSpec)
		})
	}
	betaCriterion["covers_parent"] = []string{"integrated"}
	t.Run("invalid_final_only", func(t *testing.T) {
		betaCriterion["final_only"] = true
		validate(t, spec, ports.ErrInvalidSpec)
		delete(betaCriterion, "final_only")
		check["final_only"] = false
		validate(t, spec, ports.ErrInvalidSpec)
		delete(check, "final_only")
		standalone := map[string]any{
			"schema_version": spec["schema_version"], "repo": spec["repo"], "base_ref": spec["base_ref"],
			"worker_contract": worker,
		}
		validate(t, standalone, ports.ErrInvalidSpec)
	})

	ids, err := f.authority.LocalParentIDs(f.ctx)
	must(t, err)
	if len(ids) != 0 || len(f.launched) != 0 {
		t.Fatalf("validation admitted tasks %v or dispatched %d runs", ids, len(f.launched))
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("validation touched the check marker or could not verify its absence: %v", err)
	}
}
