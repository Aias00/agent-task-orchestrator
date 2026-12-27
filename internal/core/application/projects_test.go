package application_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func projectMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func projectCode(t *testing.T, err error, code ports.ErrorCode) {
	t.Helper()
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

var operator = ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}

type projectFixture struct {
	path  string
	app   *application.Projects
	admin application.ProjectIdentityAdmin
	main  ports.Project
	other *application.Projects
}

func projectSetup(t *testing.T) projectFixture {
	t.Helper()
	ctx, root := t.Context(), t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	path := filepath.Join(root, "tasks.db")
	_, err := sqlite.OpenProjects(ctx, path, "fixture", false)
	projectCode(t, err, ports.ErrNotFound)
	projectMust(t, sqlite.MigrateProjects(ctx, path, "fixture"))
	first, err := sqlite.OpenProjects(ctx, path, "fixture", false)
	projectMust(t, err)
	t.Cleanup(func() { projectMust(t, first.Close()) })
	second, err := sqlite.OpenProjects(ctx, path, "fixture", false)
	projectMust(t, err)
	t.Cleanup(func() { projectMust(t, second.Close()) })

	app := &application.Projects{Repository: first}
	p, err := app.DefaultLocalProject(ctx, operator, []ports.RepoAlias{"demo"})
	projectMust(t, err)
	again, err := app.DefaultLocalProject(ctx, operator, []ports.RepoAlias{"another"})
	projectMust(t, err)
	if !reflect.DeepEqual(p, again) {
		t.Fatalf("default project changed: %+v -> %+v", p, again)
	}
	return projectFixture{path, app, application.ProjectIdentityAdmin{Repository: first}, p, &application.Projects{Repository: second}}
}

func (f projectFixture) person(t *testing.T, name ports.PrincipalID, role ports.ProjectRole) ports.Caller {
	t.Helper()
	ctx := t.Context()
	projectMust(t, f.admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: name, Kind: ports.HumanPrincipal, Active: true}))
	id := ports.VerifiedIdentity{Issuer: "https://login.fixture.invalid", Subject: string(name)}
	projectMust(t, f.admin.Bind(ctx, id, name, true))
	person, err := f.app.ResolvePrincipal(ctx, id, ports.OriginREST)
	projectMust(t, err)
	if role != "" {
		f.member(t, ports.RequestKey("add-"+name), name, role, true)
	}
	return person
}

func (f projectFixture) member(t *testing.T, key ports.RequestKey, name ports.PrincipalID, role ports.ProjectRole, active bool) {
	t.Helper()
	_, err := f.app.SetProjectMember(t.Context(), operator, key, ports.ProjectMembership{Project: f.main.ID, Principal: name, Role: role, Active: active})
	projectMust(t, err)
}

func (f projectFixture) issue(t *testing.T, key ports.RequestKey, title string) ports.Issue {
	t.Helper()
	i, err := f.app.CreateIssue(t.Context(), operator, ports.CreateIssue{Key: key, Project: f.main.ID, Title: title, Objective: "Migrate the interface"})
	projectMust(t, err)
	return i
}

