package integrationtests

import (
	"context"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestCollaborationDeliveryTriggerRepositoryGrantsOnRESTAndMCP(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	f.handler = (&rest.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.Operations(false), MCPPath: "/mcp"}).NewHandler()
	i, _ := deliveryStandalone(t, f, "blocked")
	path := "/api/v1/projects/" + string(f.project.ID) + "/trigger-rules"
	actor := f.cfg.Principals["fixture"]
	caller := auth.NetworkCaller(actor, ports.OriginREST, ports.LocalAuthority)
	rule := ports.TriggerRule{Project: f.project.ID, ID: "scheduled-reminder", Version: 1, Repository: "demo",
		Action: "remind", State: "active", Source: "schedule", Issue: i.ID, TimeZone: "America/Los_Angeles", WindowSeconds: 900}
	receipt := ports.TriggerReceipt{ID: "historical-scheduled-reminder", Project: rule.Project, Rule: rule.ID, Version: 1,
		Issue: i.ID, State: "pending", At: time.Now()}
	must(t, f.projects.Repository.Write(f.ctx, func(tx ports.ProjectWriteTx) error {
		if err := tx.InsertTriggerVersion(ports.TriggerVersion{Rule: rule, Caller: caller}); err != nil {
			return err
		}
		return tx.InsertTriggerRecord(ports.TriggerRecord{Receipt: receipt})
	}))
	rulePath := path + "/" + rule.ID
	requireReply(t, f.call(t, "GET", rulePath, "", nil), ports.ErrForbidden)
	f.projects.TriggerGrantCurrent = host.ProjectTriggerGrant(f.cfg)
	seen := deliveryMCP(t, f.localFixture, f.handler, "trigger_rule_get", map[string]any{"project_id": f.project.ID, "rule_id": rule.ID})
	requireReply(t, seen, "")
	if got := decode[ports.TriggerRule](t, seen.Data); got.Version != rule.Version || got.TimeZone != rule.TimeZone {
		t.Fatalf("historical rule: %+v", got)
	}
	listed := f.call(t, "GET", path, "", nil)
	requireReply(t, listed, "")
	if items := decode[ports.ProjectPage[ports.TriggerRule]](t, listed.Data).Items; len(items) != 1 || items[0].ID != rule.ID {
		t.Fatalf("authorized rule list: %+v", items)
	}
	seen = f.call(t, "GET", rulePath+"/deliveries", "", nil)
	requireReply(t, seen, "")
	if items := decode[[]ports.TriggerReceipt](t, seen.Data); len(items) != 1 || items[0].ID != receipt.ID {
		t.Fatalf("authorized receipt list: %+v", items)
	}
	revoked := actor
	revoked.Repos = nil
	f.cfg.Principals[actor.Name] = revoked
	requireReply(t, f.call(t, "GET", rulePath, "", nil), ports.ErrForbidden)
	listed = f.call(t, "GET", path, "", nil)
	requireReply(t, listed, "")
	if len(decode[ports.ProjectPage[ports.TriggerRule]](t, listed.Data).Items) != 0 {
		t.Fatal("rule list disclosed a repository after revocation")
	}
	seen = f.call(t, "GET", rulePath+"/deliveries", "", nil)
	requireReply(t, seen, "")
	if len(decode[[]ports.TriggerReceipt](t, seen.Data)) != 0 {
		t.Fatal("receipt list disclosed a repository after revocation")
	}
	f.cfg.Principals[actor.Name] = actor
	out := f.call(t, "POST", rulePath+"/deliveries/"+string(receipt.ID)+"/reconcile", "reconcile-reminder", nil)
	requireReply(t, out, "")
	if got := decode[ports.TriggerReceipt](t, out.Data); got.State != "skipped" || got.Reason != "external_handoff" {
		t.Fatalf("historical scheduled delivery: %+v", got)
	}
}

func TestCollaborationDeliveryAutomaticResumeReconcilesNativeReceiptAfterRestart(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	issue, row := deliveryStandalone(t, f, "blocked")
	f.app.Worktrees = repairWorktree{}
	launches := 0
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	native := application.NativeProjectTasks{Backend: f.app, Authorizer: f.app.Authorization, Queries: f.queries, Commands: f.app,
		Reload: host.ReloadProjectCaller(f.cfg)}
	actor := auth.NetworkCaller(f.cfg.Principals["fixture"], ports.OriginREST, ports.LocalAuthority)
	rule := ports.TriggerRule{Project: issue.Project, ID: "auto-resume", Version: 1, Repository: "demo", Action: "resume",
		State: "active", Source: "manual", Issue: issue.ID, Root: row.Summary.Task.ID}
	id := ports.RequestKey("retained-resume")
	expected := ports.ResumeBinding{Run: pointer(runOne), Epoch: row.Summary.Task.ControlEpoch, Generation: row.Summary.Task.Generation}
	receipt := ports.TriggerReceipt{ID: id, Project: rule.Project, Rule: rule.ID, Version: 1, Issue: issue.ID, State: "unknown", At: time.Now()}
	must(t, f.projects.Repository.Write(f.ctx, func(tx ports.ProjectWriteTx) error {
		if err := tx.InsertTriggerVersion(ports.TriggerVersion{Rule: rule, Caller: actor}); err != nil {
			return err
		}
		return tx.InsertTriggerRecord(ports.TriggerRecord{Receipt: receipt, Issued: true, Resume: &expected})
	}))
	_, err := native.TriggerResume(f.ctx, actor, ports.ResumeRequest{Automatic: true, Expected: &expected,
		Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: rule.Root}, Key: &id}})
	must(t, err)
	repo, err := sqlite.OpenProjects(f.ctx, f.path, "local", false)
	must(t, err)
	defer repo.Close()
	must(t, sqlite.DrainProjects(f.ctx, f.path, "local"))
	f.projects.Repository, f.projects.Tasks = repo, native
	f.projects.TriggerGrantCurrent = func(c ports.Caller, alias ports.RepoAlias, scope ports.Scope) bool {
		return c == auth.LocalCaller() && alias == "demo" && scope == ports.ScopeControl
	}
	for range 2 {
		got, err := f.projects.ReconcileTrigger(f.ctx, auth.LocalCaller(), f.project.ID, rule.ID, id)
		must(t, err)
		if got.State != "accepted" || got.Root != rule.Root {
			t.Fatalf("native result did not reconcile: %+v", got)
		}
	}
	if launches != 1 {
		t.Fatalf("resume launched %d times, want 1", launches)
	}
	must(t, sqlite.DowngradeProjects(f.ctx, f.path, "local", false))
}

func TestTriggerVCSNativeResumeCannotClearStop(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	f.claim(t, taskOne, runOne)
	_, err := f.store.RequestStop(f.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: pointer(runOne), RequireExpectedRun: true})
	must(t, err)
	key := ports.RequestKey("automatic-stop")
	_, err = f.app.Resume(f.ctx, auth.LocalCaller(), ports.ResumeRequest{
		Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}, Key: &key}, Automatic: true})
	requireCode(t, err, ports.ErrStopped)
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	active, err := f.store.ActiveRunID(f.ctx, taskOne)
	must(t, err)
	if !row.Stop || active == nil || *active != runOne {
		t.Fatalf("automatic resume changed the task's STOP or run: %+v / %v", row, active)
	}
}
