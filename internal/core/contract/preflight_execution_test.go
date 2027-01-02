package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Supply the two blobs to the real local check-file freezer. All other
// repository reads, including resolution of HEAD, use the standard fixture.
type preflightTree struct{ ports.Exec }

func (p preflightTree) Run(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	if slices.Contains(req.Argv, "ls-tree") {
		name := strings.TrimPrefix(req.Argv[len(req.Argv)-1], ":(literal)")
		if name == "tests/acceptance.test.js" || name == "go.mod" {
			entry := "100644 blob " + strings.Repeat("a", 40) + "\t" + name + "\x00"
			return ports.ProcessResult{ExitCode: new(0), Stdout: []byte(entry)}, nil
		}
	}
	return p.Exec.Run(ctx, req, hooks)
}

func TestPreflightExecutionBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	spec := ports.FrozenSpec{
		Contract: ports.WorkerContract{
			Agent:   ports.AgentSelection{Kind: ports.ProviderCodex, Transport: ports.WorkerBatch},
			Sandbox: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite},
			Acceptance: []ports.Criterion{
				{ID: "pg", Kind: ports.CommandCriterion, Checks: [][]string{{"env", "ATO_INTEGRATION_POSTGRES=1", "go", "test"}}},
				{ID: "local", Kind: ports.CommandCriterion, RequiresLoopback: true, Checks: [][]string{{"go", "test", "./..."}}},
			},
		},
		Guardrails: ports.Guardrails{ProtectedPaths: []string{"packaging/go"}, ForbidDeletePaths: []string{"internal"}},
	}
	input := func(spec ports.FrozenSpec) PreflightInput {
		return PreflightInput{Specs: []ports.FrozenSpec{spec}, SnapshotCurrent: true, SnapshotReady: true}
	}
	preview := func(t *testing.T, in PreflightInput) ports.PreflightExecutionBoundary {
		t.Helper()
		summary := BuildPreflightSummary(in, now)
		doc, err := AttachPreflightPreview(ports.JSONDocument(`{"valid":true}`), summary)
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Valid     bool                   `json:"valid"`
			Preflight ports.PreflightSummary `json:"preflight"`
		}
		if err := json.Unmarshal(doc, &result); err != nil || !result.Valid || len(result.Preflight.ExecutionBoundaries) != 1 {
			t.Fatalf("unexpected validation preview: %s, %v", doc, err)
		}
		return result.Preflight.ExecutionBoundaries[0]
	}

	t.Run("declared writes respect path components and operation", func(t *testing.T) {
		writes := []string{"internal/edit.go", "packaging/go", "packaging/go/", "packaging/go/tool.go", "packaging/golang", "packaging/go.mod"}
		reads := []string{"packaging/go/readme"}
		s := spec
		s.Contract.ExpectedWritePaths, s.Contract.ExpectedReadPaths = &writes, &reads
		got := preview(t, input(s))
		if got.WriteScope != "protected_path_overlap" || got.WriteNextStep == "" || len(got.ProtectedWrites) != 3 {
			t.Fatalf("protected write guidance = %+v", got)
		}
		for i, p := range got.ProtectedWrites {
			if p.WritePath != writes[i+1] || p.ProtectedPath != "packaging/go" || p.DirectoryOnly {
				t.Fatalf("overlap = %+v", p)
			}
		}
		writes = []string{"packaging/"}
		if broad := preview(t, input(s)); len(broad.ProtectedWrites) != 1 || !broad.ProtectedWrites[0].DirectoryOnly {
			t.Fatalf("directory overlap = %+v", broad)
		}
		writes = []string{"packaging/go-tools/", "packaging/golang/main.go", "internal/edit.go"}
		if normal := preview(t, input(s)); normal.WriteScope != "no_declared_overlap" || len(normal.ProtectedWrites) != 0 {
			t.Fatalf("nearby, read or delete-only paths caused conflict: %+v", normal)
		}
		s.Contract.Scope = "edit packaging/go and enable IPC"
		s.Contract.ExpectedWritePaths = nil
		if unknown := preview(t, input(s)); unknown.WriteScope != "scope_unknown" || len(unknown.ProtectedWrites) != 0 {
			t.Fatalf("free text became a write declaration: %+v", unknown)
		}
		if !slices.Equal(s.Guardrails.ProtectedPaths, []string{"packaging/go"}) || !slices.Equal(s.Guardrails.ForbidDeletePaths, []string{"internal"}) {
			t.Fatal("preflight modified frozen guardrails")
		}
	})

	t.Run("frozen check files", func(t *testing.T) {
		codec, repo := fixtureCodec(t)
		codec.Exec = preflightTree{codec.Exec}
		for _, tc := range []struct {
			name     string
			declared []string
			command  []string
			file     string
		}{
			{"explicit", []string{"tests/acceptance.test.js"}, []string{"node", "--test"}, "tests/acceptance.test.js"},
			{"inferred", []string{}, []string{"go", "test", "./..."}, "go.mod"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw, err := Encode(object{"schema_version": 1, "repo": repo.Alias, "base_ref": fixtureBase, "check_files": tc.declared,
					"worker_contract": object{"objective": "edit", "scope": "fixture", "authorization": "fixture",
						"expected_write_paths": []string{tc.file},
						"acceptance":           []object{{"id": "unit", "kind": "command", "description": "unit", "checks": [][]string{tc.command}}}}})
				if err != nil {
					t.Fatal(err)
				}
				s, err := codec.NormalizeTask(t.Context(), ports.SpecNormalization{Repository: repo,
					Source: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: raw}})
				if err != nil || s.CheckFiles == nil || len(s.CheckFiles.Files) != 1 || s.CheckFiles.Files[0].Path != tc.file {
					t.Fatalf("frozen manifest = %+v, err = %v", s.CheckFiles, err)
				}
				row := preview(t, input(s))
				if row.WriteScope != "protected_path_overlap" || row.WriteNextStep == "" || len(row.ProtectedWrites) != 1 ||
					row.ProtectedWrites[0].ProtectedPath != tc.file || row.ProtectedWrites[0].DirectoryOnly {
					t.Fatalf("frozen file write = %+v", row)
				}
				s.Contract.ExpectedReadPaths = &[]string{tc.file}
				for _, writes := range [][]string{{tc.file + "x", "go.sum", "tests/other.js", tc.file + "/child"}, {}} {
					s.Contract.ExpectedWritePaths = &writes
					if got := preview(t, input(s)); got.WriteScope != "no_declared_overlap" || len(got.ProtectedWrites) != 0 {
						t.Fatalf("unselected paths %v = %+v", writes, got)
					}
				}
				s.Contract.ExpectedWritePaths = nil
				if got := preview(t, input(s)); got.WriteScope != "scope_unknown" || got.WriteNextStep == "" {
					t.Fatalf("missing declaration = %+v", got)
				}
				if tc.name == "explicit" {
					s.Contract.ExpectedWritePaths = &[]string{"tests/"}
					if got := preview(t, input(s)); len(got.ProtectedWrites) != 1 || !got.ProtectedWrites[0].DirectoryOnly {
						t.Fatalf("containing directory = %+v", got)
					}
				}
			})
		}
	})

	t.Run("large parent previews", func(t *testing.T) {
		for _, mirror := range []bool{true, false} {
			t.Run(fmt.Sprintf("single_site_mirror_%t", mirror), func(t *testing.T) {
				testBoundedProtectedWrites(t, mirror, 0)
			})
		}
		t.Run("single site with reviewer receipts", func(t *testing.T) {
			testBoundedProtectedWrites(t, true, 51)
		})
		t.Run("fractional reviewer receipts", func(t *testing.T) {
			testLargePreflight(t, preflightGraph{mirror: true, receipts: 51, fractional: true})
		})
		t.Run("maximum reviewer receipts", func(t *testing.T) {
			testLargePreflight(t, preflightGraph{mirror: true, receipts: ports.WorkerReceiptLimit, fractional: true})
		})
		t.Run("maximum receipts and full length sibling keys", func(t *testing.T) {
			testLargePreflight(t, preflightGraph{mirror: true, receipts: ports.WorkerReceiptLimit, fractional: true, longKeys: true})
		})
	})

	t.Run("restricted worker can defer to declared host checks", func(t *testing.T) {
		in := input(spec)
		in.ToolFacts = map[string]ports.WorkerDiagnosticFact{
			"go": WorkerFact(ports.WorkerPassed, ports.WorkerDiscoverySource, now, "none"),
		}
		in.Capabilities.WorkerDiagnostics = []ports.WorkerDiagnostic{{
			Provider: ports.ProviderCodex, Protocol: "batch",
			Sandbox: []ports.WorkerSandboxDiagnostic{
				{Mode: ports.SandboxReadOnly, Fact: WorkerFact(ports.WorkerPassed, ports.WorkerSandboxSource, now, "none")},
				{Mode: ports.SandboxWorkspaceWrite, Fact: WorkerFact(ports.WorkerFailedState, ports.WorkerSandboxSource, now, "check_sandbox")},
			},
		}}
		got := preview(t, in)
		h := got.HostChecks
		if got.WorkerSandbox.State != ports.WorkerFailedState || h.State != "declared" || h.Authority != "execution_host" ||
			!slices.Equal(h.PostgresIPC, []string{"pg"}) || !slices.Equal(h.RequiresLoopback, []string{"local"}) ||
			h.CandidateVerification != ports.WorkerNotChecked || !strings.Contains(h.NextStep, "candidate_bound_host_checks") {
			t.Fatalf("execution guidance = %+v", got)
		}
		fact := &in.Capabilities.WorkerDiagnostics[0].Sandbox[1].Fact
		*fact = WorkerFact(ports.WorkerPassed, ports.WorkerSandboxSource, now, "none")
		got = preview(t, in)
		if got.WorkerSandbox.State != ports.WorkerPassed || got.HostChecks.CandidateVerification != ports.WorkerNotChecked {
			t.Fatalf("mode or tool discovery was promoted to candidate evidence: %+v", got)
		}
		in.SnapshotCurrent = false
		if stale := preview(t, in); stale.WorkerSandbox.State != ports.WorkerExpired {
			t.Fatalf("stale node retained sandbox success: %+v", stale)
		}
		in.SnapshotCurrent = true
		in.SnapshotReady = false
		if offline := preview(t, in); offline.WorkerSandbox.State == ports.WorkerPassed {
			t.Fatalf("unready node retained actionable success: %+v", offline)
		}
		in.SnapshotReady = true
		*fact = WorkerFact(ports.WorkerPassed, ports.WorkerSandboxSource, now.Add(-ports.WorkerDiagnosticTTL), "none")
		if stale := preview(t, in); stale.WorkerSandbox.State != ports.WorkerExpired || stale.WorkerSandbox.NextStep == "none" {
			t.Fatalf("expired observation = %+v", stale)
		}
	})

	t.Run("siblings keep separate scopes and check plans", func(t *testing.T) {
		a, b := spec, spec
		writes := []string{"packaging/go/build.go"}
		a.Contract.ExpectedWritePaths = &writes
		b.Contract.ExpectedWritePaths = &[]string{"packaging/go2/build.go"}
		b.Contract.Acceptance = nil
		in := input(spec)
		in.Specs = nil
		in.Children = []ports.ChildDefinition{{Name: "blocked_path", Spec: a}, {Name: "nearby", Spec: b}}
		summary := BuildPreflightSummary(in, now)
		rows := summary.ExecutionBoundaries
		if len(summary.Workers) != 1 || len(rows) != 2 || rows[0].ChildKey != "blocked_path" || rows[1].ChildKey != "nearby" ||
			len(rows[0].ProtectedWrites) != 1 || len(rows[1].ProtectedWrites) != 0 ||
			rows[0].HostChecks.State != "declared" || rows[1].HostChecks.State != "missing" {
			t.Fatalf("sibling boundaries were merged: %+v", rows)
		}
	})

	t.Run("verification only and explicit env options", func(t *testing.T) {
		in := input(spec)
		in.VerificationOnly = true
		in.Specs[0].Contract.ExpectedWritePaths = &[]string{"packaging/go/build.go"}
		in.Specs[0].Contract.Acceptance = []ports.Criterion{
			{ID: "isolated", Kind: ports.CommandCriterion, Checks: [][]string{{"env", "-i", "ATO_INTEGRATION_POSTGRES=1", "go", "test"}}},
			{ID: "terminator", Kind: ports.CommandCriterion, Checks: [][]string{{"/usr/bin/env", "--", "ATO_INTEGRATION_POSTGRES=1", "go", "test"}}},
			{ID: "unknown", Kind: ports.CommandCriterion, Checks: [][]string{{"env", "-S", "ATO_INTEGRATION_POSTGRES=1", "go", "test"}}},
			{ID: "overridden", Kind: ports.CommandCriterion, Checks: [][]string{{"env", "-i", "ATO_INTEGRATION_POSTGRES=1", "ATO_INTEGRATION_POSTGRES=0", "go", "test"}}},
		}
		got := preview(t, in)
		if !got.VerificationOnly || got.WorkerSandbox.NextStep != "none" || got.SandboxMode != "" ||
			len(got.ProtectedWrites) != 0 || got.WriteNextStep != "" || len(BuildPreflightSummary(in, now).Workers) != 0 ||
			!slices.Equal(got.HostChecks.PostgresIPC, []string{"isolated", "terminator"}) ||
			got.HostChecks.CandidateVerification != ports.WorkerNotChecked {
			t.Fatalf("final verification = %+v", got)
		}
	})

	t.Run("manual acceptance and opaque commands", func(t *testing.T) {
		s := spec
		s.Contract.Acceptance = []ports.Criterion{{ID: "review", Kind: ports.ManualCriterion, Description: "go test PostgreSQL loopback"}}
		got := preview(t, input(s))
		if got.HostChecks.State != "missing" || len(got.HostChecks.Criteria) != 0 || got.HostChecks.NextStep == "" ||
			got.WorkerSandbox.State != ports.WorkerNotChecked {
			t.Fatalf("manual acceptance = %+v", got)
		}
		s.Contract.Acceptance = []ports.Criterion{{ID: "opaque", Kind: ports.CommandCriterion,
			Checks: [][]string{{"sh", "-c", "export ATO_INTEGRATION_POSTGRES=1; echo private-argument"}, {"echo", "ATO_INTEGRATION_POSTGRES=1"}}}}
		got = preview(t, input(s))
		raw, err := json.Marshal(got)
		if err != nil || strings.Contains(string(raw), "private-argument") || len(got.HostChecks.PostgresIPC) != 0 ||
			len(got.HostChecks.RequiresLoopback) != 0 || !slices.Equal(got.HostChecks.Criteria, []string{"opaque"}) {
			t.Fatalf("opaque argv was interpreted or projected: %s, %v", raw, err)
		}
	})
}