func TestProjectCoreIdentityACLAndDurableCursor(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	guest, outsider := f.person(t, "guest", ports.ProjectGuest), f.person(t, "outsider", "")
	member := f.person(t, "member", ports.ProjectMember)
	id := ports.VerifiedIdentity{Issuer: "https://login.fixture.invalid", Subject: "guest"}
	projectCode(t, f.admin.Bind(ctx, id, outsider.Principal, true), ports.ErrBindingChanged)
	projectMust(t, f.admin.Bind(ctx, id, guest.Principal, false))
	_, err := f.app.ResolvePrincipal(ctx, id, ports.OriginREST)
	projectCode(t, err, ports.ErrAuthRequired)
	projectMust(t, f.admin.Bind(ctx, id, guest.Principal, true))

	w, err := f.app.CreateWorkspace(ctx, outsider, "other-workspace", "Other company")
	projectMust(t, err)
	p, err := f.app.CreateProject(ctx, outsider, "other-project", w.ID, "Unrelated", []ports.RepoAlias{"demo"})
	projectMust(t, err)
	_, err = f.app.CreateIssue(ctx, outsider, ports.CreateIssue{Key: "unrelated", Project: p.ID, Title: "100% migration", Objective: "Unrelated"})
	projectMust(t, err)
	first := f.issue(t, "first-issue", "100% migration")
	second := f.issue(t, "second-issue", "Private 100% plan")
	before, err := f.app.FindIssues(ctx, guest, ports.FindIssues{Search: "100%"})
	projectMust(t, err)
	if len(before.Items) != 0 {
		t.Fatalf("guest searched unshared issues: %+v", before)
	}
	shared, err := f.app.ShareIssue(ctx, operator, ports.IssueMutation{Issue: first.ID, Key: "share", Expected: 1}, guest.Principal, true)
	projectMust(t, err)
	page, err := f.app.FindIssues(ctx, guest, ports.FindIssues{Search: "100%", Cursor: before.NextCursor})
	projectMust(t, err)
	if len(page.Items) != 1 || page.Items[0].ID != first.ID {
		t.Fatalf("guest search escaped exact issue grant: %+v", page)
	}
	list, err := f.app.Projects(ctx, guest, "")
	projectMust(t, err)
	if len(list) != 1 || list[0].ID != f.main.ID || len(list[0].Repositories) != 0 {
		t.Fatalf("guest project discovery: %+v", list)
	}
	_, err = f.app.ProjectMembers(ctx, guest, f.main.ID)
	projectCode(t, err, ports.ErrNotFound)
	_, err = f.app.AuthorizeIssue(ctx, guest, second.ID, ports.IssueRead)
	projectCode(t, err, ports.ErrNotFound)
	_, err = f.app.AuthorizeIssue(ctx, guest, first.ID, ports.IssueWrite)
	projectCode(t, err, ports.ErrForbidden)
	_, err = f.app.AuthorizeIssue(ctx, outsider, first.ID, ports.IssueRead)
	projectCode(t, err, ports.ErrNotFound)

	filter := ports.FindIssues{Project: f.main.ID, Search: "100%", Limit: 1}
	one, err := f.app.FindIssues(ctx, member, filter)
	projectMust(t, err)
	if !one.HasMore || len(one.Items) != 1 || one.Items[0].ID != first.ID {
		t.Fatalf("first page %+v", one)
	}
	filter.Cursor = one.NextCursor
	_, err = f.app.FindIssues(ctx, guest, filter)
	projectCode(t, err, ports.ErrUsage)
	two, err := f.other.FindIssues(ctx, member, filter)
	projectMust(t, err)
	if two.HasMore || len(two.Items) != 1 || two.Items[0].ID != second.ID {
		t.Fatalf("reopened page %+v", two)
	}

	events, err := f.app.IssueTimeline(ctx, guest, first.ID, "", 1)
	projectMust(t, err)
	if !events.HasMore || len(events.Items) != 1 || events.Items[0].Kind != "issue.created" {
		t.Fatalf("unexpected timeline: %+v", events)
	}
	assigned, err := f.app.AssignIssue(ctx, member, ports.IssueMutation{Issue: first.ID, Key: "assignment", Expected: shared.Revision}, member.Principal, "Own the migration")
	projectMust(t, err)
	later, err := f.other.IssueTimeline(ctx, guest, first.ID, events.NextCursor, 20)
	projectMust(t, err)
	if later.HasMore || len(later.Items) != 2 || later.Items[1].To != member.Principal || later.Items[1].Revision != assigned.Revision {
		t.Fatalf("durable timeline: %+v", later)
	}
	f.member(t, "remove-guest", guest.Principal, ports.ProjectGuest, false)
	_, err = f.other.IssueTimeline(ctx, guest, first.ID, later.NextCursor, 20)
	projectCode(t, err, ports.ErrNotFound)
	f.member(t, "readd-guest", guest.Principal, ports.ProjectGuest, true)
	_, err = f.app.AuthorizeIssue(ctx, guest, first.ID, ports.IssueRead)
	projectCode(t, err, ports.ErrNotFound)
}

