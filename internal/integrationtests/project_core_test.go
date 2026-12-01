package integrationtests

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type loseProjectSubmissionResponse struct {
	application.NativeProjectTasks
	submits int
}

func (a *loseProjectSubmissionResponse) Submit(ctx context.Context, c ports.Caller, q ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	a.submits++
	receipt, err := a.NativeProjectTasks.Submit(ctx, c, q)
	if err == nil {
		return ports.SubmissionReceipt{}, context.DeadlineExceeded
	}
	return receipt, err
}

func TestProjectCoreNativeSubmissionReconcilesAfterRevocation(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	wt := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = wt
	launches := 0
	f.app.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	must(t, sqlite.MigrateProjects(f.ctx, f.path, "local-projects"))
	store, err := sqlite.OpenProjects(f.ctx, f.path, "local-projects", false)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	var taskGrant atomic.Bool
	taskGrant.Store(true)
	taskAuthority := &loseProjectSubmissionResponse{NativeProjectTasks: application.NativeProjectTasks{
		Authorizer: f.app.Authorization, Backend: f.app,
		Reload: func(ctx context.Context, c ports.Caller) (context.Context, error) {
			p, ok := f.cfg.Principals[c.Principal]
			if !ok || !taskGrant.Load() {
				return nil, contract.Error(ports.ErrForbidden, nil)
			}
			return auth.WithPrincipal(ctx, p), nil
		},
	}}
	projects := &application.Projects{Repository: store, Tasks: taskAuthority}
	op := auth.LocalCaller()
	project, err := projects.DefaultLocalProject(f.ctx, op, []ports.RepoAlias{"demo"})
	must(t, err)
	actor := auth.NetworkCaller(f.cfg.Principals["fixture"], ports.OriginREST, ports.LocalAuthority)
	id := application.ProjectIdentityAdmin{Repository: store}
	must(t, id.PutPrincipal(f.ctx, ports.ProjectPrincipal{ID: actor.Principal, Kind: ports.HumanPrincipal, Active: true}))
	member := ports.ProjectMembership{Project: project.ID, Principal: actor.Principal, Role: ports.ProjectMember, Active: true}
	_, err = projects.SetProjectMember(f.ctx, op, "allow-worker", member)
	must(t, err)
	issue, err := projects.CreateIssue(f.ctx, op, ports.CreateIssue{Key: "create-issue", Project: project.ID, Title: "Migration", Objective: "Change a public interface"})
	must(t, err)
	queue := func(key ports.RequestKey, revision ports.Revision) ports.QueueIssueDispatch {
		return ports.QueueIssueDispatch{IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: key, Expected: revision},
			Repository: "demo", Spec: raw, Purpose: "deliver interface", Share: true}
	}

	denied, err := projects.QueueIssueDispatch(f.ctx, actor, queue("will-be-revoked", 1))
	must(t, err)
	member.Active = false
	_, err = projects.SetProjectMember(f.ctx, op, "revoke-first", member)
	must(t, err)
	got, err := projects.DispatchProjectIntent(f.ctx, denied.ID)
	must(t, err)
	if got.State != ports.DispatchDenied || taskAuthority.submits != 0 {
		t.Fatalf("revoked pending effect crossed task boundary: %+v calls=%d", got, taskAuthority.submits)
	}
	_, err = projects.IssueDispatch(f.ctx, actor, issue.ID, denied.ID)
	requireCode(t, err, ports.ErrNotFound)

	member.Active = true
	_, err = projects.SetProjectMember(f.ctx, op, "restore", member)
	must(t, err)
	q := queue("submit-with-loss", 2)
	queued, err := projects.QueueIssueDispatch(f.ctx, actor, q)
	must(t, err)
	again, err := projects.QueueIssueDispatch(f.ctx, actor, q)
	must(t, err)
	if queued != again {
		t.Fatalf("queue replay wrote a different receipt: %+v / %+v", queued, again)
	}
	got, err = projects.DispatchProjectIntent(f.ctx, queued.ID)
	must(t, err)
	if got.State != ports.DispatchUnknown || got.Root != "" || taskAuthority.submits != 1 {
		t.Fatalf("lost reply not retained as uncertain: %+v calls=%d", got, taskAuthority.submits)
	}
	// Turn the persisted backoff deadline into a past deadline. The
	// subsequent recovery uses a newly opened collaboration connection.
	must(t, store.DispatchWrite(f.ctx, func(tx ports.ProjectWriteTx) error {
		d, e := tx.Dispatch(queued.ID)
		if e != nil {
			return e
		}
		d.LeaseUntil = time.Now().Add(-time.Second)
		return tx.UpdateDispatch(d, d.Attempt)
	}))
	member.Active = false
	_, err = projects.SetProjectMember(f.ctx, op, "revoke-second", member)
	must(t, err)
	taskGrant.Store(false)
	reopened, err := sqlite.OpenProjects(f.ctx, f.path, "local-projects", false)
	must(t, err)
	t.Cleanup(func() { must(t, reopened.Close()) })
	recovery := &application.Projects{Repository: reopened, Tasks: taskAuthority}

	ready, err := recovery.ReadyProjectDispatches(f.ctx, 10)
	must(t, err)
	if len(ready) != 1 || ready[0] != queued.ID {
		t.Fatalf("outbox did not resume the exact intent: %v", ready)
	}
	got, err = recovery.DispatchProjectIntent(f.ctx, queued.ID)
	must(t, err)
	if got.State != ports.DispatchAccepted || got.Root == "" || taskAuthority.submits != 1 || wt.creates != 1 || launches != 1 {
		t.Fatalf("recovery duplicated a native effect or lost the receipt: %+v submits=%d worktrees=%d launches=%d", got, taskAuthority.submits, wt.creates, launches)
	}
	links, err := recovery.IssueTaskLinks(f.ctx, op, issue.ID)
	must(t, err)
	if len(links) != 1 || links[0].Root != got.Root || !links[0].Primary || links[0].Shared {
		t.Fatalf("recovery failed to link an authoritative root under current grants: %+v", links)
	}
	rows, err := f.store.Tasks(f.ctx, nil)
	must(t, err)
	if len(rows) != 1 || rows[0].Summary.Task.ID != got.Root {
		t.Fatalf("native authority disagrees with the linked root: %+v", rows)
	}
	timeline, err := recovery.IssueTimeline(f.ctx, op, issue.ID, "", 50)
	must(t, err)
	if len(timeline.Items) != 5 || timeline.Items[4].Kind != "issue.dispatch_accepted" ||
		timeline.Items[4].Revision != 4 || !slices.Equal(timeline.Items[4].Fields, []string{"task_links"}) {
		t.Fatalf("missing durable acceptance event: %+v", timeline)
	}
	_, err = recovery.AssignIssue(f.ctx, op, ports.IssueMutation{Issue: issue.ID, Key: "stale-assignment", Expected: 3}, "", "Review the delivery")
	var conflict *ports.IssueConflict
	if !errors.As(err, &conflict) || conflict.Current.Revision != 4 || !slices.Equal(conflict.Fields, []string{"task_links"}) {
		t.Fatalf("reconciled link must participate in issue CAS: %v", err)
	}
}

