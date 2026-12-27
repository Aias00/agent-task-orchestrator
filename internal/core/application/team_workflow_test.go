package application_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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
	owner := f.person(t, "team-owner", ports.ProjectAdmin)
	user := f.person(t, "engineer", ports.ProjectMember)
	owner.Authority, user.Authority = ports.ClusterAuthority, ports.ClusterAuthority
	a := &application.Projects{Repository: clusterTeamRepository{f.app.Repository}, TeamAuthorization: teamRepoGrant{}}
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

func TestTeamWorkflowHistoricalReadAndHandoff(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	assignee := f.person(t, "engineer", ports.ProjectMember)
	recipient := f.person(t, "reviewer", ports.ProjectMember)
	outsider := f.person(t, "outsider", ports.ProjectMember)
	squad, err := teamResourceSave(t, f.app, operator, f.main.ID, ports.TeamSquad, "delivery", 0, ports.SquadConfig{
		Leader: assignee.Principal, Members: []ports.PrincipalID{assignee.Principal, recipient.Principal},
	})
	projectMust(t, err)
	type legacyStage struct {
		Stage    ports.IssueStage  `json:"stage"`
		Assignee ports.PrincipalID `json:"assignee,omitempty"`
		Gate     string            `json:"gate"`
	}
	template := struct {
		Squad  ports.TeamRef `json:"squad"`
		Stages []legacyStage `json:"stages"`
	}{Squad: squad.TeamRef, Stages: []legacyStage{
		{Stage: ports.IssueTriage, Assignee: assignee.Principal, Gate: "handoff"},
		{Stage: ports.IssueArchived, Gate: "handoff"},
	}}
	_, err = teamResourceSave(t, f.app, operator, f.main.ID, ports.TeamWorkflow, "migration", 0, template)
	projectCode(t, err, ports.ErrUnsupportedCapability)
	body, err := json.Marshal(template)
	projectMust(t, err)
	ref := ports.TeamRef{Name: "migration", Revision: 1}
	i := f.issue(t, "issue-team", "Migration")
	projectMust(t, f.app.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := tx.InsertTeamResource(ports.TeamResource{Project: i.Project, Kind: ports.TeamWorkflow, TeamRef: ref,
			Body: body, Actor: operator.Principal}); err != nil {
			return err
		}
		return tx.PutWorkflow(i.ID, ports.IssueWorkflow{Template: ref, Stage: i.Stage, Assignee: assignee.Principal})
	}))
	i, err = f.app.AssignIssue(ctx, operator, ports.IssueMutation{Issue: i.ID, Key: "assign-engineer", Expected: i.Revision},
		assignee.Principal, "Coordinate delivery")
	projectMust(t, err)
	resources, err := f.app.TeamResources(ctx, operator, i.Project, ports.TeamWorkflow, &ref)
	projectMust(t, err)
	if len(resources) != 1 || resources[0].TeamRef != ref {
		t.Fatalf("historical template missing: %+v", resources)
	}
	q := ports.IssueTeamAction{IssueMutation: ports.IssueMutation{Issue: i.ID, Key: "adopt-template", Expected: i.Revision}, Action: "adopt", Template: &ref}
	_, err = f.app.IssueTeamAction(ctx, operator, q)
	projectCode(t, err, ports.ErrUnsupportedCapability)
	q.Action, q.Key, q.Template = "advance", "advance-template", nil
	_, err = f.app.IssueTeamAction(ctx, assignee, q)
	projectCode(t, err, ports.ErrUnsupportedCapability)
	q.Action, q.Key, q.To, q.Reason = "handoff", "handoff-issue", recipient.Principal, "Coordinate delivery"
	_, err = f.app.IssueTeamAction(ctx, outsider, q)
	projectCode(t, err, ports.ErrForbidden)
	out, err := f.app.IssueTeamAction(ctx, assignee, q)
	projectMust(t, err)
	if out.Assignee != recipient.Principal || out.Stage != i.Stage || out.Template != ref {
		t.Fatalf("handoff changed the historical workflow: %+v", out)
	}
	f.member(t, "revoke-reviewer", recipient.Principal, ports.ProjectMember, false)
	after, err := f.other.ReadIssueWorkflow(ctx, assignee, i.ID)
	projectMust(t, err)
	if after.Assignee != recipient.Principal || after.Stage != i.Stage || after.Template != ref {
		t.Fatalf("readback changed the historical workflow: %+v", after)
	}
}

type historicalTeamFacts struct {
	ports.TeamTaskAuthority
	read func(ports.Caller, ports.TeamTaskTarget) (ports.TeamTaskFacts, error)
}

