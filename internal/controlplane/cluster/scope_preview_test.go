package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

type scopeAdmission struct {
	clusterReviewAuthority
	created int
}

type scopeAccess struct{ repo ports.Repository }

func (a scopeAccess) Authorize(context.Context, ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	return ports.AuthorizedScope{Repo: &a.repo}, nil
}

func (*scopeAdmission) FindParentRequest(context.Context, ports.RequestIntent) (*ports.ParentSnapshot, error) {
	return nil, nil
}

func (a *scopeAdmission) CreateParent(_ context.Context, q ports.ParentAdmission) (ports.ParentSnapshot, error) {
	a.created++
	return ports.ParentSnapshot{Definition: q.Definition, Task: ports.TaskBinding{ID: "task-00000000000000000000000000000001"},
		Children: make([]ports.ChildSnapshot, len(q.Definition.Children))}, nil
}

func TestLargeParentScopePreview(t *testing.T) {
	repo, _, _, bundle := clusterBundleFixture(t)
	b := ports.NodeBinding{Cluster: "fixture", Node: "worker", Instance: "pinned"}
	instance := ports.RuntimeInstance{Binding: &b, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}
	state := ports.NodeObservation{Binding: b, Runtime: &instance, Ready: true, Current: true, Capacity: 1}
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()}
	node := &Node{Binding: b, Codec: codec, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo},
		Observation: func(context.Context) (ports.NodeObservation, error) { return state, nil }}
	authority := &scopeAdmission{clusterReviewAuthority: clusterReviewAuthority{node: state}}
	cluster := Service{Authority: authority, Auth: observerStatusScope{}, RPCTimeout: 30 * time.Second,
		NodesRPC: &clusterReviewNode{validate: node.ValidateParent}}
	local := application.Local{Authorization: scopeAccess{repo}, Codec: codec,
		ResolveRepository: func(context.Context, string) (ports.Repository, error) { return repo, nil },
		PreflightPreview: func(context.Context, ports.PreflightPreviewRequest) (*ports.PreflightSummary, error) {
			return &ports.PreflightSummary{}, nil
		}}
	caller := ports.Caller{Principal: "reader", Authority: ports.ClusterAuthority, Origin: ports.OriginREST}
	paths := make([]string, 128)
	for i := range paths {
		paths[i] = fmt.Sprintf("src/%s%03d", strings.Repeat("a", 40), i)
	}
	worker := map[string]any{"objective": "test", "scope": "fixture", "authorization": "inspect",
		"acceptance": []map[string]any{{"id": "proof", "kind": "manual", "description": "check"}}, "expected_write_paths": paths}
	for _, count := range []int{32, 64} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			spec := func(remote bool) ports.SpecSource {
				children := make([]map[string]any, count)
				for i := range children {
					children[i] = map[string]any{"child_key": fmt.Sprintf("child%02d", i), "depends_on": []string{}, "worker_contract": worker}
					if remote {
						children[i]["execution_node_id"] = b.Node
					}
				}
				parent := map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": bundle.Base, "max_parallel": 2, "worker_contract": worker, "children": children}
				if remote {
					parent["integration_node_id"], parent["final_node_id"] = b.Node, b.Node
				}
				raw, err := contract.Encode(parent)
				if err != nil {
					t.Fatal(err)
				}
				return ports.SpecSource{RepoAlias: repo.Alias, RawSpec: raw}
			}
			check := func(t *testing.T, v ports.ValidationReceipt, err error) {
				t.Helper()
				type summary struct {
					Rows []contract.ChildComparison `json:"scope_comparisons"`
				}
				var out struct {
					summary
					Valid     bool
					Preflight summary
				}
				want := count * (count - 1) / 2
				if err != nil || len(v.Preview) > 3<<20 || json.Unmarshal(v.Preview, &out) != nil || !out.Valid || len(out.Rows) != want || len(out.Preflight.Rows) != want {
					t.Fatalf("validate: %v, bytes=%d pairs=%d/%d", err, len(v.Preview), len(out.Rows), len(out.Preflight.Rows))
				}
				for _, rows := range [][]contract.ChildComparison{out.Rows, out.Preflight.Rows} {
					for _, row := range rows {
						if row.Status != "potential_write_overlap" || len(row.Overlaps) == 0 || row.Overlaps[0].Path != paths[0] || row.OmittedOverlaps <= 0 || row.OmittedOverlaps+len(row.Overlaps) != 128 {
							t.Fatalf("lost hit or incomplete flag: %+v", row)
						}
					}
				}
				t.Logf("%d pairs, %d shown + %d omitted per pair, %d bytes with preflight", want, len(out.Rows[0].Overlaps), out.Rows[0].OmittedOverlaps, len(v.Preview))
			}
			t.Run("local_validate", func(t *testing.T) {
				v, err := local.Validate(t.Context(), ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}, spec(false))
				check(t, v, err)
			})
			source := spec(true)
			t.Run("cluster_validate", func(t *testing.T) {
				v, err := cluster.Validate(t.Context(), caller, source)
				check(t, v, err)
			})
			t.Run("first_submit", func(t *testing.T) {
				key := ports.RequestKey("fixture-scope")
				before := authority.created
				out, err := cluster.Submit(t.Context(), caller, ports.SubmitRequest{SpecSource: source, Key: &key})
				if err != nil || authority.created != before+1 || len(out.Children) != count {
					t.Fatalf("admission: %v, %d children", err, len(out.Children))
				}
			})
			t.Run("prepare_project", func(t *testing.T) {
				if _, err := cluster.PrepareProjectSubmission(t.Context(), caller, source); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}
