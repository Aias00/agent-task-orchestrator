package application_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func teamResourceSave(t *testing.T, a *application.Projects, c ports.Caller, project ports.ProjectID, kind ports.TeamKind, name string, revision ports.Revision, body any) (ports.TeamResource, error) {
	t.Helper()
	raw, err := json.Marshal(body)
	projectMust(t, err)
	key, err := contract.NewID("request")
	projectMust(t, err)
	return a.SaveTeamResource(t.Context(), c, ports.RequestKey(key), ports.TeamResource{Project: project, Kind: kind, TeamRef: ports.TeamRef{Name: name, Revision: revision}, Body: raw})
}

type clusterTeamRepository struct{ ports.ProjectRepository }

func (clusterTeamRepository) Control() ports.TaskControl {
	return ports.TaskControl{Authority: ports.ClusterAuthority, ID: "fixture"}
}

type teamRepoGrant struct{}

func (teamRepoGrant) Authorize(_ context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if r.Node != nil && *r.Node == "hidden" {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrNotFound, nil)
	}
	return ports.AuthorizedScope{}, nil
}

type denyLaunch struct {
	application.ProjectTaskAuthority
	launches int
}

func (a *denyLaunch) Prepare(context.Context, ports.Caller, ports.SpecSource) (*ports.Repository, error) {
	a.launches++
	return nil, contract.Error(ports.ErrInternal, nil)
}