func (f historicalTeamFacts) TeamFacts(_ context.Context, caller ports.Caller, target ports.TeamTaskTarget) (ports.TeamTaskFacts, error) {
	return f.read(caller, target)
}

func TestTeamWorkflowHistoricalEvidence(t *testing.T) {
	f := projectSetup(t)
	issue, native := triggerLinkedIssue(t, f)
	target := ports.TeamTaskTarget{TaskID: native.binding.ID}
	run := ports.RunID("run-11111111111111111111111111111111")
	nextRun := ports.RunID("run-22222222222222222222222222222222")
	evidence := ports.TeamTaskFacts{Target: target, Product: "product-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Generation: 1, Run: &run, State: "passed"}
	for _, tc := range []struct {
		name          string
		change        func(*ports.TeamTaskFacts)
		withoutSource bool
		factsCode     ports.ErrorCode
		withoutRecord bool
		storedBlocked string
		wantBlocked   string
		wantHidden    bool
		wantCode      ports.ErrorCode
		wantCalls     int
	}{
		{name: "matching product", wantCalls: 1},
		{name: "changed product", change: func(f *ports.TeamTaskFacts) {
			f.Product = "product-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		}, wantBlocked: "product_changed", wantCalls: 1},
		{name: "changed generation", change: func(f *ports.TeamTaskFacts) { f.Generation++ }, wantBlocked: "product_changed", wantCalls: 1},
		{name: "changed run", change: func(f *ports.TeamTaskFacts) { f.Run = &nextRun }, wantBlocked: "product_changed", wantCalls: 1},
		{name: "stopped", change: func(f *ports.TeamTaskFacts) { f.Stopped = true }, wantBlocked: "product_changed", wantCalls: 1},
		{name: "existing blocker", change: func(f *ports.TeamTaskFacts) { f.Stopped = true }, storedBlocked: "repair_pending", wantBlocked: "repair_pending", wantCalls: 1},
		{name: "evidence source unavailable", withoutSource: true, wantBlocked: "task_evidence_unavailable"},
		{name: "source failure", factsCode: ports.ErrNodeUnavailable, wantCode: ports.ErrNodeUnavailable, wantCalls: 1},
		{name: "task permission revoked", factsCode: ports.ErrForbidden, wantHidden: true, wantCalls: 1},
		{name: "no saved evidence", withoutRecord: true, wantHidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			flow := ports.IssueWorkflow{Template: ports.TeamRef{Name: "migration", Revision: 1}, Stage: issue.Stage, Blocked: tc.storedBlocked}
			if !tc.withoutRecord {
				flow.Evidence = &evidence
			}
			projectMust(t, f.app.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
				return tx.PutWorkflow(issue.ID, flow)
			}))
			calls := 0
			f.other.TeamTasks = nil
			if !tc.withoutSource {
				f.other.TeamTasks = historicalTeamFacts{read: func(caller ports.Caller, got ports.TeamTaskTarget) (ports.TeamTaskFacts, error) {
					calls++
					if caller.Principal != operator.Principal || got != target {
						t.Fatalf("TeamFacts called for %s and %+v, want %s and %+v", caller.Principal, got, operator.Principal, target)
					}
					if tc.factsCode != "" {
						return ports.TeamTaskFacts{}, contract.Error(tc.factsCode, nil)
					}
					current := evidence
					if tc.change != nil {
						tc.change(&current)
					}
					return current, nil
				}}
			}
			got, err := f.other.ReadIssueWorkflow(ctx, operator, issue.ID)
			if calls != tc.wantCalls {
				t.Fatalf("TeamFacts calls = %d, want %d", calls, tc.wantCalls)
			}
			if tc.wantCode != "" {
				projectCode(t, err, tc.wantCode)
				return
			}
			projectMust(t, err)
			wantEvidence := flow.Evidence
			if tc.wantHidden {
				wantEvidence = nil
			}
			if got == nil || got.Blocked != tc.wantBlocked || !reflect.DeepEqual(got.Evidence, wantEvidence) {
				t.Fatalf("workflow = %+v, want blocked %q and evidence %+v", got, tc.wantBlocked, wantEvidence)
			}
			projectMust(t, f.app.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
				stored, err := tx.Workflow(issue.ID)
				if err == nil && !reflect.DeepEqual(stored, &flow) {
					t.Fatalf("reading workflow changed the stored record: %+v", stored)
				}
				return err
			}))
		})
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
	owner := f.person(t, "capacity-owner", ports.ProjectAdmin)
	owner.Authority = ports.ClusterAuthority
	boundary := &placementTaskBoundary{}
	app := &application.Projects{Repository: clusterTeamRepository{f.app.Repository}, TeamAuthorization: teamRepoGrant{}, Tasks: boundary}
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
