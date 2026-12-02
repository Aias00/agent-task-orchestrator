package application_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type blockingResourceNode struct {
	onCapture func(ctx context.Context) error
}

func (b blockingResourceNode) Declaration(ports.NodeID, ports.RepoAlias, string) (ports.SHA256, error) {
	return "", nil
}

func (b blockingResourceNode) Capture(ctx context.Context, _ ports.Repository, _ []string) (ports.ResourceSnapshot, error) {
	if b.onCapture != nil {
		if err := b.onCapture(ctx); err != nil {
			return ports.ResourceSnapshot{}, err
		}
	}
	return ports.ResourceSnapshot{Base: ports.GitOID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}, nil
}

func (b blockingResourceNode) Authorize(ports.NodeID, ports.TaskBinding) error { return nil }
func (b blockingResourceNode) Environment(context.Context, ports.ResourceTarget, ports.StoredProjectResource, []ports.SnapshotEntry, ports.ResourceAction, ports.RequestKey) (ports.ResourceEnvironment, error) {
	return ports.ResourceEnvironment{State: "ready"}, nil
}
func (b blockingResourceNode) Content(context.Context, ports.ResourceTarget, ports.StoredProjectResource, string) (ports.PreviewContent, error) {
	return ports.PreviewContent{}, nil
}
func (b blockingResourceNode) CleanupResource(context.Context, ports.StoredProjectResource) error {
	return nil
}

type staticRepoAuth struct{ repo ports.Repository }

func (s staticRepoAuth) Authorize(_ context.Context, _ ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	r := s.repo
	return ports.AuthorizedScope{Repo: &r}, nil
}

type blockingTeamTasks struct {
	facts   ports.TeamTaskFacts
	onApply func(ctx context.Context) error
}

func (b blockingTeamTasks) TeamFacts(context.Context, ports.Caller, ports.TeamTaskTarget) (ports.TeamTaskFacts, error) {
	return b.facts, nil
}

func (b blockingTeamTasks) GraphRepair(ctx context.Context, _ ports.Caller, _ ports.RequestKey, _ ports.GraphRepair, apply bool) (ports.GraphReceipt, error) {
	if apply && b.onApply != nil {
		if err := b.onApply(ctx); err != nil {
			return ports.GraphReceipt{}, err
		}
	}
	return ports.GraphReceipt{
		Revision:    1,
		PriorDigest: ports.SHA256("0000000000000000000000000000000000000000000000000000000000000000"),
		Digest:      ports.SHA256("1111111111111111111111111111111111111111111111111111111111111111"),
		Child:       "up",
		Impact:      ports.SHA256("2222222222222222222222222222222222222222222222222222222222222222"),
	}, nil
}

func (b blockingTeamTasks) GraphReceipt(context.Context, ports.Caller, ports.TeamTaskTarget, ports.PrincipalID, ports.RequestKey) (*ports.GraphReceipt, error) {
	return nil, nil
}

func TestCaptureResourceDoesNotHoldWriteLockDuringExternalIO(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f := projectSetup(t)
	f.app.LegacyBusiness, f.other.LegacyBusiness = true, true
	f.app.ResourceAuth = staticRepoAuth{repo: ports.Repository{Alias: "demo", Key: "demo-key", Root: "/tmp/demo"}}
	concurrentDone := make(chan error, 1)
	f.app.ResourceNode = blockingResourceNode{
		onCapture: func(callCtx context.Context) error {
			// A concurrent write to collaboration DB must complete while Capture is in flight.
			_, err := f.other.CreateIssue(callCtx, operator, ports.CreateIssue{
				Key: "concurrent-during-capture", Project: f.main.ID, Title: "Unblocked", Objective: "Write must not block on Capture",
			})
			concurrentDone <- err
			return err
		},
	}
	_, err := f.app.CaptureResource(ctx, operator, "cap-lock-test", ports.CaptureProjectResource{
		Project: f.main.ID, Repository: "demo", Nodes: []ports.NodeID{"local"},
	})
	projectMust(t, err)
	if err := <-concurrentDone; err != nil {
		t.Fatalf("concurrent write blocked during CaptureResource: %v", err)
	}
}

func TestApplyIssueRepairDoesNotHoldWriteLockDuringGraphRepair(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f := projectSetup(t)
	f.app.LegacyBusiness, f.other.LegacyBusiness = true, true
	issue, native := triggerLinkedIssue(t, f)
	childID := ports.TaskID("task-22222222222222222222222222222222")
	runID := ports.RunID("run-11111111111111111111111111111111")
	target := ports.TeamTaskTarget{TaskID: native.binding.ID, ChildTaskID: &childID}
	concurrentDone := make(chan error, 1)
	f.app.TeamTasks = blockingTeamTasks{
		facts: ports.TeamTaskFacts{
			Child: "up", Target: target, State: "passed", Product: "product-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Generation: 1, Run: &runID,
		},
		onApply: func(callCtx context.Context) error {
			_, err := f.other.CreateIssue(callCtx, operator, ports.CreateIssue{
				Key: "concurrent-during-repair", Project: f.main.ID, Title: "Unblocked repair", Objective: "Write must not block on GraphRepair",
			})
			concurrentDone <- err
			return err
		},
	}
	squad, err := teamResourceSave(t, f.app, operator, f.main.ID, ports.TeamSquad, "delivery", 0, ports.SquadConfig{
		Leader: operator.Principal, Members: []ports.PrincipalID{operator.Principal},
	})
	projectMust(t, err)
	tpl, err := teamResourceSave(t, f.app, operator, f.main.ID, ports.TeamWorkflow, "flow", 0, ports.TeamTemplate{
		Squad: squad.TeamRef,
		Stages: []ports.TeamStage{
			{Stage: ports.IssueDevelop, Assignee: operator.Principal, Gate: ports.GateHandoff},
			{Stage: ports.IssueReview, Assignee: operator.Principal, Gate: ports.GatePassed, ReturnTo: ports.IssueDevelop},
			{Stage: ports.IssueArchived, Gate: ports.GateHandoff},
		},
	})
	projectMust(t, err)
	act := func(key, action string, mutate func(*ports.IssueTeamAction)) ports.IssueWorkflow {
		t.Helper()
		curr, err := f.app.AuthorizeIssue(ctx, operator, issue.ID, ports.IssueRead)
		projectMust(t, err)
		q := ports.IssueTeamAction{
			IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: ports.RequestKey(key), Expected: curr.Revision},
			Action:        action,
			Reason:        "lock test",
		}
		if mutate != nil {
			mutate(&q)
		}
		out, err := f.app.IssueTeamAction(ctx, operator, q)
		projectMust(t, err)
		return out
	}
	act("adopt", "adopt", func(q *ports.IssueTeamAction) { q.Template = &tpl.TeamRef })
	act("advance", "advance", nil)
	act("propose", "propose_repair", func(q *ports.IssueTeamAction) {
		q.Repair = &ports.GraphRepair{Target: target, Generation: 1, Run: &runID, Product: "product-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RepairChild: "fix"}
	})
	applied := act("apply", "apply_repair", nil)
	if applied.Stage != ports.IssueDevelop || applied.Repair == nil || applied.Repair.Receipt == nil {
		raw, _ := json.Marshal(applied)
		t.Fatalf("expected repair applied and stage returned to develop, got %s", raw)
	}
	if err := <-concurrentDone; err != nil {
		t.Fatalf("concurrent write blocked during apply_repair: %v", err)
	}
}
