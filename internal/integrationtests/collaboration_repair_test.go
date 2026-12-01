package integrationtests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type repairWorktree struct{ ports.Worktrees }

func (repairWorktree) Verify(_ context.Context, w ports.Worktree) (ports.Worktree, error) {
	return w, nil
}

func deliveryStandalone(t *testing.T, f workbenchFixture, state ports.TaskState) (ports.Issue, ports.TaskRecord) {
	t.Helper()
	b := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo, Owner: "fixture"}
	base := ports.GitOID(strings.Repeat("a", 40))
	spec := ports.FrozenSpec{Repo: f.repo, Base: base, Document: json.RawMessage(`{"worker_contract":{"acceptance":[{"id":"proof","kind":"manual","description":"Check proof"}]}}`)}
	spec.Digest = contract.SHA256(spec.Document)
	wt := ports.Worktree{Task: b, Path: filepath.Join(f.root, "worktree"), Ref: "ato/" + string(b.ID), Base: base}
	_, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: b}, Spec: spec, Worktree: &wt},
		Run: &ports.RunPreparation{Task: b, RunID: runOne, Kind: ports.RunInitial, Frozen: spec}})
	must(t, err)
	run := f.claim(t, b.ID, runOne)
	row, err := f.store.Task(f.ctx, b.ID)
	must(t, err)
	product := deliveryProduct(t, row, run, "b")
	outcome := deliveryCheck(t, f, row, run, product)
	outcome.State = state
	_, err = f.store.SettleRun(f.ctx, outcome)
	must(t, err)
	created := f.call(t, "POST", "/api/v1/issues", "standalone-issue", map[string]any{"project_id": f.project.ID, "title": "Standalone delivery", "objective": "Review the output"})
	requireReply(t, created, "")
	issue := decode[ports.Issue](t, created.Data)
	// Standalone SQLite rows predate task ownership. The collaboration
	// ledger gets the submitting principal from the native admission receipt.
	must(t, f.projects.Repository.Write(f.ctx, func(tx ports.ProjectWriteTx) error {
		return tx.PutLink(ports.IssueTaskLink{Issue: issue.ID, Control: f.projects.Repository.Control(),
			Root: b.ID, Owner: b.Owner, Actor: b.Owner, Purpose: "delivery", Primary: true})
	}))
	row, err = f.store.Task(f.ctx, b.ID)
	must(t, err)
	return issue, row
}

func deliveryProduct(t *testing.T, row ports.TaskRecord, run ports.RunBinding, marker string) *ports.Product {
	t.Helper()
	id := ports.ProductID("product-" + strings.Repeat(marker, 64))
	checks, err := contract.ProductChecksDigest([]string{})
	must(t, err)
	return &ports.Product{ID: id, Run: run, Base: row.Spec.Base, Branch: row.Worktree.Ref, ChecksSHA256: checks}
}

func deliveryCheck(t *testing.T, f workbenchFixture, row ports.TaskRecord, run ports.RunBinding, product *ports.Product) ports.RunOutcome {
	t.Helper()
	run.Attempt = 1
	product.Run = run
	input, err := f.store.FreezeInputs(f.ctx, run)
	must(t, err)
	product.InputRevision, product.InputSHA256 = &input.Revision, &input.Digest
	product.Document, err = contract.Encode(map[string]any{"product_id": product.ID, "run_id": run.RunID, "base": product.Base,
		"checks_sha256": product.ChecksSHA256, "task_input": map[string]any{"revision": input.Revision, "sha256": input.Digest}})
	must(t, err)
	detail, err := contract.Encode(map[string]any{"attempt": 1, "passed": true, "product_id": product.ID,
		"input_revision": input.Revision, "input_sha256": input.Digest})
	must(t, err)
	must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: run, Event: &ports.Event{Kind: "checks_finished", Detail: detail}}))
	return ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, ExpectedInputs: input, State: "completed", Product: product}
}

