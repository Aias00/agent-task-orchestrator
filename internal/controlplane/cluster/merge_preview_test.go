package cluster

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestClusterMergePreviewAuthorization(t *testing.T) {
	pid := ports.TaskID("task-00000000000000000000000000000001")
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "pinned"}
	repo := ports.Repository{Alias: "fixture", Root: "/fixture/repo", Key: "/fixture/repo/.git"}
	run := ports.RunID("run-00000000000000000000000000000001")
	a := ports.ChildSnapshot{State: "running", Generation: 2, RunID: &run, Task: ports.TaskBinding{
		ID: "task-00000000000000000000000000000002", Kind: ports.ChildTask, ParentID: &pid, ChildName: "first", Repository: repo}}
	a.Task.Generation = &a.Generation
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: pid, Kind: ports.ParentTask, Owner: "owner", Repository: repo},
		Status: "running", Epoch: 3, Children: []ports.ChildSnapshot{a}, Final: ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: "__final__", Kind: ports.FinalTask}},
		Document: ports.JSONDocument(`{"nodes":{"first":{},"__final__":{}}}`),
		Definition: ports.ParentDefinition{MaxParallel: 3, NodeRepositories: map[ports.NodeID]ports.Repository{node.Node: repo},
			Children: []ports.ChildDefinition{{Name: "first", Execution: &node.Node}}}}
	authority := clusterReviewAuthority{historyListFixture: historyListFixture{parents: map[ports.TaskID]ports.ParentSnapshot{pid: p}},
		node: ports.NodeObservation{Binding: node}, members: map[ports.TaskID]ports.TaskBinding{a.Task.ID: a.Task}}

	reads := 0
	section := ports.EvidenceMergePreview
	p.Definition.Integration = &node.Node
	authority.parents[pid] = p
	rpc := activityRPC{read: func(b ports.NodeBinding, f ports.ParentFence, r ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
		reads++
		if b != node || r.Evidence == nil || r.Evidence.Preview == nil || r.Evidence.Preview.Mode != "pair" || f.ParentID != pid || r.TaskID != a.Task.ID {
			t.Fatalf("unbound node %+v", r)
		}
		return ports.NodeEvidence{Evidence: &ports.EvidenceView{Target: a.Task, Section: section, Document: []byte(`{"merge_preview":{"status":"unavailable"}}`)}}, nil
	}}
	grants := Grants{Authority: authority, Principals: map[ports.PrincipalID]PrincipalGrant{
		"owner":  {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {repo.Alias: true}}},
		"denied": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}},
	}}
	s := Service{Authority: authority, Auth: grants, NodesRPC: rpc, RPCTimeout: time.Second}
	c := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginMCP, Principal: "denied"}
	request := ports.EvidenceRequest{Target: ports.TaskTarget{TaskID: pid, ChildTaskID: &a.Task.ID}, Section: &section,
		Preview: &ports.MergePreviewQuery{Mode: "pair", Left: strings.Repeat("1", 40), Right: strings.Repeat("2", 40)}}
	if _, err := s.Evidence(t.Context(), c, request); err == nil || reads != 0 {
		t.Fatalf("before authorization: %d %v", reads, err)
	}
	c.Principal = "owner"
	view, err := s.Evidence(t.Context(), c, request)
	if err != nil || reads != 1 || view.Target.ID != a.Task.ID || !bytes.Contains(view.Document, []byte("unavailable")) {
		t.Fatalf("pinned preview %d %s %v", reads, view.Document, err)
	}
	request.Preview.Mode = "scope"
	view, err = s.Evidence(t.Context(), c, request)
	if err != nil || reads != 1 || !bytes.Contains(view.Document, []byte("scope_comparisons")) {
		t.Fatalf("scope %d %s %v", reads, view.Document, err)
	}
	delete(grants.Principals, "owner")
	if _, err = s.Evidence(t.Context(), c, request); err == nil || reads != 1 {
		t.Fatal("grants bypassed")
	}
	grants.Principals["owner"] = PrincipalGrant{Scopes: map[ports.Scope]bool{ports.ScopeRead: true},
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {repo.Alias: true}}}
	request.Preview.Mode = "pair"
	p.Definition.Spec.Base = ports.GitOID(strings.Repeat("3", 40))
	// The execution checkout may differ from the frozen integration site.
	execution := repo
	execution.Key, execution.Root = "worker-key", "/fixture/worker"
	p.Children[0].Task.Repository = execution
	authority.members[a.Task.ID] = p.Children[0].Task
	authority.parents[pid] = p
	input := gitops.MergePreviewInput{Base: p.Definition.Spec.Base, Mode: gitops.PreviewPair, Repository: repo.Key,
		Algorithm: gitops.PreviewAlgorithm, Policy: contract.SHA256([]byte("policy")),
		Candidates: []gitops.PreviewCandidate{{Source: "explicit", Commit: ports.GitOID(request.Preview.Left)}, {Source: "explicit", Commit: ports.GitOID(request.Preview.Right)}}}
	paths := gitops.PreviewFiles{PathsComplete: true, Shared: []string{}, Conflicts: []string{}, Automatic: []string{}}
	report := gitops.MergePreviewResult{MergePreviewInput: input, PreviewFiles: paths, Complete: true, PreviewedAt: time.Now(), Status: gitops.PreviewClean, Fingerprint: input.Fingerprint(),
		Steps: []gitops.PreviewStep{{PreviewFiles: paths, Status: gitops.PreviewClean, Left: input.Candidates[0].Commit, Right: input.Candidates[1].Commit, Base: input.Base, Tree: input.Base}}}
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"authorized", nil},
		{"mode", func(r map[string]any) { r["mode"] = "ordered_dependencies" }},
		{"cache_selector", func(r map[string]any) { r["cached"] = true }},
		{"candidates", func(r map[string]any) {
			// Even a self-consistent alternative fingerprint must be rejected.
			bad := input
			bad.Candidates = []gitops.PreviewCandidate{input.Candidates[1], input.Candidates[0]}
			r["candidates"], r["preview_fingerprint"] = bad.Candidates, bad.Fingerprint()
			step := r["steps"].([]any)[0].(map[string]any)
			step["left_oid"], step["right_oid"] = step["right_oid"], step["left_oid"]
		}},
		{"contradiction", func(r map[string]any) { r["status"] = "conflict" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := presentation.MergeEvidence(a.Task, &report, false, false)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]map[string]any
			if err = json.Unmarshal(v.Document, &doc); err != nil {
				t.Fatal(err)
			}
			if tc.change != nil {
				tc.change(doc["merge_preview"])
			}
			v.Document, err = json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			s.NodesRPC = activityRPC{read: func(_ ports.NodeBinding, _ ports.ParentFence, _ ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
				return ports.NodeEvidence{Evidence: &v}, nil
			}}
			got, err := s.Evidence(t.Context(), c, request)
			if err != nil || bytes.Contains(got.Document, []byte("candidates")) != (tc.change == nil) || bytes.Contains(got.Document, []byte("steps")) != (tc.change == nil) {
				t.Fatalf("controller forwarded mismatched report or lost valid evidence: %s, %v", got.Document, err)
			}
		})
	}
}
