package application_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type observedProjectWrites struct {
	ports.ScopedProjectRepository
	writes       [][]ports.ProjectID
	dispatches   [][]ports.ProjectID
	globals      int
	staleProject ports.ProjectID
}

func (r *observedProjectWrites) Write(ctx context.Context, fn func(ports.ProjectWriteTx) error) error {
	r.globals++
	return r.ScopedProjectRepository.Write(ctx, fn)
}

func (r *observedProjectWrites) WriteProjects(ctx context.Context, ids []ports.ProjectID, fn func(ports.ProjectWriteTx) error) error {
	r.writes = append(r.writes, slices.Clone(ids))
	return r.ScopedProjectRepository.WriteProjects(ctx, ids, fn)
}

func (r *observedProjectWrites) DispatchWriteProjects(ctx context.Context, ids []ports.ProjectID, fn func(ports.ProjectWriteTx) error) error {
	r.dispatches = append(r.dispatches, slices.Clone(ids))
	return r.ScopedProjectRepository.DispatchWriteProjects(ctx, ids, fn)
}

func (r *observedProjectWrites) Read(ctx context.Context, fn func(ports.ProjectReadTx) error) error {
	if r.staleProject == "" {
		return r.ScopedProjectRepository.Read(ctx, fn)
	}
	return r.ScopedProjectRepository.Read(ctx, func(tx ports.ProjectReadTx) error {
		return fn(staleIssueBinding{ProjectReadTx: tx, project: r.staleProject})
	})
}

type staleIssueBinding struct {
	ports.ProjectReadTx
	project ports.ProjectID
}

func (tx staleIssueBinding) Issue(id ports.IssueID, actor ports.PrincipalID) (ports.VisibleIssue, error) {
	issue, err := tx.ProjectReadTx.Issue(id, actor)
	issue.Issue.Project = tx.project
	return issue, err
}

type legacyProjectRepository struct{ ports.ProjectRepository }

func TestApplicationProjectWriteScopesAndBindingRecheck(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	repo := &observedProjectWrites{ScopedProjectRepository: f.app.Repository.(ports.ScopedProjectRepository)}
	f.app.Repository = repo
	other, err := f.app.CreateProject(ctx, operator, "second-project", f.main.Workspace, "Second", []ports.RepoAlias{"demo"})
	projectMust(t, err)
	if repo.globals != 1 || len(repo.writes) != 0 {
		t.Fatalf("project creation used scopes %v and %d global writes", repo.writes, repo.globals)
	}
	person := f.person(t, "project-member", ports.ProjectMember)
	issue := f.issue(t, "scoped-issue", "Before update")
	if len(repo.writes) != 2 || !slices.Equal(repo.writes[0], []ports.ProjectID{f.main.ID}) ||
		!slices.Equal(repo.writes[1], []ports.ProjectID{f.main.ID}) {
		t.Fatalf("membership and issue creation scopes = %v", repo.writes)
	}

	patchTitle := "After update"
	q := ports.IssueMutation{Issue: issue.ID, Expected: issue.Revision, Key: "locked-update"}
	patch := ports.IssuePatch{Title: &patchTitle}
	repo.staleProject = other.ID
	_, err = f.app.UpdateIssue(ctx, person, q, patch)
	projectCode(t, err, ports.ErrBindingChanged)
	if !slices.Equal(repo.writes[2], []ports.ProjectID{other.ID}) {
		t.Fatalf("scope did not use prefetched project: %v", repo.writes[2])
	}
	unchanged, err := f.other.AuthorizeIssue(ctx, operator, issue.ID, ports.IssueRead)
	projectMust(t, err)
	if unchanged.Revision != issue.Revision || unchanged.Title != issue.Title {
		t.Fatalf("binding mismatch changed issue: %+v", unchanged)
	}

	repo.staleProject = ""
	updated, err := f.app.UpdateIssue(ctx, person, q, patch)
	projectMust(t, err)
	if updated.Revision != issue.Revision+1 || updated.Title != patchTitle ||
		!slices.Equal(repo.writes[3], []ports.ProjectID{f.main.ID}) {
		t.Fatalf("scoped update = %+v, scopes = %v", updated, repo.writes)
	}

	queued, err := f.app.QueueIssueDispatch(ctx, operator, ports.QueueIssueDispatch{
		IssueMutation: ports.IssueMutation{Issue: issue.ID, Expected: updated.Revision, Key: "locked-dispatch"},
		Repository:    "demo", Spec: ports.JSONDocument(`{"objective":"dispatch"}`), Purpose: "verify dispatch scope",
	})
	projectMust(t, err)
	f.app.Tasks = projectDispatchFixture{submit: func(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error) {
		return ports.SubmissionReceipt{Task: ports.TaskBinding{
			ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask, Owner: operator.Principal,
		}}, nil
	}}
	finished, err := f.app.DispatchProjectIntent(ctx, queued.ID)
	projectMust(t, err)
	if finished.State != ports.DispatchAccepted || len(repo.dispatches) != 3 {
		t.Fatalf("dispatch result = %+v, scopes = %v", finished, repo.dispatches)
	}
	for _, scope := range repo.dispatches {
		if !slices.Equal(scope, []ports.ProjectID{f.main.ID}) {
			t.Fatalf("dispatch used scope %v", scope)
		}
	}

	legacy := &application.Projects{Repository: legacyProjectRepository{f.other.Repository}}
	q.Expected, q.Key = updated.Revision+2, "legacy-update"
	_, err = legacy.UpdateIssue(ctx, person, q, patch)
	projectMust(t, err)
}