func TestTeamWorkflowSkillsPlacementAndPendingGrantRevocation(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	f.app.LegacyBusiness, f.other.LegacyBusiness = true, true
	owner := f.person(t, "team-owner", ports.ProjectAdmin)
	user := f.person(t, "engineer", ports.ProjectMember)
	owner.Authority, user.Authority = ports.ClusterAuthority, ports.ClusterAuthority
	a := &application.Projects{LegacyBusiness: true, Repository: clusterTeamRepository{f.app.Repository}, TeamAuthorization: teamRepoGrant{}}
	launcher := &denyLaunch{}
	a.Tasks = launcher
	installed := true
	codex := ports.DoctorReport{Diagnostics: []ports.CapabilityDiagnostic{{
		Declaration: ports.CapabilityDeclaration{Name: "worker", Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "batch", Supported: true}, Installed: &installed,
	}, {Declaration: ports.CapabilityDeclaration{Name: "reviewer", Provider: ports.ProviderCodex, Role: ports.ProcessReviewer, Protocol: "batch", Supported: true}, Installed: &installed}}}
	observe := func(name ports.NodeID, ready bool, slots int, report ports.DoctorReport) ports.NodeObservation {
		return ports.NodeObservation{Binding: ports.NodeBinding{Node: name}, Ready: ready, Current: ready, Repositories: []ports.RepoAlias{"demo"}, Capacity: 2, Reservations: slots, Capabilities: report}
	}
	a.TeamNodes = func(context.Context, ports.Caller) ([]ports.NodeObservation, error) {
		return []ports.NodeObservation{
			observe("offline", false, 0, codex), observe("full", true, 2, codex), observe("missing-provider", true, 0, ports.DoctorReport{}), observe("ready", true, 1, codex), observe("hidden", true, 0, codex),
		}, nil
	}
	skill := ports.SkillRevision{Source: "repo:docs/contract.md", SourceRevision: "fixture-revision-a", Text: "Preserve older callers."}
	saved, err := teamResourceSave(t, a, owner, f.main.ID, ports.TeamSkill, "compat", 0, skill)
	projectMust(t, err)
	agent := ports.TeamAgentConfig{Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "batch", Instructions: "Run the authorized checks.",
		Repositories: []ports.RepoAlias{"demo"}, Users: []ports.PrincipalID{user.Principal}, Managers: []ports.PrincipalID{user.Principal}, Skills: []ports.TeamRef{saved.TeamRef}, Capabilities: []ports.CapabilityName{"resume"}}
	first, err := teamResourceSave(t, a, owner, f.main.ID, ports.TeamAgent, "developer", 0, agent)
	projectMust(t, err)
	skill.Text, skill.SourceRevision = "New strategy for a later contract.", "fixture-revision-b"
	_, err = teamResourceSave(t, a, owner, f.main.ID, ports.TeamSkill, "compat", 1, skill)
	projectMust(t, err)
	preview, err := a.PreviewTeamAgent(ctx, owner, f.main.ID, first.TeamRef, "demo")
	projectMust(t, err)
	if !strings.Contains(preview.Instructions, "Preserve older callers.") || strings.Contains(preview.Instructions, skill.Text) || len(preview.Candidates) != 4 || *preview.Candidates[0].Node != "ready" {
		t.Fatalf("wrong fixed instructions or candidate ordering: %+v", preview)
	}
	want := map[ports.NodeID]ports.ErrorCode{"offline": ports.ErrNodeUnavailable, "full": ports.ErrNodeCapacity, "missing-provider": ports.ErrUnsupportedCapability, "ready": ""}
	for _, c := range preview.Candidates {
		if code, ok := want[*c.Node]; !ok || code != c.Reason {
			t.Fatalf("candidate: %+v", c)
		}
	}
	userPreview, err := a.PreviewTeamAgent(ctx, user, f.main.ID, first.TeamRef, "demo")
	projectMust(t, err)
	if userPreview.Instructions != "" {
		t.Fatal("non-admin preview disclosed role instructions")
	}
	i, err := a.CreateIssue(ctx, user, ports.CreateIssue{Key: "placed-issue", Project: f.main.ID, Title: "Compatibility", Objective: "Migrate callers"})
	projectMust(t, err)
	dispatch, err := a.QueueIssueDispatch(ctx, user, ports.QueueIssueDispatch{IssueMutation: ports.IssueMutation{Issue: i.ID, Key: "bind-agent", Expected: i.Revision},
		Repository: "demo", Spec: json.RawMessage(`{"worker_contract":{"scope":"The authorized source files."}}`), Purpose: "Compatibility", Agents: []ports.TeamPlacement{{Agent: first.TeamRef}}})
	projectMust(t, err)
	var recorded ports.ProjectDispatchIntent
	projectMust(t, a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error { recorded, err = tx.Dispatch(dispatch.ID); return err }))
	if recorded.Request.Node == nil || *recorded.Request.Node != "ready" || !strings.Contains(string(recorded.Request.RawSpec), "Preserve older callers.") || recorded.Agents[0].Agent != first.TeamRef {
		t.Fatalf("unexpected frozen dispatch: %+v", recorded)
	}
	review, err := teamResourceSave(t, a, owner, f.main.ID, ports.TeamAgent, "review", 0, ports.TeamAgentConfig{
		Provider: ports.ProviderCodex, Role: ports.ProcessReviewer, Protocol: "batch", Repositories: []ports.RepoAlias{"demo"},
		Instructions: "Inspect compatibility only.", Capabilities: []ports.CapabilityName{"read_only_review"}, Users: []ports.PrincipalID{user.Principal},
	})
	projectMust(t, err)
	profile, err := a.QueueIssueDispatch(ctx, user, ports.QueueIssueDispatch{
		IssueMutation: ports.IssueMutation{Issue: i.ID, Key: "review-placement", Expected: 2}, Repository: "demo", Purpose: "Read-only review",
		Spec:   json.RawMessage(`{"reviewer":{"members":[{"id":"compatibility","agent":{"kind":"claude"}},{"id":"design","agent":{"kind":"agy"}}]}}`),
		Agents: []ports.TeamPlacement{{Agent: review.TeamRef, Reviewer: "compatibility"}},
	})
	projectMust(t, err)
	projectMust(t, a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error { recorded, err = tx.Dispatch(profile.ID); return err }))
	frozen := string(recorded.Request.RawSpec)
	if !strings.Contains(frozen, `"kind":"codex"`) || !strings.Contains(frozen, `"kind":"agy"`) || strings.Contains(frozen, `"kind":"claude"`) || !strings.Contains(frozen, "Inspect compatibility only.") {
		t.Fatalf("profile did not preserve the other review member: %s", frozen)
	}
	agent.Users = nil
	_, err = teamResourceSave(t, a, user, f.main.ID, ports.TeamAgent, "developer", 1, agent)
	projectCode(t, err, ports.ErrForbidden)
	_, err = teamResourceSave(t, a, owner, f.main.ID, ports.TeamAgent, "developer", 1, agent)
	projectMust(t, err)
	denied, err := a.DispatchProjectIntent(ctx, dispatch.ID)
	projectMust(t, err)
	if denied.State != ports.DispatchDenied || denied.Failure != ports.ErrForbidden || launcher.launches != 0 {
		t.Fatalf("revoked Agent grant crossed the task authority: %+v", denied)
	}
}

