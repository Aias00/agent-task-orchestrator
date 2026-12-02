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
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type repairWorktree struct{ ports.Worktrees }

func (repairWorktree) Verify(_ context.Context, w ports.Worktree) (ports.Worktree, error) {
	return w, nil
}

type workflowTaskVisibility struct {
	application.ProjectTaskAuthority
	denied bool
}

type lostNativeDecisionReceipt struct {
	ports.RequestJournal
	failed bool
}

func (j *lostNativeDecisionReceipt) FinishRequest(ctx context.Context, i ports.RequestIntent, detail ports.JSONDocument) (ports.RequestRecord, error) {
	if i.Operation == ports.OpAccept && !j.failed {
		j.failed = true
		return ports.RequestRecord{}, contract.Error(ports.ErrRequestUnresolved, nil)
	}
	return j.RequestJournal.FinishRequest(ctx, i, detail)
}

func (a *workflowTaskVisibility) AuthorizeTask(ctx context.Context, c ports.Caller, target ports.TaskTarget, op ports.Operation) (ports.TaskBinding, error) {
	if a.denied && op == ports.OpStatus {
		return ports.TaskBinding{}, contract.Error(ports.ErrForbidden, nil)
	}
	return a.ProjectTaskAuthority.AuthorizeTask(ctx, c, target, op)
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
	if state == "completed" {
		key := ports.RequestKey("source-supplement")
		_, err = f.store.AppendInput(f.ctx, b, b.Owner, ports.OriginREST, ports.InputAddRequest{
			Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: b.ID}, Key: &key}, Text: "Use the revised appendix"})
		must(t, err)
	}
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
	return &ports.Product{ID: id, Run: run, Base: row.Spec.Base, Commit: pointer(ports.GitOID(strings.Repeat(marker, 40))),
		Branch: row.Worktree.Ref, ChecksSHA256: checks}
}

func deliveryCheck(t *testing.T, f workbenchFixture, row ports.TaskRecord, run ports.RunBinding, product *ports.Product) ports.RunOutcome {
	t.Helper()
	run.Attempt = 1
	product.Run = run
	input, err := f.store.FreezeInputs(f.ctx, run)
	must(t, err)
	product.InputRevision, product.InputSHA256 = &input.Revision, &input.Digest
	product.Document, err = contract.Encode(map[string]any{"product_id": product.ID, "run_id": run.RunID, "base": product.Base,
		"checks_sha256": product.ChecksSHA256, "commit": product.Commit, "task_input": map[string]any{"revision": input.Revision, "sha256": input.Digest}})
	must(t, err)
	detail, err := contract.Encode(map[string]any{"attempt": 1, "passed": true, "product_id": product.ID,
		"input_revision": input.Revision, "input_sha256": input.Digest})
	must(t, err)
	must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: run, Event: &ports.Event{Kind: "checks_finished", Detail: detail}}))
	return ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, ExpectedInputs: input, State: "completed", Product: product}
}

type continuationSubmitBoundary struct {
	application.ProjectTaskAuthority
	repository ports.Repository
	submits    int
}

func (n *continuationSubmitBoundary) Prepare(context.Context, ports.Caller, ports.SpecSource) (*ports.Repository, error) {
	return &n.repository, nil
}

func (n *continuationSubmitBoundary) Submit(_ context.Context, c ports.Caller, _ ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	n.submits++
	return ports.SubmissionReceipt{Task: ports.TaskBinding{ID: taskTwo, Kind: ports.StandaloneTask, Owner: c.Principal, Repository: n.repository}}, nil
}