func TestProjectCoreAssignmentCASAndReadOnlyDowngrade(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	member := f.person(t, "engineer", ports.ProjectMember)
	i := f.issue(t, "cas", "Migration")
	type result struct {
		issue ports.Issue
		err   error
		key   ports.RequestKey
	}
	out := make(chan result, 2)
	var workers sync.WaitGroup
	for key, app := range map[ports.RequestKey]*application.Projects{"cas-1": f.app, "cas-2": f.other} {
		workers.Go(func() {
			got, err := app.AssignIssue(ctx, member, ports.IssueMutation{Issue: i.ID, Key: key, Expected: 1}, member.Principal, "Own")
			out <- result{got, err, key}
		})
	}
	workers.Wait()
	close(out)
	var wins, conflicts int
	for r := range out {
		if r.err == nil {
			wins++
			old := ports.IssueMutation{Issue: i.ID, Key: r.key, Expected: 1}
			replay, err := f.app.AssignIssue(ctx, member, old, member.Principal, "Own")
			projectMust(t, err)
			if replay.Revision != 2 || r.issue.Revision != replay.Revision {
				t.Fatalf("changed idempotent receipt: %+v", replay)
			}
			_, err = f.app.AssignIssue(ctx, member, old, member.Principal, "Changed")
			projectCode(t, err, ports.ErrRequestConflict)
		} else {
			conflicts++
			var stale *ports.IssueConflict
			if !errors.As(r.err, &stale) || stale.Current.Revision != 2 || !reflect.DeepEqual(stale.Fields, []string{"assignee"}) {
				t.Fatalf("missing current state or field diff: %v / %+v", r.err, stale)
			}
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("CAS result wins=%d conflicts=%d", wins, conflicts)
	}

	queued, err := f.app.QueueIssueDispatch(ctx, operator, ports.QueueIssueDispatch{
		IssueMutation: ports.IssueMutation{Issue: i.ID, Key: "retained", Expected: 2}, Repository: "demo",
		Spec: ports.JSONDocument(`{"objective":"synthetic"}`), Purpose: "delivery",
	})
	projectMust(t, err)
	projectMust(t, sqlite.DrainProjects(ctx, f.path, "fixture"))
	_, err = f.app.AssignIssue(ctx, member, ports.IssueMutation{Issue: i.ID, Key: "blocked-by-drain", Expected: 3}, "", "Hold")
	projectCode(t, err, ports.ErrRuntimeDraining)
	projectCode(t, sqlite.DowngradeProjects(ctx, f.path, "fixture", false), ports.ErrBusy)
	projectMust(t, sqlite.DowngradeProjects(ctx, f.path, "fixture", true))
	retained, err := f.other.IssueDispatch(ctx, operator, i.ID, queued.ID)
	projectMust(t, err)
	if retained != queued {
		t.Fatalf("downgrade lost pending receipt: %+v", retained)
	}
	_, err = sqlite.OpenProjects(ctx, f.path, "wrong-authority", true)
	projectCode(t, err, ports.ErrBindingChanged)
	projectMust(t, sqlite.MigrateProjects(ctx, f.path, "fixture"))
	restored, err := f.other.AuthorizeIssue(ctx, member, i.ID, ports.IssueRead)
	projectMust(t, err)
	if restored.Revision != 3 || restored.Assignee != member.Principal {
		t.Fatalf("re-enabled project lost state: %+v", restored)
	}

	readonly, err := sqlite.OpenProjects(ctx, f.path, "fixture", true)
	projectMust(t, err)
	defer readonly.Close()
	ro := application.Projects{Repository: readonly}
	_, err = ro.CreateIssue(ctx, operator, ports.CreateIssue{Project: f.main.ID, Key: "readonly", Title: "Write", Objective: "Denied"})
	projectCode(t, err, ports.ErrForbidden)
}

type taskGrants map[ports.PrincipalID]map[ports.TaskID]ports.TaskBinding

func (m taskGrants) AuthorizeTask(_ context.Context, c ports.Caller, target ports.TaskTarget, _ ports.Operation) (ports.TaskBinding, error) {
	id := target.TaskID
	if target.ChildTaskID != nil {
		id = *target.ChildTaskID
	}
	if b, ok := m[c.Principal][id]; ok {
		return b, nil
	}
	return ports.TaskBinding{}, contract.Error(ports.ErrNotFound, nil)
}

type projectTaskReads struct {
	application.ProjectTaskAuthority
	grants taskGrants
}

func (r projectTaskReads) AuthorizeTask(ctx context.Context, c ports.Caller, target ports.TaskTarget, o ports.Operation) (ports.TaskBinding, error) {
	return r.grants.AuthorizeTask(ctx, c, target, o)
}

func TestProjectCorePrimaryAndEvidenceACL(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	guest := f.person(t, "vendor", ports.ProjectGuest)
	reader := f.person(t, "reader", ports.ProjectMember)
	first, second := f.issue(t, "root-issue", "Main issue"), f.issue(t, "reference-issue", "Related issue")
	root := ports.TaskID("task-00000000000000000000000000000101")
	child := ports.TaskID("task-00000000000000000000000000000102")
	foreign := ports.TaskID("task-00000000000000000000000000000103")
	bindings := map[ports.TaskID]ports.TaskBinding{
		root:    {ID: root, Kind: ports.ParentTask, Owner: operator.Principal},
		child:   {ID: child, Kind: ports.ChildTask, ParentID: &root},
		foreign: {ID: foreign, Kind: ports.StandaloneTask, Owner: operator.Principal},
	}
	f.app.Tasks = projectTaskReads{grants: taskGrants{operator.Principal: bindings, guest.Principal: bindings}}
	link := ports.LinkIssueTask{IssueMutation: ports.IssueMutation{Issue: first.ID, Key: "manual-primary", Expected: 1}, Root: root, Purpose: "historical delivery", Primary: true}
	_, err := f.app.LinkIssueTask(ctx, operator, link)
	projectMust(t, err)
	link.IssueMutation = ports.IssueMutation{Issue: second.ID, Key: "wrong-primary", Expected: 1}
	_, err = f.app.LinkIssueTask(ctx, operator, link)
	projectCode(t, err, ports.ErrRequestConflict)
	link.Key, link.Primary = "reference", false
	_, err = f.app.LinkIssueTask(ctx, operator, link)
	projectMust(t, err)
	_, err = f.app.ShareIssue(ctx, operator, ports.IssueMutation{Issue: first.ID, Key: "share-metadata", Expected: 2}, guest.Principal, true)
	projectMust(t, err)
	links, err := f.app.IssueTaskLinks(ctx, guest, first.ID)
	projectMust(t, err)
	if len(links) != 0 {
		t.Fatalf("guest task grant exposed unshared link: %+v", links)
	}
	link.IssueMutation = ports.IssueMutation{Issue: first.ID, Key: "share-evidence", Expected: 3}
	link.Primary, link.Share = true, true
	_, err = f.app.LinkIssueTask(ctx, operator, link)
	projectMust(t, err)
	projectMust(t, f.app.AuthorizeIssueTask(ctx, guest, first.ID, ports.TaskTarget{TaskID: root, ChildTaskID: &child}, ports.OpEvidence))
	projectCode(t, f.app.AuthorizeIssueTask(ctx, guest, first.ID, ports.TaskTarget{TaskID: root, ChildTaskID: &foreign}, ports.OpArtifactRead), ports.ErrNotFound)
	projectCode(t, f.app.AuthorizeIssueTask(ctx, guest, first.ID, ports.TaskTarget{TaskID: root}, ports.OpAccept), ports.ErrForbidden)
	projectCode(t, f.app.AuthorizeIssueTask(ctx, reader, first.ID, ports.TaskTarget{TaskID: root}, ports.OpEvidence), ports.ErrNotFound)
	projectCode(t, f.app.AuthorizeIssueTask(ctx, guest, second.ID, ports.TaskTarget{TaskID: root}, ports.OpStatus), ports.ErrNotFound)
}

type projectDispatchFixture struct {
	application.ProjectTaskAuthority
	repo   ports.Repository
	submit func(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error)
	lookup func(context.Context, ports.Caller, ports.SubmitRequest) (*ports.TaskBinding, error)
}

func (f projectDispatchFixture) Prepare(context.Context, ports.Caller, ports.SpecSource) (*ports.Repository, error) {
	return &f.repo, nil
}

func (f projectDispatchFixture) Submit(ctx context.Context, c ports.Caller, request ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	return f.submit(ctx, c, request)
}

func (f projectDispatchFixture) Lookup(ctx context.Context, c ports.Caller, request ports.SubmitRequest) (*ports.TaskBinding, error) {
	return f.lookup(ctx, c, request)
}

func TestProjectCoreDispatchReconcilesExistingPrimary(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	i := f.issue(t, "existing-primary", "Migration")
	queued, err := f.app.QueueIssueDispatch(ctx, operator, ports.QueueIssueDispatch{
		IssueMutation: ports.IssueMutation{Issue: i.ID, Key: "queue-primary", Expected: 1},
		Repository:    "demo", Spec: ports.JSONDocument(`{"objective":"synthetic"}`), Purpose: "dispatch", Share: true,
	})
	projectMust(t, err)
	repo := ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"}
	root := ports.TaskBinding{ID: "task-00000000000000000000000000000002", Kind: ports.StandaloneTask, Owner: operator.Principal, Repository: repo}
	f.app.Tasks = projectDispatchFixture{
		ProjectTaskAuthority: projectTaskReads{grants: taskGrants{operator.Principal: {root.ID: root}}},
		repo:                 repo,
		submit: func(ctx context.Context, c ports.Caller, _ ports.SubmitRequest) (ports.SubmissionReceipt, error) {
			// The task is already visible at its authority. Its owner attaches it
			// while the queued admission is still waiting for the result.
			_, err := f.app.LinkIssueTask(ctx, c, ports.LinkIssueTask{
				IssueMutation: ports.IssueMutation{Issue: i.ID, Key: "attach-existing-root", Expected: 2},
				Root:          root.ID, Purpose: "manual link", Primary: true,
			})
			return ports.SubmissionReceipt{Task: root}, err
		},
	}
	receipt, err := f.app.DispatchProjectIntent(ctx, queued.ID)
	projectMust(t, err)
	if receipt.State != ports.DispatchAccepted || receipt.Root != root.ID {
		t.Fatalf("dispatch failed to reconcile the existing primary: %+v", receipt)
	}
	projectMust(t, f.app.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		link, err := tx.PrimaryLink(f.app.Repository.Control(), root.ID)
		if err == nil && (link.RequestKey != ports.RequestKey(queued.ID) || link.Shared || link.Purpose != "manual link") {
			t.Fatalf("reconciliation changed existing link semantics or lost its request key: %+v", link)
		}
		return err
	}))
	current, err := f.app.AuthorizeIssue(ctx, operator, i.ID, ports.IssueRead)
	projectMust(t, err)
	if current.Revision != 3 {
		t.Fatalf("the existing primary advanced the issue twice: revision %d", current.Revision)
	}
}

