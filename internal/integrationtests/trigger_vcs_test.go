package integrationtests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestCollaborationDeliveryTriggerRepositoryGrantsOnRESTAndMCP(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	f.gw.Backend.Automation = true
	f.gw.Backend.Projects.LegacyBusiness = true
	f.handler = (&rest.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.Operations(true), MCPPath: "/mcp"}).NewHandler()
	i, _ := deliveryStandalone(t, f, "blocked")
	path := "/api/v1/projects/" + string(f.project.ID) + "/trigger-rules"
	rule := ports.TriggerRule{ID: "manual-reminder", Repository: "demo", Action: "remind", State: "active", Source: "manual", Issue: i.ID}
	put := func(key string, version int64) envelope.Result {
		return f.call(t, "POST", path, key, map[string]any{"expected_version": version, "rule": rule})
	}
	mcp := func(op string, args map[string]any) envelope.Result {
		args["project_id"] = f.project.ID
		return deliveryMCP(t, f.localFixture, f.handler, op, args)
	}
	requireReply(t, put("missing-grant-dependency", 0), ports.ErrForbidden)
	f.projects.TriggerGrantCurrent = host.ProjectTriggerGrant(f.cfg)
	requireReply(t, put("publish-authorized", 0), "")
	requireReply(t, mcp("trigger_rule_put", map[string]any{"request_id": "mcp-publish", "expected_version": 1, "rule": rule}), "")
	requireReply(t, mcp("trigger_rule_get", map[string]any{"rule_id": rule.ID}), "")
	fireBody := map[string]any{"delivery": map[string]string{"source": "manual"}}
	requireReply(t, f.call(t, "POST", path+"/"+rule.ID+"/deliveries", "manual-fire", fireBody), "")
	actor := f.cfg.Principals["fixture"]
	revoked := actor
	revoked.Repos = nil
	f.cfg.Principals[actor.Name] = revoked
	requireReply(t, put("publish-authorized", 0), ports.ErrForbidden)
	requireReply(t, mcp("trigger_rule_put", map[string]any{"request_id": "mcp-publish", "expected_version": 1, "rule": rule}), ports.ErrForbidden)
	requireReply(t, mcp("trigger_rule_get", map[string]any{"rule_id": rule.ID}), ports.ErrForbidden)
	requireReply(t, f.call(t, "POST", path+"/"+rule.ID+"/deliveries", "manual-fire", fireBody), ports.ErrForbidden)
	listed := f.call(t, "GET", path, "", nil)
	requireReply(t, listed, "")
	if len(decode[ports.ProjectPage[ports.TriggerRule]](t, listed.Data).Items) != 0 {
		t.Fatal("rule list disclosed a repository after revocation")
	}
	must(t, f.projects.AdvanceTriggers(f.ctx))
	f.cfg.Principals[actor.Name] = actor
	seen := f.call(t, "GET", path+"/"+rule.ID+"/deliveries", "", nil)
	requireReply(t, seen, "")
	if got := decode[[]ports.TriggerReceipt](t, seen.Data); len(got) != 1 || got[0].Reason != "authorization_revoked" {
		t.Fatalf("revoked queued delivery: %+v", got)
	}
}

type lostTriggerResumeResponse struct {
	application.NativeProjectTasks
	issued int
}

func (a *lostTriggerResumeResponse) TriggerResume(ctx context.Context, c ports.Caller, q ports.ResumeRequest) (ports.ControlReceipt, error) {
	a.issued++
	_, err := a.NativeProjectTasks.TriggerResume(ctx, c, q)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	return ports.ControlReceipt{}, context.DeadlineExceeded
}