func TestConcurrentIssueRevisionAndIdempotencyUnderProjectLock(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	issue := f.issue(t, "revision-race", "Before updates")
	patchTitle := "Idempotent update"
	type result struct {
		issue ports.Issue
		err   error
	}
	run := func(racingKeys [2]ports.RequestKey, expected ports.Revision) [2]result {
		start := make(chan struct{})
		results := make(chan result, 2)
		for i, app := range []*application.Projects{f.app, f.other} {
			go func() {
				<-start
				updated, err := app.UpdateIssue(ctx, operator, ports.IssueMutation{Issue: issue.ID, Expected: expected, Key: racingKeys[i]},
					ports.IssuePatch{Title: &patchTitle})
				results <- result{updated, err}
			}()
		}
		close(start)
		return [2]result{<-results, <-results}
	}

	for _, got := range run([2]ports.RequestKey{"same", "same"}, issue.Revision) {
		projectMust(t, got.err)
		if got.issue.Revision != 2 || got.issue.Title != patchTitle {
			t.Fatalf("replay = %+v", got.issue)
		}
	}
	successes, conflicts := 0, 0
	for _, got := range run([2]ports.RequestKey{"different-a", "different-b"}, 2) {
		if got.err == nil {
			successes++
			if got.issue.Revision != 3 {
				t.Fatalf("winning revision = %d", got.issue.Revision)
			}
			continue
		}
		var conflict *ports.IssueConflict
		if !errors.As(got.err, &conflict) || conflict.Current.Revision != 3 || !slices.Equal(conflict.Fields, []string{"title"}) {
			t.Fatalf("optimistic conflict = %v", got.err)
		}
		conflicts++
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes = %d, conflicts = %d", successes, conflicts)
	}
	page, err := f.app.IssueTimeline(ctx, operator, issue.ID, "", 10)
	projectMust(t, err)
	var revisions []ports.Revision
	for _, event := range page.Items {
		revisions = append(revisions, event.Revision)
	}
	if !slices.Equal(revisions, []ports.Revision{1, 2, 3}) {
		t.Fatalf("issue event revisions = %v", revisions)
	}
}

type staleLegacyProjectRepository struct {
	ports.ProjectRepository
	staleProject ports.ProjectID
}

func (r staleLegacyProjectRepository) Read(ctx context.Context, fn func(ports.ProjectReadTx) error) error {
	return r.ProjectRepository.Read(ctx, func(tx ports.ProjectReadTx) error {
		return fn(staleIssueBinding{ProjectReadTx: tx, project: r.staleProject})
	})
}

func TestScopedWorkbenchAndCrossProjectRelate(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	repo := &observedProjectWrites{ScopedProjectRepository: f.app.Repository.(ports.ScopedProjectRepository)}
	f.app.Repository = repo

	other, err := f.app.CreateProject(ctx, operator, "p2-create", f.main.Workspace, "Second", []ports.RepoAlias{"demo"})
	projectMust(t, err)
	issueA := f.issue(t, "ia", "A")
	issueB, err := f.app.CreateIssue(ctx, operator, ports.CreateIssue{Key: "ib", Project: other.ID, Title: "B", Objective: "B"})
	projectMust(t, err)

	repo.writes = nil
	repo.globals = 0
	if _, err := f.app.SaveView(ctx, operator, "view-1", ports.SavedIssueView{
		Project: f.main.ID, Name: "Active", Layout: "list",
	}); err != nil {
		t.Fatalf("SaveView: %v", err)
	}
	if repo.globals != 0 || len(repo.writes) != 1 || !slices.Equal(repo.writes[0], []ports.ProjectID{f.main.ID}) {
		t.Fatalf("SaveView scopes = %v globals = %d", repo.writes, repo.globals)
	}

	repo.writes = nil
	repo.globals = 0
	if _, err := f.app.RelateIssue(ctx, operator, ports.IssueMutation{Issue: issueA.ID, Key: "rel-1", Expected: issueA.Revision}, issueB.ID); err != nil {
		t.Fatalf("RelateIssue: %v", err)
	}
	if repo.globals != 0 || len(repo.writes) != 1 || len(repo.writes[0]) != 2 {
		t.Fatalf("RelateIssue scopes = %v globals = %d", repo.writes, repo.globals)
	}
}

func TestLegacyDispatchRechecksProjectBinding(t *testing.T) {
	ctx := t.Context()
	f := projectSetup(t)
	other, err := f.app.CreateProject(ctx, operator, "p2-legacy", f.main.Workspace, "Second", []ports.RepoAlias{"demo"})
	projectMust(t, err)
	issue := f.issue(t, "i-legacy", "A")

	// Wrap in a legacy-only ProjectRepository (does NOT implement ScopedProjectRepository)
	// whose Read returns a stale project binding for planning, while Write sees the real row.
	legacyApp := *f.app
	legacyApp.Repository = staleLegacyProjectRepository{
		ProjectRepository: legacyProjectRepository{ProjectRepository: f.app.Repository},
		staleProject:      other.ID,
	}
	_, err = legacyApp.QueueIssueDispatch(ctx, operator, ports.QueueIssueDispatch{
		IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: "disp-legacy-1", Expected: issue.Revision},
		Repository:    "demo",
		Purpose:       "verify legacy recheck",
		Spec:          ports.JSONDocument(`{"schema_version":1,"worker_contract":{"objective":"test","scope":"test","authorization":"test","agent":{"kind":"codex"},"acceptance":[{"id":"ok","kind":"command","description":"ok","checks":[["true"]]}]}}`),
	})
	projectCode(t, err, ports.ErrBindingChanged)
}
