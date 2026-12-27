package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type requirementReadScope struct {
	ports.Authorizer
	hidden ports.TaskID
}

type requirementClusterAuthority struct {
	cluster.ServiceAuthority
	snapshot ports.ParentSnapshot
	node     ports.NodeBinding
	inputs   ports.ParentAuthority
}

func (a requirementClusterAuthority) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return a.snapshot, nil
}

func (a requirementClusterAuthority) ResolveMember(_ context.Context, id ports.TaskID) (*ports.TaskBinding, error) {
	for _, member := range append(a.snapshot.Children, a.snapshot.Final) {
		if member.Task.ID == id {
			return &member.Task, nil
		}
	}
	return nil, nil
}

func (a requirementClusterAuthority) ParentCommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.ParentCommand], error) {
	return ports.Page[ports.ParentCommand]{}, nil
}

func (a requirementClusterAuthority) ReadParentInputs(ctx context.Context, b ports.TaskBinding) ([]ports.InputRecord, error) {
	return a.inputs.ReadParentInputs(ctx, b)
}

func (a requirementClusterAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return []ports.NodeObservation{{Binding: a.node}}, nil
}

type requirementClusterNode struct {
	ports.NodeRPC
	authority requirementClusterAuthority
	host      *host.RuntimeHost
	legacy    bool
}

func (n *requirementClusterNode) ChildEvidence(ctx context.Context, node ports.NodeBinding, fence ports.ParentFence, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	member, err := n.authority.ResolveMember(ctx, req.TaskID)
	if err != nil || member == nil || node != n.authority.node || member.ChildName != fence.ChildName {
		return ports.NodeEvidence{}, contract.Error(ports.ErrBindingChanged, &req.TaskID)
	}
	if n.legacy && req.Status.VerifyRequirementProduct {
		return ports.NodeEvidence{}, contract.Error(ports.ErrUsage, nil)
	}
	view, err := n.host.ReadEvidence(ctx, *member, req)
	if err != nil {
		return ports.NodeEvidence{}, err
	}
	wire, err := json.Marshal(view)
	if err != nil {
		return ports.NodeEvidence{}, err
	}
	var observed ports.NodeEvidence
	err = json.Unmarshal(wire, &observed)
	return observed, err
}

func (s *requirementReadScope) Authorize(ctx context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if s.hidden != "" && req.Operation == ports.OpStatus && req.Task != nil && req.Task.TaskID == s.hidden {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrForbidden, nil)
	}
	return s.Authorizer.Authorize(ctx, req)
}