func TestCollaborationDeliveryAutomaticResumeReconcilesNativeReceiptAfterRestart(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	f.gw.Backend.Automation, f.projects.LegacyBusiness = true, true
	f.handler = (&rest.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.Operations(true), MCPPath: "/mcp"}).NewHandler()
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
	loss := &lostTriggerResumeResponse{NativeProjectTasks: native}
	f.projects.Tasks, f.projects.TriggerGrantCurrent = loss, host.ProjectTriggerGrant(f.cfg)
	path := "/api/v1/projects/" + string(f.project.ID) + "/trigger-rules"
	rule := ports.TriggerRule{ID: "auto-resume", Repository: "demo", Action: "resume", State: "active", Source: "manual", Issue: issue.ID, Root: row.Summary.Task.ID}
	requireReply(t, f.call(t, "POST", path, "publish-resume", map[string]any{"rule": rule}), "")
	fired := f.call(t, "POST", path+"/"+rule.ID+"/deliveries", "fire-resume", map[string]any{"delivery": map[string]string{"source": "manual"}})
	requireReply(t, fired, "")
	id := decode[ports.TriggerReceipt](t, fired.Data).ID
	must(t, f.projects.AdvanceTriggers(f.ctx))
	repo, err := sqlite.OpenProjects(f.ctx, f.path, "local", false)
	must(t, err)
	defer repo.Close()
	must(t, repo.DispatchWrite(f.ctx, func(tx ports.ProjectWriteTx) error {
		r, err := tx.TriggerRecord(id)
		if err != nil {
			return err
		}
		if !r.Issued || r.Resume == nil || r.Resume.Run == nil || *r.Resume.Run != runOne || r.Receipt.State != "unknown" {
			t.Fatalf("resume intent was not frozen before response loss: %+v", r)
		}
		r.LeaseUntil = time.Now().Add(-time.Second)
		return tx.UpdateTriggerRecord(r)
	}))
	must(t, sqlite.DrainProjects(f.ctx, f.path, "local"))
	f.projects.Repository, f.projects.Tasks = repo, native
	f.gw.Backend.Automation, f.projects.LegacyBusiness = false, false
	f.projects.TriggerGrantCurrent = func(c ports.Caller, alias ports.RepoAlias, scope ports.Scope) bool {
		return c == auth.LocalCaller() && alias == "demo" && scope == ports.ScopeControl
	}
	_, err = f.projects.ReconcileTrigger(f.ctx, auth.LocalCaller(), f.project.ID, rule.ID, id)
	must(t, err)
	must(t, repo.Read(f.ctx, func(tx ports.ProjectReadTx) error {
		r, err := tx.TriggerRecord(id)
		if err == nil && (r.Receipt.State != "accepted" || r.Receipt.Root != taskOne) {
			t.Fatalf("native result did not reconcile: %+v", r)
		}
		return err
	}))
	if loss.issued != 1 || launches != 1 {
		t.Fatalf("resume was not exactly once: calls=%d launches=%d", loss.issued, launches)
	}
	must(t, sqlite.DowngradeProjects(f.ctx, f.path, "local", false))
}