func TestTeamWorkflowPinnedTemplateLeaderHandoffAndRevocation(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	f.app.LegacyBusiness, f.other.LegacyBusiness = true, true
	leader := f.person(t, "leader", ports.ProjectMember)
	engineer := f.person(t, "engineer", ports.ProjectMember)
	reviewer := f.person(t, "reviewer", ports.ProjectMember)
	outsider := f.person(t, "outside-squad", ports.ProjectMember)
	squad, err := teamResourceSave(t, f.app, operator, f.main.ID, ports.TeamSquad, "delivery", 0, ports.SquadConfig{
		Leader: leader.Principal, Members: []ports.PrincipalID{leader.Principal, engineer.Principal, reviewer.Principal},
	})
	projectMust(t, err)
	template := ports.TeamTemplate{Squad: squad.TeamRef, Escalation: operator.Principal, Stages: []ports.TeamStage{
		{Stage: ports.IssueDevelop, Assignee: engineer.Principal, Gate: ports.GateHandoff},
		{Stage: ports.IssueReview, Assignee: reviewer.Principal, Gate: ports.GatePassed, ReturnTo: ports.IssueDevelop},
		{Stage: ports.IssueArchived, Gate: ports.GateHandoff},
	}}
	saved, err := teamResourceSave(t, f.app, operator, f.main.ID, ports.TeamWorkflow, "migration", 0, template)
	projectMust(t, err)
	i := f.issue(t, "issue-team", "Migration")
	act := func(c ports.Caller, key, action string, to ports.PrincipalID) (ports.IssueWorkflow, error) {
		curr, err := f.app.AuthorizeIssue(ctx, operator, i.ID, ports.IssueRead)
		projectMust(t, err)
		return f.app.IssueTeamAction(ctx, c, ports.IssueTeamAction{IssueMutation: ports.IssueMutation{Issue: i.ID, Key: ports.RequestKey(key), Expected: curr.Revision}, Action: action, To: to, Reason: "Coordinate delivery", Template: &saved.TeamRef})
	}
	out, err := act(operator, "adopt-template", "adopt", "")
	projectMust(t, err)
	if out.Assignee != engineer.Principal {
		t.Fatalf("wrong initial assignee: %+v", out)
	}
	template.Stages[1].Assignee = leader.Principal
	updated, err := teamResourceSave(t, f.app, operator, f.main.ID, ports.TeamWorkflow, "migration", 1, template)
	projectMust(t, err)
	_, err = teamResourceSave(t, f.app, operator, f.main.ID, ports.TeamWorkflow, "migration", 1, template)
	projectCode(t, err, ports.ErrStaleRequest)
	_, err = act(outsider, "intrude", "handoff", engineer.Principal)
	projectCode(t, err, ports.ErrForbidden)
	_, err = act(engineer, "wrong-target", "handoff", outsider.Principal)
	projectCode(t, err, ports.ErrForbidden)
	out, err = act(engineer, "to-reviewer", "handoff", reviewer.Principal)
	projectMust(t, err)
	if out.Assignee != reviewer.Principal {
		t.Fatalf("wrong handoff: %+v", out)
	}
	out, err = act(reviewer, "loop-back", "handoff", engineer.Principal)
	projectMust(t, err)
	if out.Assignee != leader.Principal || out.Blocked != "handoff_loop" {
		t.Fatalf("loop failed to find leader: %+v", out)
	}
	out, err = act(leader, "advance", "advance", "")
	projectMust(t, err)
	if out.Stage != ports.IssueReview || out.Assignee != reviewer.Principal || out.Template.Revision != 1 || updated.Revision != 2 {
		t.Fatalf("template changed existing work: %+v", out)
	}
	f.member(t, "revoke-reviewer", reviewer.Principal, ports.ProjectMember, false)
	_, err = act(reviewer, "revoked-advance", "advance", "")
	projectCode(t, err, ports.ErrNotFound)
	after, err := f.other.ReadIssueWorkflow(ctx, leader, i.ID)
	projectMust(t, err)
	if after.Assignee != leader.Principal || after.Blocked != "assignee_revoked" {
		t.Fatalf("revocation didn't return to leader: %+v", after)
	}
	events, err := f.app.IssueTimeline(ctx, leader, i.ID, "", 20)
	projectMust(t, err)
	if events.Items[len(events.Items)-1].Kind != "team.assignee_revoked" {
		t.Fatal("revocation missing history")
	}
}

type placementTaskBoundary struct {
	application.ProjectTaskAuthority
	submits int
}