func TestCollaborationDeliveryStandaloneAcceptanceFromBrowser(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	f.projects.LegacyBusiness = true
	issue, row := deliveryStandalone(t, f, "completed")
	native := application.NativeProjectTasks{Backend: f.app, Authorizer: f.app.Authorization, Queries: f.queries, Commands: f.app}
	f.projects.TeamTasks = application.NativeTeamTasks{NativeProjectTasks: native, Queries: f.queries}
	boundary := &continuationSubmitBoundary{ProjectTaskAuthority: f.projects.Tasks, repository: f.repo}
	f.projects.Tasks = boundary
	projectPath := "/api/v1/projects/" + string(f.project.ID)
	requireReply(t, f.call(t, "POST", projectPath+"/team/squad", "gate-squad", map[string]any{
		"name": "gate", "body": ports.SquadConfig{Leader: "fixture", Members: []ports.PrincipalID{"fixture"}}}), "")
	template := ports.TeamTemplate{Squad: ports.TeamRef{Name: "gate", Revision: 1}, Stages: []ports.TeamStage{
		{Stage: ports.IssueDevelop, Assignee: "fixture", Gate: ports.GatePassed},
		{Stage: ports.IssueReview, Assignee: "fixture", Gate: ports.GatePassed, ReturnTo: ports.IssueDevelop},
		{Stage: ports.IssueArchived, Gate: ports.GateHandoff},
	}}
	requireReply(t, f.call(t, "POST", projectPath+"/team/workflow", "gate-flow", map[string]any{"name": "gate", "body": template}), "")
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
	project := func(ready bool) *presentation.SurfaceAcceptance {
		row := decode[presentation.TaskSurface](t, call("GET", taskPath, "", nil)).Task
		if row.Product == nil || row.Product.ContinuationReady != ready {
			t.Fatalf("browser continuation readiness=%v, want %t", row.Product, ready)
		}
		return row.Acceptance
	}
	old := project(false)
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
	workflow := path + "/workflow"
	workflowRev := issue.Revision
	requireReply(t, f.call(t, "POST", workflow, "adopt-gate", map[string]any{"action": "adopt", "expected_revision": workflowRev,
		"template": ports.TeamRef{Name: "gate", Revision: 1}}), "")
	workflowRev++
	patch := map[string]any{"revision": workflowRev, "patch": map[string]any{
		"title": "Edited workflow issue", "objective": "Preserve the current assignment", "stage": "development",
		"priority": "high", "due": "2026-12-21", "labels": []string{"fixture"},
	}}
	edited := f.call(t, "PATCH", path, "managed-edit", patch)
	requireReply(t, edited, "")
	editedIssue := decode[ports.Issue](t, edited.Data)
	if editedIssue.Title != "Edited workflow issue" || editedIssue.Stage != ports.IssueDevelop || editedIssue.Priority != "high" {
		t.Fatalf("ordinary edit changed workflow state: %+v", editedIssue)
	}
	workflowRev++
	requireReply(t, f.call(t, "PATCH", path, "managed-stage-change", map[string]any{
		"revision": workflowRev, "patch": map[string]any{"stage": "archived"},
	}), ports.ErrForbidden)
	requireReply(t, f.call(t, "POST", path+"/assignments", "managed-assignment-change", map[string]any{
		"revision": workflowRev, "reason": "Bypass workflow",
	}), ports.ErrForbidden)
	target := ports.TeamTaskTarget{TaskID: taskOne}
	advance := func(key string, product ports.ProductID, want ports.ErrorCode) {
		t.Helper()
		requireReply(t, f.call(t, "POST", workflow, key, map[string]any{"action": "advance", "expected_revision": workflowRev,
			"target": target, "product_id": product, "reason": "Pass the product gate"}), want)
		if want == "" {
			workflowRev++
		}
	}
	continueFrom := func(key string, binding *presentation.SurfaceAcceptance, want ports.ErrorCode) ports.DispatchReceipt {
		t.Helper()
		reply := f.call(t, "POST", path+"/dispatches", key, map[string]any{"expected_revision": workflowRev, "repo": "demo",
			"purpose": "Continue with the accepted product", "spec": map[string]any{"worker_contract": map[string]any{"scope": "Fixture only"}},
			"continuation": ports.Continuation{Target: target, Run: binding.Run, Product: binding.Product, Material: "Add the final section"}})
		requireReply(t, reply, want)
		if want != "" {
			return ports.DispatchReceipt{}
		}
		workflowRev++
		return decode[ports.DispatchReceipt](t, reply.Data)
	}
	advance("gate-pending-old", old.Product, ports.ErrChecksRequired)
	continueFrom("continue-pending-old", old, ports.ErrChecksRequired)
	f.app.Journal = &lostNativeDecisionReceipt{RequestJournal: f.journal}
	accept("accepted-old", old, ports.ErrRequestUnresolved)
	f.app.Journal = f.journal
	project(true) // Native acceptance was already recorded even though its response was lost.
	accept("accepted-old", old, "")
	project(true)
	advance("gate-old", old.Product, "")
	queued := continueFrom("continue-old", old, "")
	var retained ports.ProjectDispatchIntent
	must(t, f.projects.Repository.Read(f.ctx, func(tx ports.ProjectReadTx) error {
		var err error
		retained, err = tx.Dispatch(queued.ID)
		return err
	}))
	if retained.Continuation == nil || retained.Continuation.InputRevision == nil || *retained.Continuation.InputRevision != 1 ||
		retained.Continuation.InputSHA == "" || retained.Continuation.InputSHA != *row.Product.InputSHA256 {
		t.Fatalf("continuation lost the product's covered supplement: %+v", retained.Continuation)
	}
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
	principal := f.cfg.Principals["fixture"]
	dispatchCtx := auth.WithPrincipal(f.ctx, principal)
	stale, err := f.projects.DispatchProjectIntent(dispatchCtx, queued.ID)
	must(t, err)
	if stale.State != ports.DispatchDenied || stale.Failure != ports.ErrStaleRequest || boundary.submits != 0 {
		t.Fatalf("stale continuation reached the native submit boundary: %+v", stale)
	}
	accept("stale-page", old, ports.ErrProductChanged)
	current := project(false)
	if current == nil || current.Run != runTwo || current.Product != newProduct.ID {
		t.Fatalf("new product projection: %+v", current)
	}
	advance("gate-stale-old", old.Product, ports.ErrChecksRequired)
	advance("gate-pending-new", current.Product, ports.ErrChecksRequired)
	continueFrom("continue-stale-old", old, ports.ErrStaleRequest)
	continueFrom("continue-pending-new", current, ports.ErrChecksRequired)
	accept("accepted-new", current, "")
	project(true)
	advance("gate-new", current.Product, "")
	queued = continueFrom("continue-new", current, "")
	dispatched, err := f.projects.DispatchProjectIntent(dispatchCtx, queued.ID)
	must(t, err)
	if dispatched.State != ports.DispatchAccepted || dispatched.Root != taskTwo || boundary.submits != 1 {
		t.Fatalf("current continuation did not submit once: %+v", dispatched)
	}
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

func TestCollaborationDeliveryTaskActionSettlementAndCurrentVisibility(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	issue, _ := deliveryStandalone(t, f, "blocked")
	operator := auth.LocalCaller()
	_, err := f.projects.SetProjectMember(f.ctx, operator, "allow-peer-reader", ports.ProjectMembership{
		Project: f.project.ID, Principal: f.other.Name, Role: ports.ProjectMember, Active: true,
	})
	must(t, err)
	path := "/api/v1/issues/" + string(issue.ID)
	action := path + "/tasks/" + string(taskOne) + "/actions"
	body := func(text string) map[string]any {
		return map[string]any{"operation": "input_add", "arguments": map[string]string{"text": text}}
	}
	original := f.projects.Repository
	f.projects.Repository = rollbackPreviewWrite{original}
	requireReply(t, f.call(t, "POST", action, "durable-input", body("Original reviewer material")), ports.ErrRequestUnresolved)
	inputs, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if len(inputs) != 1 {
		t.Fatalf("native append count before recovery: %d", len(inputs))
	}
	reopened, err := sqlite.OpenProjects(f.ctx, f.path, "local", false)
	must(t, err)
	defer reopened.Close()
	f.projects.Repository = reopened
	requireReply(t, f.call(t, "POST", action, "durable-input", body("Changed material")), ports.ErrRequestConflict)
	for range 2 {
		replayed := f.call(t, "POST", action, "durable-input", body("Original reviewer material"))
		requireReply(t, replayed, "")
		if effect := decode[ports.IssueTaskEffect](t, replayed.Data); effect.Revision == nil || *effect.Revision != 1 || effect.Root != taskOne {
			t.Fatalf("wrong replay receipt: %+v", effect)
		}
	}
	inputs, err = f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if len(inputs) != 1 {
		t.Fatalf("replay appended %d native inputs", len(inputs))
	}
	observe := func(token string, visible bool) {
		t.Helper()
		r := f.call(t, "GET", path+"/timeline", "", nil, token)
		requireReply(t, r, "")
		count := 0
		for _, event := range decode[ports.ProjectPage[ports.IssueEvent]](t, r.Data).Items {
			if event.Kind != "issue.task_input_add" {
				continue
			}
			count++
			if (event.Effect != nil) != visible || event.Effect != nil && (event.Effect.Task != taskOne || event.Effect.Revision == nil) {
				t.Fatalf("unexpected effect projection: %+v", event.Effect)
			}
		}
		if count != 1 {
			t.Fatalf("expected one collaboration event, got %d", count)
		}
	}
	actor := f.cfg.Principals["fixture"]
	observe(actor.Token, true)
	observe(f.other.Token, true)
	revoked := actor
	revoked.Repos = nil
	f.cfg.Principals[actor.Name] = revoked
	observe(actor.Token, false)
	requireReply(t, f.call(t, "POST", action, "durable-input", body("Original reviewer material")), ports.ErrNotFound)
	observe(f.other.Token, true)
}

func TestCollaborationDeliveryStandaloneRepairResumesOriginalContract(t *testing.T) {
	for _, mode := range []string{"success", "lost_response", "never_issued"} {
		t.Run(mode, func(t *testing.T) { deliveryRepair(t, mode) })
	}
}

type interruptedTeamRepair struct {
	application.NativeTeamTasks
	absent bool
}

func (n interruptedTeamRepair) ResumeTeamRepair(ctx context.Context, c ports.Caller, key ports.RequestKey, r ports.GraphRepair) (ports.TeamRepairResume, error) {
	if !n.absent {
		result, err := n.NativeTeamTasks.ResumeTeamRepair(ctx, c, key, r)
		if err != nil {
			return result, err
		}
	}
	return ports.TeamRepairResume{}, contract.Error(ports.ErrRequestUnresolved, nil)
}

func deliveryRepair(t *testing.T, mode string) {
	f := newIssueWorkbench(t, newLocal(t))
	f.projects.LegacyBusiness = true
	issue, row := deliveryStandalone(t, f, "blocked")
	native := application.NativeProjectTasks{Backend: f.app, Authorizer: f.app.Authorization, Queries: f.queries, Commands: f.app}
	tasks := application.NativeTeamTasks{NativeProjectTasks: native, Queries: f.queries}
	f.projects.TeamTasks = tasks
	if mode != "success" {
		f.projects.TeamTasks = interruptedTeamRepair{NativeTeamTasks: tasks, absent: mode == "never_issued"}
	}
	f.app.Worktrees = repairWorktree{}
	launches := 0
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		if p.Kind != ports.RunResume || p.Frozen.Digest != row.Spec.Digest || p.Task.ID != row.Summary.Task.ID {
			t.Fatalf("repair changed native task/contract: %+v", p)
		}
		launches++
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	projectPath := "/api/v1/projects/" + string(f.project.ID)
	_, err := f.projects.SetProjectMember(f.ctx, auth.LocalCaller(), "repair-member", ports.ProjectMembership{
		Project: f.project.ID, Principal: f.other.Name, Active: true, Role: ports.ProjectAdmin})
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
	inbox := f.call(t, "GET", "/api/v1/me/inbox?kind=repair", "", nil)
	requireReply(t, inbox, "")
	items := decode[ports.ProjectPage[ports.IssueInboxItem]](t, inbox.Data).Items
	if len(items) != 1 || items[0].Repair == nil || items[0].Repair.Request.Reason != "Correct the report appendix" {
		t.Fatalf("pending repair was not visible as a proposal: %+v", items)
	}
	approveRevision := issue.Revision + 3
	if mode == "success" {
		gate := &workflowTaskVisibility{ProjectTaskAuthority: f.projects.Tasks, denied: true}
		f.projects.Tasks = gate
		handoff := func(key, reason string) envelope.Result {
			return replyFrom(t, f.handler, act(key, approveRevision, "handoff", map[string]any{
				"to": f.other.Name, "reason": reason,
			}))
		}
		first := handoff("handoff-with-repair", "Transfer the review")
		requireReply(t, first, "")
		if flow := decode[ports.IssueWorkflow](t, first.Data); flow.Repair != nil || flow.Assignee != f.other.Name {
			t.Fatalf("handoff disclosed an unauthorized repair: %+v", flow)
		}
		gate.denied = false
		replay := handoff("handoff-with-repair", "Transfer the review")
		requireReply(t, replay, "")
		if flow := decode[ports.IssueWorkflow](t, replay.Data); flow.Repair == nil || flow.Repair.Key != "proposal" {
			t.Fatalf("same-key retry lost the historical proposal: %+v", flow)
		}
		gate.denied = true
		redacted := handoff("handoff-with-repair", "Transfer the review")
		requireReply(t, redacted, "")
		if flow := decode[ports.IssueWorkflow](t, redacted.Data); flow.Repair != nil {
			t.Fatalf("same-key retry disclosed a revoked proposal: %+v", flow)
		}
		requireReply(t, handoff("handoff-with-repair", "Different decision"), ports.ErrRequestConflict)
		gate.denied = false
		approverInbox := f.call(t, "GET", "/api/v1/me/inbox?kind=repair", "", nil)
		requireReply(t, approverInbox, "")
		if got := decode[ports.ProjectPage[ports.IssueInboxItem]](t, approverInbox.Data).Items; len(got) != 1 || got[0].Repair == nil {
			t.Fatalf("task owner lost approval after handoff: %+v", got)
		}
		assigneeInbox := f.call(t, "GET", "/api/v1/me/inbox?kind=repair", "", nil, f.other.Token)
		requireReply(t, assigneeInbox, "")
		for _, item := range decode[ports.ProjectPage[ports.IssueInboxItem]](t, assigneeInbox.Data).Items {
			if item.Repair != nil {
				t.Fatalf("assignee without approval authority received the proposal as a todo: %+v", item)
			}
		}
		approveRevision++
	}
	approve := func() *http.Request {
		return act("approve", approveRevision, "apply_repair", map[string]any{"reason": "Return to development"})
	}
	got := replyFrom(t, f.handler, approve())
	var results [][]byte
	if mode == "success" {
		requireReply(t, got, "")
		results = [][]byte{got.Data, replyFrom(t, f.handler, approve()).Data}
	} else {
		requireReply(t, got, ports.ErrRequestUnresolved)
		_, err := f.projects.SetProjectMember(f.ctx, auth.LocalCaller(), "revoke-approver", ports.ProjectMembership{
			Project: f.project.ID, Principal: "fixture", Role: ports.ProjectAdmin, Active: false})
		must(t, err)
		must(t, sqlite.DrainProjects(f.ctx, f.path, "local"))
		if err := sqlite.DowngradeProjects(f.ctx, f.path, "local", false); err == nil {
			t.Fatal("drain discarded a pending repair")
		}
		newOwner := auth.NetworkCaller(f.other, ports.OriginREST, ports.LocalAuthority)
		adminInbox := f.call(t, "GET", "/api/v1/me/inbox?kind=repair", "", nil, f.other.Token)
		requireReply(t, adminInbox, "")
		if got := decode[ports.ProjectPage[ports.IssueInboxItem]](t, adminInbox.Data).Items; len(got) != 1 || !got[0].Repair.AwaitingReceipt() {
			t.Fatalf("reconciliation did not appear for the current administrator: %+v", got)
		}
		current, err := f.projects.AuthorizeIssue(auth.WithPrincipal(f.ctx, f.other), newOwner, issue.ID, ports.IssueWrite)
		must(t, err)
		body := map[string]any{"action": "reconcile_repair", "expected_revision": current.Revision, "reason": "Reconcile previous approval"}
		requireReply(t, f.call(t, "POST", path, "revoked-reconcile", body), ports.ErrNotFound)
		reconciled := f.call(t, "POST", path, "reconcile", body, f.other.Token)
		requireReply(t, reconciled, "")
		results = [][]byte{reconciled.Data, f.call(t, "POST", path, "reconcile", body, f.other.Token).Data}
	}
	for _, result := range results {
		flow := decode[ports.IssueWorkflow](t, result)
		if mode == "never_issued" {
			if flow.Repair == nil || !flow.Repair.Cancelled || flow.Repair.Resume != nil || launches != 0 {
				t.Fatalf("unissued repair was not cancelled without effects: %+v", flow)
			}
			continue
		}
		if flow.Stage != ports.IssueDevelop || flow.Assignee != f.other.Name || flow.Repair == nil || flow.Repair.Resume == nil ||
			flow.Repair.Resume.Run == nil || *flow.Repair.Resume.Run == runOne || flow.Repair.Resume.InputRevision != 1 || launches != 1 {
			t.Fatalf("repair did not return with a single native receipt: %+v (launches=%d)", flow, launches)
		}
	}
	if mode == "success" {
		must(t, sqlite.DrainProjects(f.ctx, f.path, "local"))
	}
	must(t, sqlite.DowngradeProjects(f.ctx, f.path, "local", false))

	inputs, err := f.store.StoredInputs(f.ctx, taskOne)
	must(t, err)
	if mode == "never_issued" {
		if len(inputs) != 0 {
			t.Fatalf("read-only reconciliation wrote inputs: %+v", inputs)
		}
		return
	}
	if len(inputs) != 1 || !strings.Contains(inputs[0].Text, string(row.Product.ID)) || !strings.Contains(inputs[0].Text, "Correct the report appendix") {
		t.Fatalf("repair input not bound or duplicated: %+v", inputs)
	}
}
