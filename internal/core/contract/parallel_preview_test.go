package contract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Supply only read-only validation ports. Any call to storage, admission or
// execution through the embedded interfaces fails the test.
type previewInventory struct {
	ports.ControllerAuthority
	nodes []ports.NodeObservation
}

func (p previewInventory) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return p.nodes, nil
}

type previewNodes struct {
	ports.NodeRPC
	sites map[ports.NodeID]*cluster.Node
}

func (p previewNodes) ValidateParent(ctx context.Context, b ports.NodeBinding, src ports.SpecSource) (ports.NodeParentValidation, error) {
	return p.sites[b.Node].ValidateParent(ctx, b, src)
}

type previewAccess struct{ repo ports.Repository }

func (a previewAccess) Authorize(_ context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if r.Operation != ports.OpValidate || r.Repo == nil || *r.Repo != a.repo.Alias {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrForbidden, nil)
	}
	return ports.AuthorizedScope{Repo: &a.repo}, nil
}

type parallelPreview struct {
	Backend   string          `json:"backend"`
	Max       json.RawMessage `json:"max_parallel"`
	Plan      json.RawMessage `json:"parallel_plan"`
	Graph     json.RawMessage `json:"dependency_graph"`
	Scopes    json.RawMessage `json:"scope_comparisons"`
	Preflight struct {
		Scopes     json.RawMessage                    `json:"scope_comparisons"`
		Sites      []ports.PreflightSiteSummary       `json:"sites"`
		Boundaries []ports.PreflightExecutionBoundary `json:"execution_boundaries"`
	} `json:"preflight"`
}