func TestCollaborationDeliveryStandaloneAcceptanceFromBrowser(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	issue, row := deliveryStandalone(t, f, "completed")
	snapshot := &changingProduct{id: row.Product.ID}
	f.app.Products, f.app.Locks = snapshot, platform.Locks{}
	path := "/api/v1/issues/" + string(issue.ID)
	taskPath := path + "/tasks/" + string(taskOne)
	login := httptest.NewRequest("POST", "https://fixture.invalid/workbench",
		strings.NewReader(url.Values{"action": {"login"}, "credential": {"fixture-token"}}.Encode()))
	login.Header.Set("Origin", "https://fixture.invalid")
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, login)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("browser sign-in: %d %s", w.Code, w.Body)
	}
	cookie := w.Result().Cookies()[0]
	call := func(method, path, key string, body any) []byte {
		t.Helper()
		var payload []byte
		if body != nil {
			var err error
			payload, err = json.Marshal(body)
			must(t, err)
		}
		req := request(f.ctx, method, "/workbench"+path, string(payload), key)
		req.Header.Set("Origin", "https://fixture.invalid")
		req.Header.Del("Authorization")
		req.AddCookie(cookie)
		return replyFrom(t, f.handler, req).Data
	}
	project := func() *presentation.SurfaceAcceptance {
		return decode[presentation.TaskSurface](t, call("GET", taskPath, "", nil)).Task.Acceptance
	}
	old := project()
	if old == nil || old.Run != runOne || old.Product != row.Product.ID {
		t.Fatalf("independent projection: %+v", old)
	}
	accept := func(key string, binding *presentation.SurfaceAcceptance, code ports.ErrorCode) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"operation": "accept", "arguments": binding})
		must(t, err)
		req := request(f.ctx, "POST", "/workbench"+taskPath+"/actions", string(payload), key)
		req.Header.Set("Origin", "https://fixture.invalid")
		req.Header.Del("Authorization")
		req.AddCookie(cookie)
		requireReply(t, replyFrom(t, f.handler, req), code)
	}
	accept("accepted-old", old, "")
	_, err := f.store.PrepareRun(f.ctx, ports.RunPreparation{Task: row.Summary.Task, RunID: runTwo, Kind: ports.RunRecheck,
		ExpectedRowRevision: row.Revision + 1, Frozen: row.Spec, Worktree: row.Worktree, VerificationOnly: true})
	must(t, err)
	run := f.claim(t, taskOne, runTwo)
	row, err = f.store.Task(f.ctx, taskOne)
	must(t, err)
	newProduct := deliveryProduct(t, row, run, "c")
	outcome := deliveryCheck(t, f, row, run, newProduct)
	_, err = f.store.SettleRecheck(f.ctx, outcome, func(context.Context) error { return nil })
	must(t, err)
	snapshot.id = newProduct.ID
	accept("stale-page", old, ports.ErrProductChanged)
	current := project()
	if current == nil || current.Run != runTwo || current.Product != newProduct.ID {
		t.Fatalf("new product projection: %+v", current)
	}
	accept("accepted-new", current, "")
	history := decode[ports.ProjectPage[ports.IssueEvent]](t, call("GET", path+"/timeline", "", nil))
	var approved []ports.IssueTaskEffect
	for _, e := range history.Items {
		if e.Effect != nil && e.Effect.Action == ports.OpAccept {
			approved = append(approved, *e.Effect)
		}
	}
	if len(approved) != 2 || approved[0].Product != old.Product || approved[0].Run == nil || *approved[0].Run != old.Run ||
		approved[1].Product != current.Product || approved[1].Run == nil || *approved[1].Run != current.Run {
		t.Fatalf("acceptance history lost authority bindings: %+v", approved)
	}
}