func TestProjectCoreDispatchAttemptFencesLateReceipt(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	i := f.issue(t, "concurrent-dispatch", "Migration")
	pending, err := f.app.QueueIssueDispatch(ctx, operator, ports.QueueIssueDispatch{
		IssueMutation: ports.IssueMutation{Issue: i.ID, Key: "outbox-attempt", Expected: 1},
		Repository:    "demo", Spec: ports.JSONDocument(`{"objective":"synthetic"}`), Purpose: "delivery",
	})
	projectMust(t, err)
	binding := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask, Owner: operator.Principal}
	repo := ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"}
	committed := make(chan ports.RequestKey, 1)
	release := make(chan struct{})
	defer close(release)
	f.app.Tasks = projectDispatchFixture{repo: repo, submit: func(ctx context.Context, c ports.Caller, request ports.SubmitRequest) (ports.SubmissionReceipt, error) {
		committed <- *request.Key
		select {
		case <-release:
			return ports.SubmissionReceipt{Task: binding}, nil
		case <-ctx.Done():
			return ports.SubmissionReceipt{}, ctx.Err()
		}
	}}
	out := make(chan error, 1)
	go func() {
		_, err := f.app.DispatchProjectIntent(ctx, pending.ID)
		out <- err
	}()
	var key ports.RequestKey
	select {
	case key = <-committed:
	case err := <-out:
		t.Fatalf("submit stopped before simulated commit: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("submit did not start")
	}
	f.other.Tasks = projectDispatchFixture{repo: repo, lookup: func(_ context.Context, c ports.Caller, request ports.SubmitRequest) (*ports.TaskBinding, error) {
		if c != operator || *request.Key != key || request.ExpectedRepository == nil || *request.ExpectedRepository != repo {
			return nil, errors.New("lease recovery changed native intent")
		}
		return &binding, nil
	}}
	_, err = f.other.DispatchProjectIntent(ctx, pending.ID)
	projectCode(t, err, ports.ErrBusy)
	projectMust(t, sqlite.DrainProjects(ctx, f.path, "fixture"))
	projectCode(t, sqlite.DowngradeProjects(ctx, f.path, "fixture", true), ports.ErrBusy)

	// Expire the lease in the SQL fixture to simulate another controller
	// taking over a committed call whose first response is still delayed.
	projectMust(t, f.other.Repository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		d, err := tx.Dispatch(pending.ID)
		if err != nil {
			return err
		}
		d.LeaseUntil = time.Time{}
		return tx.UpdateDispatch(d, d.Attempt)
	}))
	receipt, err := f.other.DispatchProjectIntent(ctx, pending.ID)
	projectMust(t, err)
	if receipt.State != ports.DispatchAccepted || receipt.Root != binding.ID {
		t.Fatalf("second attempt did not record original authority receipt: %+v", receipt)
	}
	release <- struct{}{}
	projectCode(t, <-out, ports.ErrLeaseLost)
	projectMust(t, sqlite.DowngradeProjects(ctx, f.path, "fixture", false))
}