func TestAutoParallelPreview(t *testing.T) {
	codec, repo := contract.FixtureCodecForTest(t)
	access := previewAccess{repo}
	local := application.Local{
		Codec: codec, Authorization: access,
		PreflightPreview: func(_ context.Context, request ports.PreflightPreviewRequest) (*ports.PreflightSummary, error) {
			summary := contract.BuildPreflightSummary(contract.PreflightInput{Children: request.Parent.Children}, time.Now())
			return &summary, nil
		},
		Preflight: func(context.Context, ports.FrozenSpec) error {
			t.Fatal("validate attempted dispatch preflight")
			return nil
		},
		ControllerSubmit: func(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error) {
			t.Fatal("validate attempted submission")
			return ports.SubmissionReceipt{}, nil
		},
	}

	type fields = map[string]any
	worker := fields{"objective": "fixture", "scope": "after other, edit shared/private.go", "authorization": "fixture-authorization",
		"acceptance": []fields{{"id": "proof", "kind": "manual", "description": "inspect"}}}
	child := func(key string, writes []string, deps ...string) fields {
		w := maps.Clone(worker)
		w["expected_read_paths"] = []string{}
		if writes != nil {
			w["expected_write_paths"] = writes
		}
		return fields{"child_key": key, "depends_on": append([]string{}, deps...), "worker_contract": w}
	}
	parent := func(mode any, children ...fields) fields {
		return fields{"schema_version": 1, "repo": repo.Alias, "base_ref": "0000000000000000000000000000000000000001",
			"worker_contract": worker, "max_parallel": mode, "children": children}
	}
	type validateFunc func(context.Context, ports.Caller, ports.SpecSource) (ports.ValidationReceipt, error)
	validate := func(t *testing.T, spec fields, run validateFunc, caller ports.Caller) parallelPreview {
		t.Helper()
		raw, err := contract.Encode(spec)
		if err != nil || len(raw) > contract.MaxSpecBytes {
			t.Fatalf("spec = %d bytes, %v", len(raw), err)
		}
		got, err := run(t.Context(), caller, ports.SpecSource{RepoAlias: repo.Alias, RawSpec: raw})
		if err != nil || len(got.Preview) > contract.MaxJSONBytes {
			t.Fatalf("validate = %d bytes, %v", len(got.Preview), err)
		}
		for _, private := range []string{repo.Root, string(repo.Key), worker["scope"].(string), worker["authorization"].(string)} {
			if bytes.Contains(got.Preview, []byte(private)) {
				t.Fatal("validation exposed private contract or repository values")
			}
		}
		var out parallelPreview
		if err := json.Unmarshal(got.Preview, &out); err != nil || len(out.Graph) == 0 || !bytes.Equal(out.Scopes, out.Preflight.Scopes) {
			t.Fatalf("missing graph or mismatched scope comparisons: %v", err)
		}
		if got.Parent != nil {
			if bytes.Contains(got.Parent.Document, []byte("parallel_plan")) || contract.SHA256(got.Parent.Document) != got.Parent.Digest ||
				len(out.Preflight.Boundaries) != len(got.Parent.Children) {
				t.Fatal("preview changed frozen graph or lost child preflight")
			}
		}
		return out
	}
	validateLocal := func(t *testing.T, spec fields) parallelPreview {
		t.Helper()
		return validate(t, spec, local.Validate, ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"})
	}
	check := func(t *testing.T, out parallelPreview, width, recommended, critical int, ready []string, code string, pairs int) {
		t.Helper()
		var p struct {
			contract.ParallelPlan
			Mode        string `json:"mode"`
			HardLimit   int    `json:"hard_limit"`
			Assumptions string `json:"assumptions"`
			Constraints string `json:"constraints"`
			Diagnostics []struct {
				Code, Source, Hint string
				Pairs              int
			} `json:"diagnostics"`
		}
		if err := json.Unmarshal(out.Plan, &p); err != nil || string(out.Max) != `"auto"` || p.Mode != "auto" || p.HardLimit != 16 ||
			p.Width != width || p.Recommended != recommended || p.CriticalPath != critical || !slices.Equal(p.InitialReady, ready) ||
			!strings.Contains(p.Assumptions, "Equal-duration") || !strings.Contains(p.Constraints, "capacity") {
			t.Fatalf("parallel_plan = %s, err = %v", out.Plan, err)
		}
		if code == "" {
			if len(p.Diagnostics) != 0 {
				t.Fatalf("unexpected diagnostics: %+v", p.Diagnostics)
			}
			return
		}
		if len(p.Diagnostics) != 1 || p.Diagnostics[0].Code != code || p.Diagnostics[0].Pairs != pairs ||
			p.Diagnostics[0].Hint == "" || pairs > 0 && p.Diagnostics[0].Source != "scope_comparisons" {
			t.Fatalf("diagnostics = %+v", p.Diagnostics)
		}
	}

	t.Run("chain", func(t *testing.T) {
		writes := []string{"src/shared.go"}
		got := validateLocal(t, parent("auto", child("c", writes, "b"), child("b", writes, "a"), child("a", writes)))
		check(t, got, 1, 1, 3, []string{"a"}, "serial_bottleneck", 0)
		if len(got.Scopes) != 0 {
			t.Fatal("serial writes compared as independent")
		}
	})

	t.Run("diamond and independent writes", func(t *testing.T) {
		writes := []string{"shared/private.go", "shared/second.go"}
		doc := parent("auto", child("join", writes, "left", "right"), child("right", writes, "root"),
			child("left", writes, "root"), child("root", writes))
		got := validateLocal(t, doc)
		check(t, got, 2, 2, 3, []string{"root"}, "potential_write_overlap", 1)
		var rows []contract.ChildComparison
		if json.Unmarshal(got.Scopes, &rows) != nil || len(rows) != 1 || rows[0].Left != "left" || rows[0].Right != "right" ||
			rows[0].Status != "potential_write_overlap" || len(rows[0].Overlaps) != 2 || bytes.Contains(got.Plan, []byte("private.go")) {
			t.Fatalf("independent write comparison = %s", got.Scopes)
		}
	})

	t.Run("unknown declarations and free text", func(t *testing.T) {
		got := validateLocal(t, parent("auto", child("other", nil), child("build", []string{"shared/private.go"})))
		check(t, got, 2, 2, 1, []string{"build", "other"}, "scope_unknown", 1)
		if !bytes.Contains(got.Scopes, []byte(`"scope_unknown"`)) {
			t.Fatal("missing undeclared scope comparison")
		}
	})

	t.Run("fixed integer compatibility", func(t *testing.T) {
		for _, limit := range []int{1, 3, 16} {
			got := validateLocal(t, parent(limit, child("a", nil), child("b", nil)))
			if got.Plan != nil || string(got.Max) != fmt.Sprint(limit) || got.Backend != "local" || len(got.Scopes) == 0 {
				t.Fatalf("fixed %d: max_parallel=%s, parallel_plan=%s", limit, got.Max, got.Plan)
			}
		}
	})

	t.Run("multi-site width exceeds recommendation", func(t *testing.T) {
		inventory := &previewInventory{}
		rpc := previewNodes{sites: map[ports.NodeID]*cluster.Node{}}
		for _, id := range []ports.NodeID{"integration", "worker"} {
			b := ports.NodeBinding{Cluster: "fixture", Node: id, Instance: "pinned"}
			runtime := ports.RuntimeInstance{Binding: &b, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}
			view := ports.NodeObservation{Binding: b, Runtime: &runtime, Ready: true, Current: true, Capacity: 1}
			inventory.nodes = append(inventory.nodes, view)
			rpc.sites[id] = &cluster.Node{Binding: b, Codec: codec, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo},
				Observation: func(context.Context) (ports.NodeObservation, error) { return view, nil }}
		}
		service := cluster.Service{Authority: inventory, Auth: access, NodesRPC: rpc, RPCTimeout: time.Minute,
			Wake: func(context.Context, ports.TaskID) error {
				t.Fatal("validate woke the scheduler")
				return nil
			}}
		children := []fields{child("z", []string{}), child("a", []string{}), child("x", []string{}, "a"), child("y", []string{}, "a")}
		for _, entry := range children {
			entry["execution_node_id"] = "worker"
		}
		doc := parent("auto", children...)
		doc["integration_node_id"], doc["final_node_id"] = "integration", "integration"
		out := validate(t, doc, service.Validate, ports.Caller{Principal: "reader", Authority: ports.ClusterAuthority, Origin: ports.OriginREST})
		check(t, out, 3, 2, 2, []string{"a", "z"}, "", 0)
		if out.Backend != "cluster" || len(out.Preflight.Sites) != 2 {
			t.Fatal("missing cluster placement or site preflight")
		}
	})

	t.Run("64 ready children with bounded scope and preflight witnesses", func(t *testing.T) {
		writes := make([]string, 64)
		for i := range writes {
			writes[i] = strings.Repeat("d/", i+1)
		}
		var children []fields
		var ready []string
		for i := range 64 {
			name := fmt.Sprintf("step%0124d", i)
			children = append(children, child(name, writes))
			ready = append(ready, name)
		}
		doc := parent("auto", children...)
		doc["guardrails"] = fields{"protected_paths": []string{writes[63] + strings.Repeat("p", 760)}}
		got := validateLocal(t, doc)
		const pairs = 64 * 63 / 2
		check(t, got, 64, 16, 1, ready, "potential_write_overlap", pairs)
		var rows []contract.ChildComparison
		if err := json.Unmarshal(got.Scopes, &rows); err != nil || len(rows) != pairs || len(got.Plan) > 16<<10 {
			t.Fatalf("scope pairs=%d plan bytes=%d err=%v", len(rows), len(got.Plan), err)
		}
		for _, row := range rows {
			if row.OmittedOverlaps == 0 || len(row.Overlaps)+row.OmittedOverlaps != len(writes) {
				t.Fatal("missing overlap counts after compaction")
			}
		}
		for _, row := range got.Preflight.Boundaries {
			if row.OmittedProtectedWrites == 0 || len(row.ProtectedWrites)+row.OmittedProtectedWrites != len(writes) {
				t.Fatal("missing protected writes after compaction")
			}
		}
	})
}