func TestCollaborationDeliveryStandaloneRepairResumesOriginalContract(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	issue, row := deliveryStandalone(t, f, "blocked")
	native := application.NativeProjectTasks{Backend: f.app, Authorizer: f.app.Authorization, Queries: f.queries, Commands: f.app}
	f.projects.TeamTasks = application.NativeTeamTasks{NativeProjectTasks: native, Queries: f.queries}
	f.app.Worktrees = repairWorktree{}
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		if p.Kind != ports.RunResume || p.Frozen.Digest != row.Spec.Digest || p.Task.ID != row.Summary.Task.ID {
			t.Fatalf("repair changed native task/contract: %+v", p)
		}
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	projectPath := "/api/v1/projects/" + string(f.project.ID)
	_, err := f.projects.SetProjectMember(f.ctx, auth.LocalCaller(), "repair-member", ports.ProjectMembership{
		Project: f.project.ID, Principal: f.other.Name, Active: true, Role: ports.ProjectMember})
	must(t, err)
	squad := ports.SquadConfig{Leader: "fixture", Members: []ports.PrincipalID{"fixture", f.other.Name}}
	requireReply(t, f.call(t, "POST", projectPath+"/team/squad", "save-squad", map[string]any{"name": "repair", "expected_revision": 0, "body": squad}), "")
	template := ports.TeamTemplate{Squad: ports.TeamRef{Name: "repair", Revision: 1}, Stages: []ports.TeamStage{
		{Stage: ports.IssueDevelop, Assignee: f.other.Name, Gate: ports.GateHandoff},
		{Stage: ports.IssueReview, Assignee: "fixture", Gate: ports.GateHandoff, ReturnTo: ports.IssueDevelop},
		{Stage: ports.IssueArchived, Gate: ports.GateHandoff},
	}}
	requireReply(t, f.call(t, "POST", projectPath+"/team/workflow", "save-workflow", map[string]any{"name": "repair", "expected_revision": 0, "body": template}), "")
	path := "/api/v1/issues/" + string(issue.ID) + "/workflow"
	act := func(key string, rev ports.Revision, action string, args map[string]any) *http.Request {
		t.Helper()
		args["action"], args["expected_revision"] = action, rev
		data, err := json.Marshal(args)
		must(t, err)
		return request(f.ctx, "POST", path, string(data), key)
	}
	requireReply(t, replyFrom(t, f.handler, act("adopt", issue.Revision, "adopt", map[string]any{"template": ports.TeamRef{Name: "repair", Revision: 1}})), "")
	requireReply(t, replyFrom(t, f.handler, act("advance", issue.Revision+1, "advance", map[string]any{"reason": "Ready for review"})), "")
	r := ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: taskOne}, Product: row.Product.ID, Run: pointer(runTwo)}
	proposal := func(key string) *http.Request {
		return act(key, issue.Revision+2, "propose_repair", map[string]any{"repair": r, "reason": "Correct the report appendix"})
	}
	requireReply(t, replyFrom(t, f.handler, proposal("stale-repair")), ports.ErrProductChanged)
	r.Run = pointer(runOne)
	requireReply(t, replyFrom(t, f.handler, proposal("proposal")), "")
	approve := func() *http.Request {
		return act("approve", issue.Revision+3, "apply_repair", map[string]any{"reason": "Return to development"})
	}
	got := replyFrom(t, f.handler, approve())
	requireReply(t, got, "")
	for _, result := range [][]byte{got.Data, replyFrom(t, f.handler, approve()).Data} {
		flow := decode[ports.IssueWorkflow](t, result)
		if flow.Stage != ports.IssueDevelop || flow.Assignee != f.other.Name || flow.Repair == nil || flow.Repair.Resume == nil ||
			flow.Repair.Resume.Run == nil || *flow.Repair.Resume.Run == runOne || flow.Repair.Resume.InputRevision != 1 {
			t.Fatalf("repair did not return with a native receipt: %+v", flow)
		}
	}
	inputs, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if len(inputs) != 1 || !strings.Contains(inputs[0].Text, string(row.Product.ID)) || !strings.Contains(inputs[0].Text, "Correct the report appendix") {
		t.Fatalf("repair input not bound or duplicated: %+v", inputs)
	}
}