func (p *placementTaskBoundary) Prepare(context.Context, ports.Caller, ports.SpecSource) (*ports.Repository, error) {
	return &ports.Repository{Alias: "demo", Key: "fixture-repo", Root: "/fixture"}, nil
}

func (p *placementTaskBoundary) Submit(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	p.submits++
	return ports.SubmissionReceipt{Task: ports.TaskBinding{ID: "task-00000000000000000000000000000008", Kind: ports.StandaloneTask}}, nil
}

func TestCollaborationDeliveryFrozenAgentCapabilityRecheck(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	f.app.LegacyBusiness, f.other.LegacyBusiness = true, true
	owner := f.person(t, "capacity-owner", ports.ProjectAdmin)
	owner.Authority = ports.ClusterAuthority
	boundary := &placementTaskBoundary{}
	app := &application.Projects{LegacyBusiness: true, Repository: clusterTeamRepository{f.app.Repository}, TeamAuthorization: teamRepoGrant{}, Tasks: boundary}
	decl := ports.CapabilityDeclaration{Name: "worker", Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "app_server", Supported: true}
	live := decl
	live.Name = "live_input"
	installed := true
	observation := ports.NodeObservation{
		Binding: ports.NodeBinding{Node: "capable", Instance: "instance-one"}, Ready: true, Current: true, Capacity: 4, Repositories: []ports.RepoAlias{"demo"},
		Capabilities: ports.DoctorReport{Diagnostics: []ports.CapabilityDiagnostic{{Declaration: decl, Installed: &installed}},
			Witnesses: []ports.CapabilityWitness{{Declaration: live, State: ports.ObservationWitnessed}}},
	}
	app.TeamNodes = func(context.Context, ports.Caller) ([]ports.NodeObservation, error) {
		return []ports.NodeObservation{observation}, nil
	}
	agent, err := teamResourceSave(t, app, owner, f.main.ID, ports.TeamAgent, "live-worker", 0, ports.TeamAgentConfig{
		Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "app_server",
		Repositories: []ports.RepoAlias{"demo"}, Capabilities: []ports.CapabilityName{"live_input"},
	})
	projectMust(t, err)
	queue := func(key ports.RequestKey) ports.DispatchReceipt {
		t.Helper()
		issue, err := app.CreateIssue(ctx, owner, ports.CreateIssue{Key: key + "-issue", Project: f.main.ID, Title: string(key), Objective: "Use the native live input channel"})
		projectMust(t, err)
		out, err := app.QueueIssueDispatch(ctx, owner, ports.QueueIssueDispatch{
			IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: key, Expected: issue.Revision}, Repository: "demo", Purpose: "Verify placement",
			Spec: json.RawMessage(`{"worker_contract":{"scope":"Fixture work"}}`), Agents: []ports.TeamPlacement{{Agent: agent.TeamRef}},
		})
		projectMust(t, err)
		return out
	}
	lost := queue("lost-witness")
	stable := queue("stable-witness")
	replaced := queue("replaced-instance")
	var frozen ports.ProjectDispatchIntent
	projectMust(t, app.Repository.Read(ctx, func(tx ports.ProjectReadTx) error { frozen, err = tx.Dispatch(lost.ID); return err }))
	if len(frozen.Agents) != 1 || len(frozen.Agents[0].Required) != 1 || frozen.Agents[0].Required[0] != "live_input" {
		t.Fatalf("Agent capability was not frozen: %+v", frozen.Agents)
	}
	witnesses := observation.Capabilities.Witnesses
	observation.Capabilities.Witnesses = nil
	out, err := app.DispatchProjectIntent(ctx, lost.ID)
	projectMust(t, err)
	if out.State != ports.DispatchDenied || out.Failure != ports.ErrUnsupportedCapability || boundary.submits != 0 {
		t.Fatalf("missing witness was allowed to issue a task: %+v", out)
	}
	observation.Capabilities.Witnesses = witnesses
	observation.Binding.Instance = "instance-two"
	out, err = app.DispatchProjectIntent(ctx, replaced.ID)
	projectMust(t, err)
	if out.State != ports.DispatchDenied || out.Failure != ports.ErrBindingChanged || boundary.submits != 0 {
		t.Fatalf("replacement instance was allowed to issue a task: %+v", out)
	}
	observation.Binding.Instance = "instance-one"
	out, err = app.DispatchProjectIntent(ctx, stable.ID)
	projectMust(t, err)
	if out.State != ports.DispatchAccepted || boundary.submits != 1 {
		t.Fatalf("compatible frozen placement did not issue once: %+v", out)
	}
}