func TestTriggerVCSNativeScheduleAndRevocation(t *testing.T) {
	f := newLocal(t)
	f.cfg.Repositories = map[ports.RepoAlias]ports.Repository{"demo": f.repo}
	_, raw := configureAdmission(t, f)
	wt := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = wt
	launches := 0
	f.app.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	must(t, sqlite.MigrateProjects(f.ctx, f.path, "triggers"))
	open := func() *sqlite.ProjectStore {
		repo, err := sqlite.OpenProjects(f.ctx, f.path, "triggers", false)
		must(t, err)
		t.Cleanup(func() { must(t, repo.Close()) })
		return repo
	}
	repo := open()
	taskAuthority := &loseProjectSubmissionResponse{NativeProjectTasks: application.NativeProjectTasks{
		Backend: f.app, Authorizer: f.app.Authorization, Queries: f.queries, Commands: f.app,
		Reload: func(ctx context.Context, c ports.Caller) (context.Context, error) {
			p, ok := f.cfg.Principals[c.Principal]
			if !ok {
				return nil, contract.Error(ports.ErrForbidden, nil)
			}
			return auth.WithPrincipal(ctx, p), nil
		},
	}}
	op := auth.LocalCaller()
	executor := f.cfg.Principals["fixture"]
	actor := auth.NetworkCaller(executor, ports.OriginREST, ports.LocalAuthority)
	app := &application.Projects{
		LegacyBusiness: true, Repository: repo, Tasks: taskAuthority, TriggerGrantCurrent: host.ProjectTriggerGrant(f.cfg),
	}
	f.gw.Backend.Projects, f.gw.Backend.Automation = app, true
	p, err := app.DefaultLocalProject(f.ctx, op, []ports.RepoAlias{"demo"})
	must(t, err)
	must(t, (application.ProjectIdentityAdmin{Repository: repo}).PutPrincipal(f.ctx, ports.ProjectPrincipal{ID: actor.Principal, Kind: ports.ServicePrincipal, Active: true}))
	member := ports.ProjectMembership{Project: p.ID, Principal: actor.Principal, Role: ports.ProjectMember, Active: true}
	_, err = app.SetProjectMember(f.ctx, op, "grant", member)
	must(t, err)

	now := time.Now().UTC().Truncate(time.Second)
	q := application.TriggerAdminRequest{Key: "schedule-rule", RunAs: actor.Principal, Rule: ports.TriggerRule{
		Project: p.ID, ID: "daily", Source: "schedule", State: "active", Repository: "demo", Action: "create",
		Template: raw, Title: "Daily task", Objective: "Reconcile records", TimeZone: "America/Los_Angeles", WindowSeconds: 900,
		ExpiresAt: now.Add(time.Hour),
	}}
	_, err = app.PutTriggerRule(f.ctx, op, q, "")
	requireCode(t, err, ports.ErrForbidden)
	app.TriggerDelegationCurrent = func(publisher, delegate ports.Caller, repo ports.RepoAlias, action string) bool {
		return publisher == op && delegate == actor && repo == "demo" && action == "create"
	}
	delete(f.cfg.Repositories, "demo")
	_, err = app.PutTriggerRule(f.ctx, op, q, "")
	requireCode(t, err, ports.ErrForbidden)
	f.cfg.Repositories["demo"] = f.repo
	revoked := executor
	revoked.Repos = nil
	f.cfg.Principals[actor.Principal] = revoked
	_, err = app.PutTriggerRule(f.ctx, op, q, "")
	requireCode(t, err, ports.ErrForbidden)
	f.cfg.Principals[actor.Principal] = executor
	rule, err := app.PutTriggerRule(f.ctx, op, q, "")
	must(t, err)
	if rule.Version != 1 || !contract.ValidSHA(rule.TemplateSHA) {
		t.Fatalf("template was not frozen: %+v", rule)
	}
	ruleReplay, err := app.PutTriggerRule(f.ctx, op, q, "")
	must(t, err)
	if ruleReplay.TemplateSHA != rule.TemplateSHA || ruleReplay.Version != rule.Version {
		t.Fatal("rule update was not idempotent")
	}
	h := (&rest.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.Operations(true)}).NewHandler()
	path := "/api/v1/projects/" + string(p.ID) + "/trigger-rules/daily/deliveries"
	fire := func(at time.Time) ports.TriggerReceipt {
		body, err := json.Marshal(map[string]any{"delivery": ports.TriggerDelivery{Source: "schedule", Version: 1, Occurrence: at}})
		must(t, err)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request(f.ctx, http.MethodPost, path, string(body), ""))
		if response.Code != 202 {
			t.Fatalf("schedule HTTP %d %s", response.Code, response.Body.String())
		}
		return decode[struct{ Data ports.TriggerReceipt }](t, response.Body.Bytes()).Data
	}
	expired := fire(now.Add(-time.Hour))
	if expired.State != "skipped" || expired.Reason != "outside_window" {
		t.Fatalf("expired occurrence was not skipped: %+v", expired)
	}
	pausedDelivery := fire(now.Add(-time.Second))
	frozen, err := app.PutTriggerRule(f.ctx, op, application.TriggerAdminRequest{Key: "pause", Expected: 1,
		Rule: ports.TriggerRule{Project: p.ID, ID: "daily", State: "paused"}}, "")
	must(t, err)
	must(t, app.AdvanceTriggers(f.ctx))
	pausedDelivery = fire(pausedDelivery.Delivery.Occurrence)
	if pausedDelivery.State != "skipped" || pausedDelivery.Reason != "paused" || frozen.Version != 2 || launches != 0 {
		t.Fatalf("pause crossed the native boundary: %+v", pausedDelivery)
	}
	q.Key, q.Expected = "reopen", 2
	next, err := app.PutTriggerRule(f.ctx, op, q, "")
	must(t, err)
	d := ports.TriggerDelivery{Source: "schedule", Version: next.Version, Occurrence: now}
	var first atomic.Pointer[ports.TriggerReceipt]
	var wg sync.WaitGroup
	other := &application.Projects{
		LegacyBusiness: true, Repository: open(), Tasks: taskAuthority,
		TriggerGrantCurrent: app.TriggerGrantCurrent, TriggerDelegationCurrent: app.TriggerDelegationCurrent,
	}
	for _, client := range []*application.Projects{app, other, app, other} {
		wg.Go(func() {
			r, err := client.FireTrigger(f.ctx, actor, p.ID, "daily", d)
			if err != nil {
				t.Error(err)
				return
			}
			first.CompareAndSwap(nil, &r)
			if r.ID != first.Load().ID || r.Issue != first.Load().Issue || r.Dispatch != first.Load().Dispatch {
				t.Errorf("concurrent replay created multiple intents: %+v / %+v", r, first.Load())
			}
		})
	}
	wg.Wait()
	if first.Load() == nil {
		t.Fatal("no concurrent receipt")
	}
	r := *first.Load()
	must(t, app.AdvanceTriggers(f.ctx))
	retained, err := app.TriggerReceipts(f.ctx, op, p.ID, "daily")
	must(t, err)
	if retained[0].State != "unknown" || launches != 1 || wt.creates != 1 {
		t.Fatalf("submission response loss was not durably recorded: %+v launches=%d", retained, launches)
	}
	must(t, repo.DispatchWrite(f.ctx, func(tx ports.ProjectWriteTx) error {
		delivery, err := tx.TriggerRecord(r.ID)
		if err != nil {
			return err
		}
		delivery.LeaseUntil = time.Now().Add(-time.Second)
		if err := tx.UpdateTriggerRecord(delivery); err != nil {
			return err
		}
		dispatch, err := tx.Dispatch(r.Dispatch)
		if err != nil {
			return err
		}
		dispatch.LeaseUntil = delivery.LeaseUntil
		return tx.UpdateDispatch(dispatch, dispatch.Attempt)
	}))
	member.Active = false
	_, err = app.SetProjectMember(f.ctx, op, "revoke", member)
	must(t, err)
	must(t, other.AdvanceTriggers(f.ctx))
	records, err := other.TriggerReceipts(f.ctx, op, p.ID, "daily")
	must(t, err)
	if records[0].State != "accepted" || records[0].Root == "" || launches != 1 || taskAuthority.submits != 1 {
		t.Fatalf("reconciliation after revocation: %+v, submissions=%d", records, taskAuthority.submits)
	}
	_, err = other.FireTrigger(f.ctx, actor, p.ID, "daily", d)
	requireCode(t, err, ports.ErrNotFound)
	if !filepath.IsAbs(f.path) {
		t.Fatal("fixture did not use a task directory")
	}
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