func TestCollaborationDeliveryDispatchRejectsOnlyConfirmedAbsence(t *testing.T) {
	f := projectSetup(t)
	ctx := t.Context()
	repo := ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"}
	root := ports.TaskBinding{ID: "task-00000000000000000000000000000002", Kind: ports.StandaloneTask, Owner: operator.Principal}
	for _, tc := range []struct {
		name    string
		err     error
		initial ports.DispatchState
	}{
		{"denied", contract.Error(ports.ErrInvalidSpec, nil), ports.DispatchDenied},
		{"lost", context.DeadlineExceeded, ports.DispatchUnknown},
		{"rejected-with-commit", contract.Error(ports.ErrForbidden, nil), ports.DispatchAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := f.issue(t, ports.RequestKey(tc.name+"-issue"), tc.name)
			out, err := f.app.QueueIssueDispatch(ctx, operator, ports.QueueIssueDispatch{
				IssueMutation: ports.IssueMutation{Issue: i.ID, Key: ports.RequestKey(tc.name + "-queue"), Expected: 1},
				Repository:    "demo", Spec: ports.JSONDocument(`{"objective":"fixture"}`), Purpose: "delivery"})
			projectMust(t, err)
			submissions := 0
			f.app.Tasks = projectDispatchFixture{repo: repo,
				submit: func(_ context.Context, _ ports.Caller, q ports.SubmitRequest) (ports.SubmissionReceipt, error) {
					submissions++
					if *q.Key != ports.RequestKey(out.ID) {
						t.Fatal("request key changed")
					}
					return ports.SubmissionReceipt{}, tc.err
				},
				lookup: func(_ context.Context, _ ports.Caller, q ports.SubmitRequest) (*ports.TaskBinding, error) {
					if *q.Key != ports.RequestKey(out.ID) || q.ExpectedRepository == nil || *q.ExpectedRepository != repo {
						t.Fatal("lookup changed frozen admission")
					}
					if tc.name == "denied" {
						return nil, nil
					}
					return &root, nil
				}}
			got, err := f.app.DispatchProjectIntent(ctx, out.ID)
			projectMust(t, err)
			if got.State != tc.initial {
				t.Fatalf("initial receipt = %+v", got)
			}
			if got.State == ports.DispatchUnknown {
				projectMust(t, f.app.Repository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
					d, err := tx.Dispatch(out.ID)
					if err != nil {
						return err
					}
					d.LeaseUntil = time.Time{}
					return tx.UpdateDispatch(d, d.Attempt)
				}))
				got, err = f.app.DispatchProjectIntent(ctx, out.ID)
				projectMust(t, err)
				if got.State != ports.DispatchAccepted || got.Root != root.ID {
					t.Fatalf("lost response did not reconcile: %+v", got)
				}
				// The next case uses a distinct authoritative root.
				root.ID = "task-00000000000000000000000000000003"
			}
			if submissions != 1 {
				t.Fatalf("submitted %d times", submissions)
			}
		})
	}
}