func TestProjectCoreParentAdmissionAndExactMemberBinding(t *testing.T) {
	f := newLocal(t)
	codec, raw := configureAdmission(t, f)
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	parents, err := sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, parents.Close()) })
	trust := host.LocalTrust{Rows: f.store, Parents: parents, Repos: map[ports.RepoAlias]ports.Repository{"demo": f.repo}}
	f.app.Authorization = trust
	f.app.Parent = &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: parents, Auth: trust}}
	input := decode[map[string]json.RawMessage](t, raw)
	delete(input, "worktree")
	input["max_parallel"] = json.RawMessage("2")
	worker := input["worker_contract"]
	input["children"], err = json.Marshal([]any{
		map[string]any{"child_key": "api", "depends_on": []string{}, "worker_contract": worker},
		map[string]any{"child_key": "consumer-a", "depends_on": []string{"api"}, "worker_contract": worker},
		map[string]any{"child_key": "consumer-b", "depends_on": []string{"api"}, "worker_contract": worker},
	})
	must(t, err)
	spec, err := json.Marshal(input)
	must(t, err)
	must(t, sqlite.MigrateProjects(f.ctx, f.path, "parent-project"))
	store, err := sqlite.OpenProjects(f.ctx, f.path, "parent-project", false)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	tasks := application.NativeProjectTasks{Authorizer: trust, Backend: f.app}
	app := &application.Projects{Repository: store, Tasks: tasks}
	op := auth.LocalCaller()
	project, err := app.DefaultLocalProject(f.ctx, op, []ports.RepoAlias{"demo"})
	must(t, err)
	issue, err := app.CreateIssue(f.ctx, op, ports.CreateIssue{Project: project.ID, Key: "parent-issue", Title: "Migrate API", Objective: "Deliver two callers"})
	must(t, err)
	dispatch, err := app.QueueIssueDispatch(f.ctx, op, ports.QueueIssueDispatch{
		IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: "parent-native-submit", Expected: 1},
		Repository:    "demo", Spec: spec, Purpose: "DAG delivery",
	})
	must(t, err)
	result, err := app.DispatchProjectIntent(f.ctx, dispatch.ID)
	must(t, err)
	if result.State != ports.DispatchAccepted {
		t.Fatalf("parent admission did not reach authority: %+v", result)
	}
	dag, err := parents.Parent(f.ctx, result.Root)
	must(t, err)
	if len(dag.Children) != 3 || dag.Final.Task.Kind != ports.FinalTask {
		t.Fatalf("native topology changed: %+v", dag)
	}
	var intent ports.ProjectDispatchIntent
	must(t, store.Read(f.ctx, func(tx ports.ProjectReadTx) error {
		intent, err = tx.Dispatch(dispatch.ID)
		return err
	}))
	root, err := tasks.Lookup(f.ctx, op, intent.Request)
	must(t, err)
	if root == nil || root.ID != result.Root || root.Kind != ports.ParentTask {
		t.Fatalf("parent journal did not reconcile the same root: %+v", root)
	}
	replayed, err := tasks.Submit(f.ctx, op, intent.Request)
	must(t, err)
	if replayed.Task.ID != root.ID {
		t.Fatalf("parent replay created a different root: %+v", replayed)
	}
	stale := intent.Request
	if stale.ExpectedRepository == nil {
		t.Fatal("project dispatch did not retain its repository binding")
	}
	repo := *stale.ExpectedRepository
	repo.Key += "-stale"
	stale.ExpectedRepository = &repo
	_, err = tasks.Submit(f.ctx, op, stale)
	requireCode(t, err, ports.ErrBindingChanged)
	for _, member := range append(dag.Children, dag.Final) {
		must(t, app.AuthorizeIssueTask(f.ctx, op, issue.ID, ports.TaskTarget{TaskID: dag.Task.ID, ChildTaskID: &member.Task.ID}, ports.OpEvidence))
	}
	_, err = app.LinkIssueTask(f.ctx, op, ports.LinkIssueTask{
		IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: "invalid-child-root", Expected: 3},
		Root:          dag.Children[0].Task.ID, Primary: true, Purpose: "Invalid primary",
	})
	requireCode(t, err, ports.ErrNotFound)
	links, err := app.IssueTaskLinks(f.ctx, op, issue.ID)
	must(t, err)
	if len(links) != 1 || links[0].Root != dag.Task.ID {
		t.Fatalf("expected a single root link: %+v", links)
	}
}
