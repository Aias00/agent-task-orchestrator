package cluster

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestClusterExecutionBoundariesFollowPlacement(t *testing.T) {
	a, b := ports.NodeID("first"), ports.NodeID("second")
	writes := []string{"packaging/go/build.go"}
	child := ports.FrozenSpec{
		Guardrails: ports.Guardrails{ProtectedPaths: []string{"packaging/go"}},
		Contract: ports.WorkerContract{
			ExpectedWritePaths: &writes,
			Acceptance:         []ports.Criterion{{ID: "unit", Kind: ports.CommandCriterion, Checks: [][]string{{"go", "test"}}}},
		},
	}
	parent := &ports.ParentDefinition{
		Children:       []ports.ChildDefinition{{Name: "build", Execution: &a, Spec: child}},
		FinalExecution: &b,
	}
	nodes := map[ports.NodeID]ports.NodeObservation{
		a: {Binding: ports.NodeBinding{Node: a}, Current: true, Ready: true},
		b: {Binding: ports.NodeBinding{Node: b}, Current: true, Ready: true},
	}
	summary, err := (Service{}).buildClusterPreflight(t.Context(), ports.Caller{}, "fixture", ports.ValidationReceipt{Parent: parent}, nodes)
	if err != nil || summary == nil || len(summary.Sites) != 2 || len(summary.ExecutionBoundaries) != 0 {
		t.Fatalf("cluster preflight = %+v, %v", summary, err)
	}
	for _, site := range summary.Sites {
		if len(site.ExecutionBoundaries) != 1 {
			t.Fatalf("site = %+v", site)
		}
		row := site.ExecutionBoundaries[0]
		switch site.Target.NodeID {
		case a:
			if row.ChildKey != "build" || len(row.ProtectedWrites) != 1 || row.HostChecks.State != "declared" {
				t.Fatalf("child = %+v", row)
			}
		case b:
			if row.ChildKey != "" || len(row.ProtectedWrites) > 0 || row.HostChecks.State != "missing" ||
				!row.VerificationOnly || row.WorkerSandbox.NextStep != "none" || len(site.Workers) != 0 {
				t.Fatalf("final = %+v", row)
			}
		default:
			t.Fatalf("unexpected target: %+v", site.Target)
		}
	}
}

// Only the codec's read of the synthetic base tree is expected on this site.
type enrolledPreflightTree struct{ ports.Exec }

func (enrolledPreflightTree) Run(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
	if !slices.Contains(req.Argv, "show") {
		return ports.ProcessResult{}, contract.Error(ports.ErrInvalidRepo, nil)
	}
	return ports.ProcessResult{ExitCode: new(0), Stdout: []byte(strings.Repeat("1", 40) + "\n" + strings.Repeat("2", 40) + "\n")}, nil
}