type continuationFixture struct {
	ports.TeamTaskAuthority
	input ports.Revision
}

func (f *continuationFixture) ContinuationEvidence(_ context.Context, _ ports.Caller, source ports.Continuation, _ ports.RepoAlias) (ports.ContinuationEvidence, error) {
	revision := f.input
	return ports.ContinuationEvidence{Continuation: source, Commit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		InputRevision: &revision, InputSHA: contract.SHA256([]byte("fixture-source"))}, nil
}

func TestContinuationRejectsChangedInputRevisionWithoutIssuing(t *testing.T) {
	f := projectSetup(t)
	i, native := triggerLinkedIssue(t, f)
	facts := &continuationFixture{input: 1}
	f.app.TeamTasks = facts
	f.app.Tasks = projectDispatchFixture{ProjectTaskAuthority: native, repo: native.binding.Repository,
		submit: func(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error) {
			t.Fatal("a continuation with changed input evidence reached admission")
			return ports.SubmissionReceipt{}, nil
		}}
	ctx := t.Context()
	q := ports.QueueIssueDispatch{
		IssueMutation: ports.IssueMutation{Issue: i.ID, Key: "continuation", Expected: i.Revision},
		Repository:    "demo",
		Spec:          ports.JSONDocument(`{"worker_contract":{"scope":"Next task"}}`),
		Purpose:       "verified continuation",
		Plan:          &ports.DispatchPlan{Objective: "Next task", Outputs: []string{"Fixture"}, Acceptance: []string{"Verified"}},
		Continuation: &ports.Continuation{Target: ports.TeamTaskTarget{TaskID: native.binding.ID},
			Run: "run-11111111111111111111111111111111", Product: "product-" + ports.ProductID(contract.SHA256([]byte("product"))), Material: "Continue the fixture"},
	}
	queued, err := f.app.QueueIssueDispatch(ctx, operator, q)
	projectMust(t, err)
	detail, err := f.app.IssueDispatchDetail(ctx, operator, i.ID, queued.ID)
	projectMust(t, err)
	if detail.Plan == nil || detail.Continuation == nil || detail.Continuation.InputRevision == nil || *detail.Continuation.InputRevision != 1 {
		t.Fatalf("retained continuation = %+v", detail)
	}
	facts.input = 2
	receipt, err := f.app.DispatchProjectIntent(ctx, queued.ID)
	projectMust(t, err)
	if receipt.State != ports.DispatchDenied || receipt.Failure != ports.ErrBindingChanged {
		t.Fatalf("continued stale evidence: %+v", receipt)
	}
}