func TestParentRequirementCoverage(t *testing.T) {
	type coverageDocument struct {
		Rows []ports.RequirementCoverage `json:"requirement_coverage"`
	}
	setup := func(f *gitGraphFixture) *requirementReadScope {
		trust := &requirementReadScope{Authorizer: host.LocalTrust{Rows: f.store, Parents: f.authority, Repos: f.queries.Repos}}
		f.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: f.authority, Auth: trust}}
		f.queries.Auth, f.gw.Backend.Authorizer, f.queries.Git = trust, trust, f.repoGit
		return trust
	}
	status := func(t *testing.T, f *gitGraphFixture, suffix string) ([]ports.RequirementCoverage, []byte) {
		t.Helper()
		request := request(f.ctx, "GET", "/api/v1/tasks/"+string(f.parentID)+suffix, "", "")
		rep := replyFrom(t, f.handler(), request)
		requireReply(t, rep, "")
		return decode[coverageDocument](t, rep.Data).Rows, rep.Data
	}
	execute := func(t *testing.T, f *gitGraphFixture, pos int, name string) {
		t.Helper()
		if len(f.launched) <= pos || f.launched[pos].Task.ChildName != name {
			t.Fatalf("expected dispatch of %s at %d, got %+v", name, pos, f.launched)
		}
		must(t, f.executor.Execute(f.ctx, f.launched[pos]))
	}
	accept := func(t *testing.T, f *gitGraphFixture, member ports.ChildSnapshot) {
		t.Helper()
		if member.State != "awaiting_acceptance" || task.MemberAcceptance(member) == nil {
			t.Fatalf("missing manual gate: %+v", member)
		}
		must(t, f.engine.ControlLocal(f.ctx, f.parentID, parent.Control{Kind: ports.CommandAccept, Actor: "fixture",
			Fence: ports.ParentFence{ChildName: member.Task.ChildName}, Acceptance: task.MemberAcceptance(member), Note: []byte("synthetic decision")}))
	}
	expect := func(t *testing.T, rows []ports.RequirementCoverage, states ...string) {
		t.Helper()
		if len(rows) != len(states) {
			t.Fatalf("coverage = %+v, expected %v", rows, states)
		}
		for i, state := range states {
			if rows[i].Status != state {
				t.Fatalf("requirement %s = %+v, expected %s", rows[i].ID, rows[i], state)
			}
		}
	}

	t.Run("manual_and_command_evidence", func(t *testing.T) {
		f := newGitGraphWithManual(t, 1, "test -f a.txt && test -f b.txt", true,
			graphChild{name: "a", covers: true, manual: true}, graphChild{name: "b", covers: true})
		trust := setup(f)
		f.tick(t)
		execute(t, f, 0, "a")
		waiting := f.tick(t)
		part, _ := status(t, f, "")
		expect(t, part, "child_evidence_final_pending", "pending")
		if len(part[0].Contributions) != 2 || part[0].Contributions[0].ReceiptID == "" ||
			part[0].Contributions[1].Status != "pending" || part[1].Contributions[0].Status != "awaiting_acceptance" {
			t.Fatalf("partial coverage = %+v", part)
		}
		accept(t, f, waiting.Children[0])
		f.tick(t)
		execute(t, f, 1, "b")
		f.tick(t)
		before, _ := status(t, f, "?overview=true")
		expect(t, before, "child_evidence_final_pending", "child_evidence_final_pending")
		if before[1].Contributions[0].Source != ports.ProofHuman || before[1].Contributions[0].ReceiptID == "" {
			t.Fatalf("child human evidence = %+v", before[1].Contributions)
		}
		execute(t, f, 2, contract.FinalChild)
		waiting = f.tick(t)
		during, _ := status(t, f, "")
		expect(t, during, "passed", "awaiting_acceptance")
		accept(t, f, waiting.Final)
		completed := f.tick(t)
		after, _ := status(t, f, "?check_history=true")
		expect(t, after, "passed", "passed")
		if after[0].FinalEvidence.Source != ports.ProofHostCheck || after[0].FinalEvidence.ReceiptID == "" ||
			after[1].FinalEvidence.Source != ports.ProofHuman || after[1].FinalEvidence.ReceiptID == "" {
			t.Fatalf("final receipts = %+v / %+v", after[0].FinalEvidence, after[1].FinalEvidence)
		}
		mcp := workflowMCP(t, f.localFixture, f.handler(), "ato_status", map[string]any{"task_id": string(f.parentID)})
		requireReply(t, mcp, "")
		if rows := decode[coverageDocument](t, mcp.Data).Rows; !reflect.DeepEqual(rows, after) {
			t.Fatalf("MCP status differs from REST: %+v", rows)
		}
		var stdout, stderr bytes.Buffer
		if code := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &stdout, Err: &stderr}, []string{"status", string(f.parentID), "--overview"}); code != 0 ||
			!strings.Contains(stdout.String(), "REQUIREMENT") || !strings.Contains(stdout.String(), after[0].FinalEvidence.ReceiptID) {
			t.Fatalf("CLI overview did not render final evidence: %d %s %s", code, &stdout, &stderr)
		}
		var node ports.NodeID = "node"
		completed.Definition.Integration, completed.Definition.FinalExecution = &node, &node
		completed.Definition.NodeRepositories = map[ports.NodeID]ports.Repository{node: f.repo}
		for i := range completed.Definition.Children {
			completed.Definition.Children[i].Execution = &node
		}
		clusterState := requirementClusterAuthority{snapshot: completed, node: ports.NodeBinding{Node: node, Instance: "fixture-instance"}, inputs: f.authority}
		rpc := &requirementClusterNode{authority: clusterState, host: &host.RuntimeHost{Queries: f.queries}}
		grants := cluster.Grants{Authority: clusterState, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
			"fixture": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true},
				Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node: {f.repo.Alias: true}}},
		}}
		controller := cluster.Service{Authority: clusterState, Auth: grants, NodesRPC: rpc, RPCTimeout: 5 * time.Second}
		who := ports.Caller{Principal: "fixture", Origin: ports.OriginREST, Authority: ports.ClusterAuthority}
		req := ports.StatusRequest{Target: ports.TaskTarget{TaskID: f.parentID}}
		for _, overview := range []bool{false, true} {
			req.Overview = overview
			view, err := controller.Status(f.ctx, who, req)
			must(t, err)
			if !reflect.DeepEqual(view.RequirementCoverage, after) {
				t.Fatalf("cluster status differs from local: %+v / %+v", view.RequirementCoverage, after)
			}
		}
		rpc.legacy = true
		legacy, err := controller.Status(f.ctx, who, req)
		must(t, err)
		expect(t, legacy.RequirementCoverage, "pending", "pending")
		if legacy.Parent.Final.State != "passed" || legacy.RequirementCoverage[0].FinalEvidence != nil {
			t.Fatalf("older node spoiled checkpoint status or invented a witness: %+v", legacy)
		}

		trust.hidden = waiting.Children[0].Task.ID
		filtered, wire := status(t, f, "")
		expect(t, filtered, "passed", "passed")
		if len(filtered[0].Contributions) != 1 || len(filtered[1].Contributions) != 0 ||
			bytes.Contains(wire, []byte(after[0].Contributions[0].ReceiptID)) ||
			bytes.Contains(wire, []byte(after[1].Contributions[0].ReceiptID)) ||
			bytes.Contains(wire, []byte(task.MemberDecision(completed.Children[0].Task.ID, *completed.Children[0].Approval).ID)) {
			t.Fatalf("unauthorized child receipt was visible: %s", wire)
		}
		trust.hidden = waiting.Final.Task.ID
		filtered, _ = status(t, f, "?overview=true")
		expect(t, filtered, "child_evidence_final_pending", "child_evidence_final_pending")
		trust.hidden = ""

		final := f.launched[2]
		file := filepath.Join(final.Worktree.Path, "a.txt")
		original, err := os.ReadFile(file)
		must(t, err)
		must(t, os.WriteFile(file, []byte("drifted"), 0600))
		drifted, _ := status(t, f, "")
		expect(t, drifted, "child_evidence_final_pending", "child_evidence_final_pending")
		must(t, os.WriteFile(file, original, 0600))
		must(t, f.engine.RecheckFinalLocal(f.ctx, f.parentID, true))
		rechecking, _ := status(t, f, "?check_history=true")
		expect(t, rechecking, "child_evidence_final_pending", "child_evidence_final_pending")
		f.tick(t)
		execute(t, f, 3, contract.FinalChild)
		newRun := f.tick(t)
		rechecked, _ := status(t, f, "")
		expect(t, rechecked, "passed", "awaiting_acceptance")
		if *after[0].FinalEvidence.RunID == *rechecked[0].FinalEvidence.RunID {
			t.Fatal("final recheck reused the historical run")
		}
		member := newRun.Children[0]
		_, err = f.engine.GraphRepairLocal(f.ctx, ports.Caller{Principal: "fixture"}, "rebuild-covered-child", ports.GraphRepair{
			Target: ports.TeamTaskTarget{TaskID: f.parentID, ChildTaskID: &member.Task.ID}, Expected: ports.Revision(len(newRun.Graph)),
			Epoch: newRun.Epoch, Generation: member.Generation, Run: member.RunID, Product: member.Artifact.ProductID,
			Reason: "synthetic withdrawal of covered product",
		}, true)
		must(t, err)
		rebuilt, _ := status(t, f, "?check_history=true")
		expect(t, rebuilt, "child_evidence_final_pending", "pending")
		if rebuilt[0].Contributions[0].ReceiptID != "" || rebuilt[1].Contributions[0].ReceiptID != "" {
			t.Fatalf("obsolete generation remained in coverage: %+v", rebuilt)
		}
		history, err := f.store.CheckHistory(f.ctx, member.Task.ID)
		must(t, err)
		if len(history) != 1 || history[0].Proof.ReceiptID != after[0].Contributions[0].ReceiptID {
			t.Fatalf("historical check was lost: %+v", history)
		}
	})

	t.Run("failed_final_and_legacy_without_mappings", func(t *testing.T) {
		for _, mapped := range []bool{true, false} {
			f := newGitGraph(t, 1, "test -f missing.txt", graphChild{name: "a", covers: mapped})
			setup(f)
			f.tick(t)
			execute(t, f, 0, "a")
			f.tick(t)
			execute(t, f, 1, contract.FinalChild)
			f.tick(t)
			rows, wire := status(t, f, "")
			expect(t, rows, "failed")
			if rows[0].FinalEvidence.Source != ports.ProofHostCheck || (len(rows[0].Contributions) != 0) != mapped ||
				!bytes.Contains(wire, []byte(`"final_acceptance"`)) {
				t.Fatalf("failed parent coverage = %+v", rows)
			}
		}
	})

	t.Run("failed_recheck_keeps_prior_pass_in_history", func(t *testing.T) {
		f := newGitGraph(t, 1, "test ! -f ../../reject-final-recheck", graphChild{name: "a", covers: true})
		setup(f)
		f.tick(t)
		execute(t, f, 0, "a")
		f.tick(t)
		execute(t, f, 1, contract.FinalChild)
		p := f.tick(t)
		passed, _ := status(t, f, "")
		expect(t, passed, "passed")
		must(t, os.WriteFile(filepath.Join(f.root, "reject-final-recheck"), []byte("fixture"), 0600))
		must(t, f.engine.RecheckFinalLocal(f.ctx, f.parentID, true))
		f.tick(t)
		execute(t, f, 2, contract.FinalChild)
		f.tick(t)
		failed, _ := status(t, f, "?check_history=true")
		expect(t, failed, "failed")
		if *passed[0].FinalEvidence.RunID == *failed[0].FinalEvidence.RunID ||
			passed[0].FinalEvidence.ReceiptID == failed[0].FinalEvidence.ReceiptID {
			t.Fatalf("failed recheck exposed the prior pass: %+v", failed)
		}
		history, err := f.store.CheckHistory(f.ctx, p.Final.Task.ID)
		must(t, err)
		if len(history) != 2 || !history[0].Superseded || history[0].Proof.ReceiptID != passed[0].FinalEvidence.ReceiptID {
			t.Fatalf("unexpected final history: %+v", history)
		}
	})
}