func testBoundedProtectedWrites(t *testing.T, mirror bool, receipts int) {
	t.Helper()
	testLargePreflight(t, preflightGraph{mirror: mirror, receipts: receipts})
}

type preflightGraph struct {
	mirror, fractional, longKeys bool
	receipts                     int
}

func testLargePreflight(t *testing.T, graphCase preflightGraph) {
	t.Helper()
	mirror, receipts := graphCase.mirror, graphCase.receipts
	codec, repo := fixtureCodec(t)
	writes := make([]string, 120)
	for i := range writes {
		writes[i] = strings.Repeat("d/", i+1)
	}
	protected := writes[119] + strings.Repeat("p", 760)
	if !mirror {
		protected = protected[:750] + strings.Repeat("&", 250)
	}
	worker := object{"objective": "fixture", "scope": "fixture", "authorization": "fixture",
		"acceptance": []object{{"id": "inspect", "kind": "manual", "description": "inspect"}}}
	node := ports.NodeID("fixture")
	panel := func(group int) object {
		var members []object
		for j := range 8 {
			id := fmt.Sprintf("r%03d", 8*group+j)
			if graphCase.longKeys {
				id = fmt.Sprintf("r%090d", 8*group+j)
			}
			members = append(members, object{"id": id, "agent": object{"kind": "codex"}})
		}
		return object{"members": members}
	}
	var children []object
	for i := range 64 {
		child := maps.Clone(worker)
		child["expected_write_paths"] = writes
		deps := []string{}
		// At the receipt limit keep all sibling comparisons in the preview.
		if i > 0 && (mirror || i > 1) && receipts < ports.WorkerReceiptLimit {
			deps = append(deps, fmt.Sprintf("step%d", i-1))
		}
		key := fmt.Sprintf("step%d", i)
		if graphCase.longKeys {
			key = fmt.Sprintf("step%0124d", i)
		}
		entry := object{"child_key": key, "depends_on": deps, "worker_contract": child}
		if mirror {
			entry["execution_node_id"] = node
		}
		if receipts > 0 {
			entry["reviewer"] = panel(i)
		}
		children = append(children, entry)
	}
	parent := object{"schema_version": 1, "repo": repo.Alias, "base_ref": fixtureBase, "max_parallel": 1,
		"worker_contract": worker, "children": children, "guardrails": object{"protected_paths": []string{protected}}}
	wantReviewers := 512
	if graphCase.longKeys {
		parent["reviewer"] = panel(len(children))
		wantReviewers += 8
	}
	source := ports.SpecSource{RepoAlias: repo.Alias}
	if mirror {
		parent["integration_node_id"], parent["final_node_id"] = node, node
		source.Node = &node
	}
	raw, err := Encode(parent)
	if err != nil || len(raw) > MaxSpecBytes {
		t.Fatalf("submitted graph = %d bytes, %v", len(raw), err)
	}
	source.RawSpec = raw
	graph, err := codec.NormalizeParent(t.Context(), ports.SpecNormalization{Repository: repo, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	base, err := ParentValidationPreview(graph)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	in := PreflightInput{Children: graph.Children, SnapshotCurrent: true, SnapshotReady: true}
	if mirror {
		in.Specs, in.VerificationOnly = []ports.FrozenSpec{graph.Spec}, true
		in.Target = ports.PreflightTarget{Topology: "cluster", NodeID: node, Repository: string(repo.Alias), BaseCommit: graph.Spec.Base}
	}
	for i := range receipts {
		at := now
		eventID := ports.EventID(1000 + i)
		if graphCase.fractional {
			// The extra digits in valid timestamps push the single-site
			// mirror past the limit even with every path witness omitted.
			at = now.Add(-time.Duration(receipts-i)*time.Second + 128*time.Millisecond)
			if i == 0 {
				at = at.Add(256 * time.Nanosecond)
			}
			if receipts == ports.WorkerReceiptLimit {
				eventID = (1 << 62) + ports.EventID(i)
			}
		}
		in.Capabilities.WorkerReceipts = append(in.Capabilities.WorkerReceipts, ports.WorkerDiagnosticReceipt{
			Provider: ports.ProviderCodex, Protocol: "batch", Kind: "cli_login",
			Fact: WorkerFact(ports.WorkerFailedState, ports.WorkerFailureSource, at, "verify_cli_login"),
			Task: ports.TaskID(fmt.Sprintf("task-%032x", i+1)), Run: ports.RunID(fmt.Sprintf("run-%032x", i+1)),
			EventID: eventID,
		})
	}
	summary := BuildPreflightSummary(in, now)
	if mirror {
		summary.Sites = []ports.PreflightSiteSummary{{
			Target: summary.Target, Workers: summary.Workers, Reviewers: summary.Reviewers,
			Repository: summary.Repository, ExecutionBoundaries: summary.ExecutionBoundaries,
		}}
	}
	doc, err := AttachPreflightPreview(base, summary)
	t.Logf("base=%d preview=%d", len(base), len(doc))
	if err != nil || len(doc) > MaxJSONBytes {
		t.Fatalf("preview = %d bytes, %v", len(doc), err)
	}
	var result struct {
		Graph     json.RawMessage `json:"dependency_graph"`
		Scopes    json.RawMessage `json:"scope_comparisons"`
		Preflight struct {
			ports.PreflightSummary
			Scopes json.RawMessage `json:"scope_comparisons"`
		} `json:"preflight"`
	}
	if err := json.Unmarshal(doc, &result); err != nil || len(result.Graph) == 0 || ((!mirror || receipts == ports.WorkerReceiptLimit) && len(result.Scopes) == 0) ||
		!slices.Equal(result.Scopes, result.Preflight.Scopes) {
		t.Fatalf("lost graph or scope comparisons: %v", err)
	}
	views := [][]ports.PreflightExecutionBoundary{result.Preflight.ExecutionBoundaries}
	if mirror {
		if len(result.Preflight.Sites) != 1 {
			t.Fatal("missing site")
		}
		if receipts > 0 {
			for _, reviewers := range [][]ports.PreflightAgentCheck{result.Preflight.Reviewers, result.Preflight.Sites[0].Reviewers} {
				if len(reviewers) != wantReviewers {
					t.Fatalf("got %d reviewers", len(reviewers))
				}
				for i, reviewer := range reviewers {
					if len(reviewer.FailureReceipts) != receipts || reviewer.CLILogin.State != ports.WorkerFailedState {
						t.Fatalf("reviewer %s lost current failure evidence", reviewer.Member)
					}
					if reviewer.Member != summary.Reviewers[i].Member || !reflect.DeepEqual(reviewer.CLILogin, summary.Reviewers[i].CLILogin) {
						t.Fatalf("reviewer %s lost the latest failure time", reviewer.Member)
					}
					for j, receipt := range reviewer.FailureReceipts {
						want := summary.Reviewers[i].FailureReceipts[j]
						if want.Fact.ObservedAt == nil || want.Fact.ExpiresAt == nil {
							t.Fatal("preview mutated the original receipt")
						}
						if graphCase.fractional && i > 0 {
							want.Fact.ObservedAt, want.Fact.ExpiresAt = nil, nil
							if graphCase.longKeys {
								want.Fact = ports.WorkerDiagnosticFact{}
							} else if receipts == ports.WorkerReceiptLimit {
								want.Fact.Source = ""
							}
						}
						if !reflect.DeepEqual(receipt, want) {
							t.Fatalf("reviewer %s receipt %d = %+v, want %+v", reviewer.Member, j, receipt, want)
						}
					}
				}
			}
		}
		views = append(views, result.Preflight.Sites[0].ExecutionBoundaries)
	}
	for _, rows := range views {
		if mirror {
			if len(rows) != len(children)+1 || !rows[0].VerificationOnly {
				t.Fatal("missing final verification plan")
			}
			rows = rows[1:]
		}
		if len(rows) != len(children) {
			t.Fatalf("got %d children", len(rows))
		}
		for i, row := range rows {
			if row.ChildKey != graph.Children[i].Name || row.WriteScope != "protected_path_overlap" || row.WriteNextStep == "" ||
				row.OmittedProtectedWrites == 0 || row.OmittedProtectedWrites+len(row.ProtectedWrites) != len(writes) ||
				receipts == 0 && len(row.ProtectedWrites) == 0 || len(row.ProtectedWrites) > 0 && row.ProtectedWrites[0].ProtectedPath != protected {
				t.Fatalf("child %d: retained %d, omitted %d, scope %q", i, len(row.ProtectedWrites), row.OmittedProtectedWrites, row.WriteScope)
			}
		}
	}
	if len(summary.ExecutionBoundaries[len(summary.ExecutionBoundaries)-1].ProtectedWrites) != len(writes) {
		t.Fatal("attaching the preview modified the caller's summary")
	}
}