func TestGitAttachmentRevalidatesRepositoryGrantAndSource(t *testing.T) {
	f := projectSetup(t)
	i := f.issue(t, "attachment-issue", "Git proof")
	ctx := t.Context()
	text := "versioned content"
	source := ports.GitAttachmentSource{Repository: ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"}}
	current := source
	allowed := true
	f.app.ResolveAttachment = func(_ context.Context, _ ports.Caller, _ ports.GitAttachment, expected *ports.GitAttachmentSource) (ports.GitAttachmentData, error) {
		if !allowed {
			return ports.GitAttachmentData{}, contract.Error(ports.ErrForbidden, nil)
		}
		if expected != nil && *expected != source {
			t.Fatalf("lookup lost the frozen source: %+v", expected)
		}
		return ports.GitAttachmentData{Text: text, Source: current}, nil
	}
	event, err := f.app.Comment(ctx, operator, ports.IssueMutation{Issue: i.ID, Expected: i.Revision, Key: "upload"}, ports.IssueComment{
		Text: "Review the attached evidence",
		Attachments: []ports.Attachment{{Name: "evidence.txt",
			Git: &ports.GitAttachment{Repository: "demo", Commit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Path: "evidence.txt"}}},
	})
	projectMust(t, err)
	public := event.Comment.Attachments[0]
	if public.Text != "" {
		t.Fatal("Git content appeared in the timeline")
	}
	fetched, err := f.app.Attachment(ctx, operator, i.ID, public.ID)
	projectMust(t, err)
	if fetched.Text != text {
		t.Fatalf("attachment = %+v", fetched)
	}
	current.Repository.Key = "/replacement/.git"
	fetched, err = f.app.Attachment(ctx, operator, i.ID, public.ID)
	projectCode(t, err, ports.ErrBindingChanged)
	if fetched.Text != "" {
		t.Fatal("content leaked after repository change")
	}
	allowed = false
	fetched, err = f.app.Attachment(ctx, operator, i.ID, public.ID)
	projectCode(t, err, ports.ErrForbidden)
	if fetched.Text != "" {
		t.Fatal("content leaked after permission revocation")
	}
}

type blockedContinuation struct {
	ports.TeamTaskAuthority
	entered chan struct{}
	release chan struct{}
}

func (b blockedContinuation) ContinuationEvidence(ctx context.Context, _ ports.Caller, q ports.Continuation, _ ports.RepoAlias) (ports.ContinuationEvidence, error) {
	close(b.entered)
	select {
	case <-ctx.Done():
		return ports.ContinuationEvidence{}, ctx.Err()
	case <-b.release:
		return ports.ContinuationEvidence{Continuation: q, Commit: "1111111111111111111111111111111111111111"}, nil
	}
}

func TestCollaborationDeliveryContinuationRechecksGrantsOutsideWriteLock(t *testing.T) {
	f := projectSetup(t)
	ctx := t.Context()
	issue, native := triggerLinkedIssue(t, f)
	member := f.person(t, "continuation-member", ports.ProjectMember)
	other, err := f.app.CreateProject(ctx, operator, "other-project", f.main.Workspace, "Independent work", []ports.RepoAlias{"demo"})
	projectMust(t, err)
	q := ports.QueueIssueDispatch{IssueMutation: ports.IssueMutation{Issue: issue.ID, Expected: issue.Revision, Key: "concurrent-continuation"},
		Repository: "demo", Purpose: "Reuse accepted output", Spec: ports.JSONDocument(`{"worker_contract":{"scope":"fixture"}}`),
		Continuation: &ports.Continuation{Target: ports.TeamTaskTarget{TaskID: native.binding.ID},
			Run: "run-11111111111111111111111111111111", Product: ports.ProductID("product-" + strings.Repeat("1", 64)), Material: "Add the follow-up"}}
	type result struct {
		receipt ports.DispatchReceipt
		err     error
	}
	check := func(label string, run func(context.Context) (ports.DispatchReceipt, error), revoke bool) result {
		t.Helper()
		gate := blockedContinuation{entered: make(chan struct{}), release: make(chan struct{})}
		f.app.TeamTasks = gate
		work, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		done := make(chan result, 1)
		go func() { receipt, err := run(work); done <- result{receipt, err} }()
		select {
		case <-gate.entered:
		case r := <-done:
			t.Fatalf("%s exited before checking native evidence: %v", label, r.err)
		case <-work.Done():
			t.Fatalf("%s did not reach native evidence", label)
		}
		write, stop := context.WithTimeout(ctx, time.Second)
		_, createErr := f.other.CreateIssue(write, operator, ports.CreateIssue{Project: other.ID, Title: label, Objective: "Concurrent write", Key: ports.RequestKey("write-" + label)})
		var revokeErr error
		if revoke {
			_, revokeErr = f.other.SetProjectMember(write, operator, ports.RequestKey("revoke-"+label), ports.ProjectMembership{
				Project: f.main.ID, Principal: member.Principal, Role: ports.ProjectMember})
		}
		stop()
		close(gate.release)
		got := <-done
		projectMust(t, createErr)
		projectMust(t, revokeErr)
		return got
	}
	queue := func(c context.Context) (ports.DispatchReceipt, error) { return f.app.QueueIssueDispatch(c, member, q) }
	got := check("admission", queue, true)
	projectCode(t, got.err, ports.ErrNotFound)
	f.member(t, "continuation-restore", member.Principal, ports.ProjectMember, true)
	got = check("readmission", queue, false)
	projectMust(t, got.err)
	queued := got.receipt
	f.app.TeamTasks = nil
	replay, err := queue(ctx)
	projectMust(t, err)
	if replay != queued {
		t.Fatalf("retry did not use the frozen dispatch: %+v", replay)
	}
	f.app.Tasks = projectDispatchFixture{repo: ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"},
		submit: func(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error) {
			return ports.SubmissionReceipt{}, errors.New("revoked request crossed native boundary")
		}}
	got = check("issuance", func(c context.Context) (ports.DispatchReceipt, error) {
		return f.app.DispatchProjectIntent(c, queued.ID)
	}, true)
	projectMust(t, got.err)
	if got.receipt.State != ports.DispatchDenied || got.receipt.Failure != ports.ErrNotFound {
		t.Fatalf("revoked continuation was not denied: %+v", got.receipt)
	}
}