func TestEnrolledValidationExecutionBoundaries(t *testing.T) {
	binding := ports.NodeBinding{Cluster: "fixture", Node: "local", Instance: "private-instance"}
	repo := ports.Repository{Alias: "fixture", Root: t.TempDir(), Key: "private-repository-key"}
	dir := t.TempDir()
	ws := contract.WorkspaceRepository(dir, "operator", "task-00000000000000000000000000000001")
	ws.Alias = "internal-workspace-alias"
	now := time.Now()
	report := ports.DoctorReport{
		WorkerDiagnostics: []ports.WorkerDiagnostic{{
			Provider: ports.ProviderCodex, Protocol: "batch", Declared: true, Selection: "selected",
			Sandbox: []ports.WorkerSandboxDiagnostic{{Mode: ports.SandboxWorkspaceWrite,
				Fact: contract.WorkerFact(ports.WorkerFailedState, ports.WorkerSandboxSource, now, "check_sandbox")}},
		}},
		WorkerReceipts: []ports.WorkerDiagnosticReceipt{{
			Provider: ports.ProviderCodex, Protocol: "batch", Kind: "cli_login",
			Fact: contract.WorkerFact(ports.WorkerFailedState, ports.WorkerFailureSource, now, "verify_cli_login"),
			Task: "task-00000000000000000000000000000002", Run: "run-00000000000000000000000000000001",
			Node: &binding, Repository: "restricted", EventID: 22,
		}},
	}
	observed := ports.NodeObservation{
		Binding: binding, Current: true, Ready: true, Capacity: 2, Capabilities: report,
		Repositories: []ports.RepoAlias{repo.Alias, ws.Alias},
		Runtime: &ports.RuntimeInstance{Binding: &binding, Declaration: ports.RuntimeDeclaration{
			Role: "node", Version: "2.11.0", Handover: ports.RuntimeHandoverVersion, Policy: ports.ObserverOnly}},
	}
	authority := clusterReviewAuthority{node: observed}
	s := Service{Authority: authority, LocalSite: &Node{
		Binding: binding, Codec: contract.Codec{Exec: enrolledPreflightTree{}}, WorkspaceDir: dir,
		Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo, ws.Alias: ws}},
		Auth: Grants{Authority: authority, Principals: map[ports.PrincipalID]PrincipalGrant{
			"operator": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true},
				Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{binding.Node: {repo.Alias: true, ws.Alias: true}}},
		}}}
	caller := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginREST, Principal: "operator"}
	worker := func(id, write string) map[string]any {
		return map[string]any{"objective": "fixture", "scope": "fixture", "authorization": "fixture",
			"expected_write_paths": []string{write},
			"acceptance":           []any{map[string]any{"id": id, "kind": "command", "description": "test", "checks": [][]string{{"go", "test"}}}}}
	}
	validate := func(t *testing.T, src ports.SpecSource, doc map[string]any) ports.PreflightSummary {
		t.Helper()
		var err error
		src.RawSpec, err = contract.Encode(doc)
		if err != nil {
			t.Fatal(err)
		}
		view, err := s.Validate(t.Context(), caller, src)
		if err != nil {
			t.Fatal(err)
		}
		if view.Spec != nil || view.Parent != nil {
			t.Fatal("normalized documents escaped into a public receipt")
		}
		for _, private := range []string{repo.Root, string(repo.Key), string(ws.Alias), ws.Root, string(contract.WorkspaceBase), string(binding.Instance), string(report.WorkerReceipts[0].Task)} {
			if strings.Contains(string(view.Preview), private) {
				t.Fatalf("leaked private admission binding %q", private)
			}
		}
		var result struct {
			Valid     bool            `json:"valid"`
			Workspace bool            `json:"workspace"`
			Graph     json.RawMessage `json:"dependency_graph"`
			Scopes    json.RawMessage `json:"scope_comparisons"`
			Preflight struct {
				ports.PreflightSummary
				Scopes json.RawMessage `json:"scope_comparisons"`
			} `json:"preflight"`
		}
		if err := json.Unmarshal(view.Preview, &result); err != nil || !result.Valid || result.Preflight.Target.NodeID != binding.Node ||
			len(result.Preflight.ExecutionBoundaries) == 0 || result.Workspace != (src.RepoAlias == ws.Alias) {
			t.Fatalf("public validation = %s, %v", view.Preview, err)
		}
		if doc["children"] != nil && (len(result.Graph) == 0 || len(result.Scopes) == 0 || !slices.Equal(result.Scopes, result.Preflight.Scopes)) {
			t.Fatal("DAG lost dependencies or scope comparisons")
		}
		return result.Preflight.PreflightSummary
	}
	standalone := map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": "HEAD", "worker_contract": worker("unit", "packaging/go/tool.go"),
		"guardrails": map[string]any{"protected_paths": []string{"packaging/go"}}}
	t.Run("implicit and explicit local node", func(t *testing.T) {
		for _, node := range []*ports.NodeID{nil, &binding.Node} {
			got := validate(t, ports.SpecSource{RepoAlias: repo.Alias, Node: node}, standalone)
			row := got.ExecutionBoundaries[0]
			if got.Target.Workspace || got.Target.Repository != string(repo.Alias) || got.Target.BaseCommit != ports.GitOID(strings.Repeat("1", 40)) ||
				got.Repository.Baseline.State != ports.WorkerPassed || len(row.ProtectedWrites) != 1 ||
				row.WorkerSandbox.State != ports.WorkerFailedState || !slices.Equal(row.HostChecks.Criteria, []string{"unit"}) ||
				row.HostChecks.CandidateVerification != ports.WorkerNotChecked {
				t.Fatalf("local node %v = %+v", node, got)
			}
		}
	})
	t.Run("implicit parent", func(t *testing.T) {
		graph := maps.Clone(standalone)
		graph["max_parallel"] = 2
		graph["worker_contract"] = worker("final", "final.txt")
		graph["children"] = []any{
			map[string]any{"child_key": "build", "depends_on": []string{}, "worker_contract": worker("compile", "packaging/go/tool.go")},
			map[string]any{"child_key": "docs", "depends_on": []string{}, "worker_contract": worker("lint", "docs/guide.md")},
		}
		got := validate(t, ports.SpecSource{RepoAlias: repo.Alias}, graph)
		rows := got.ExecutionBoundaries
		if len(rows) != 3 || len(got.Sites) != 1 || len(got.Sites[0].ExecutionBoundaries) != 3 {
			t.Fatalf("missing local graph boundaries: %+v", got)
		}
		for _, row := range rows {
			id := map[string]string{"": "final", "build": "compile", "docs": "lint"}[row.ChildKey]
			if !slices.Equal(row.HostChecks.Criteria, []string{id}) || row.VerificationOnly != (row.ChildKey == "") ||
				(len(row.ProtectedWrites) > 0) != (row.ChildKey == "build") {
				t.Fatalf("scope or plan transferred between stages: %+v", row)
			}
		}
	})
	t.Run("host owned workspace", func(t *testing.T) {
		raw := maps.Clone(standalone)
		delete(raw, "repo")
		delete(raw, "base_ref")
		got := validate(t, ports.SpecSource{RepoAlias: ws.Alias}, raw)
		if !got.Target.Workspace || got.Target.Repository != "workspace" || got.Target.BaseCommit != "" ||
			got.Repository.Baseline.State != ports.WorkerNotChecked || got.Repository.Access.State != ports.WorkerNotChecked ||
			len(got.ExecutionBoundaries[0].ProtectedWrites) != 1 || got.ExecutionBoundaries[0].HostChecks.State != "declared" {
			t.Fatalf("workspace = %+v", got)
		}
	})
}
