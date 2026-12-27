package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type workbenchFixture struct {
	*localFixture
	projects *application.Projects
	project  ports.Project
	handler  http.Handler
	other    auth.Principal
}

func newIssueWorkbench(t *testing.T, f *localFixture) workbenchFixture {
	t.Helper()
	store := initProjects(t, f, "local")
	t.Cleanup(func() { must(t, store.Close()) })
	a := &application.Projects{Repository: store, Tasks: application.NativeProjectTasks{
		Authorizer: f.gw.Backend.Authorizer, Backend: f.app,
		Reload: func(ctx context.Context, c ports.Caller) (context.Context, error) {
			p := f.cfg.Principals[c.Principal]
			return auth.WithPrincipal(ctx, p), nil
		},
	}}
	bindProjectCapabilities(f.gw, a)
	operator := f.cfg.Principals["fixture"]
	operator.Personal = true
	f.cfg.Principals[operator.Name] = operator
	other := operator
	other.Name, other.Token = "other-tenant", "synthetic-other-credential"
	f.cfg.Principals[other.Name] = other
	service := operator
	service.Name, service.Token, service.Personal = "bot", "synthetic-bot-credential", false
	f.cfg.Principals[service.Name] = service
	f.cfg.AllowedOrigins = map[string]bool{"https://fixture.invalid": true}
	must(t, host.EnrollProjects(f.ctx, store, f.cfg))
	project, err := a.DefaultLocalProject(f.ctx, auth.LocalCaller(), []ports.RepoAlias{"demo"})
	must(t, err)
	_, err = a.SetProjectMember(f.ctx, auth.LocalCaller(), "enroll-fixture", ports.ProjectMembership{
		Project: project.ID, Principal: operator.Name, Role: ports.ProjectAdmin, Active: true,
	})
	must(t, err)
	return workbenchFixture{localFixture: f, projects: a, project: project, other: other, handler: f.handler()}
}

func (f workbenchFixture) call(t *testing.T, method, path, key string, body any, token ...string) envelope.Result {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		must(t, err)
	}
	r := request(f.ctx, method, path, string(raw), key)
	if len(token) != 0 {
		r.Header.Set("Authorization", "Bearer "+token[0])
	}
	return replyFrom(t, f.handler, r)
}

type issueTaskPagingQueries struct {
	ports.TaskQueries
	traceCursors    []ports.EventID
	evidenceCursors []*int64
}

func (q *issueTaskPagingQueries) Trace(ctx context.Context, c ports.Caller, req ports.TraceRequest) (ports.TraceView, error) {
	if req.InputReceipts && req.Cursor != nil {
		q.traceCursors = append(q.traceCursors, *req.Cursor)
	}
	return q.TaskQueries.Trace(ctx, c, req)
}

func (q *issueTaskPagingQueries) Evidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	q.evidenceCursors = append(q.evidenceCursors, req.Cursor)
	return q.TaskQueries.Evidence(ctx, c, req)
}

func TestIssueTaskReadMCPPaging(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	f.seed(t, taskOne, "", f.repo)
	queries := &issueTaskPagingQueries{TaskQueries: f.queries}
	f.gw.Backend.Queries = queries
	created := f.call(t, http.MethodPost, "/api/v1/issues", "paging-issue", map[string]any{
		"project_id": f.project.ID, "title": "Paged task evidence", "objective": "Read later pages",
	})
	requireReply(t, created, "")
	issue := decode[ports.Issue](t, created.Data)
	requireReply(t, f.call(t, http.MethodPost, "/api/v1/issues/"+string(issue.ID)+"/task-links", "paging-link", map[string]any{
		"revision": issue.Revision, "task_id": taskOne, "purpose": "Fixture",
	}), "")
	requireReply(t, f.call(t, http.MethodPost, taskPath(taskOne)+"/inputs", "paging-input", map[string]any{"text": "Read input receipts"}), "")

	for _, op := range []ports.Operation{ports.OpTaskSurface, ports.OpEvidence} {
		t.Run(string(op), func(t *testing.T) {
			args := map[string]any{"issue_id": issue.ID, "root_task_id": taskOne, "operation": op}
			if op == ports.OpEvidence {
				args["section"] = ports.EvidenceTimeline
			}
			read := func() envelope.Result {
				return workflowMCP(t, f.localFixture, f.handler, "ato_issue_task_read", args)
			}
			requireReply(t, read(), "")
			args["cursor"] = "20"
			requireReply(t, read(), "")
			for _, invalid := range []string{"twenty", "-1", "9223372036854775808"} {
				args["cursor"] = invalid
				requireReply(t, read(), ports.ErrUsage)
			}
		})
	}
	if len(queries.traceCursors) != 2 || queries.traceCursors[0] != 0 || queries.traceCursors[1] != 20 {
		t.Fatalf("task details trace cursors: %v", queries.traceCursors)
	}
	if len(queries.evidenceCursors) != 2 || queries.evidenceCursors[0] != nil ||
		queries.evidenceCursors[1] == nil || *queries.evidenceCursors[1] != 20 {
		t.Fatalf("execution timeline did not receive the omitted cursor and cursor 20: %v", queries.evidenceCursors)
	}
	for _, tool := range []string{"ato_task_surface", "ato_evidence"} {
		args := map[string]any{"task_id": taskOne, "cursor": "20"}
		if tool == "ato_task_surface" {
			args["details"] = true
		} else {
			args["section"] = ports.EvidenceTimeline
		}
		requireReply(t, workflowMCP(t, f.localFixture, f.handler, tool, args), ports.ErrUsage)
	}
}

type workbenchProduct struct {
	ports.ChildBackend
	artifact ports.DependencyProduct
}

func (b workbenchProduct) QueryChild(_ context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	run := ports.RunBinding{Task: ex.Child.Task, RunID: b.artifact.RunID}
	return ports.ChildReport{State: "verified", Run: &ports.RunRecord{Binding: run, State: ports.RunSettled},
		Product: &ports.Product{ID: b.artifact.ProductID, Run: run, Base: ex.Frozen.Base}}, nil
}

func (b workbenchProduct) ExportChild(context.Context, ports.ChildExecution) (ports.DependencyProduct, error) {
	return b.artifact, nil
}

func TestIssueWorkbenchDraftDispatchAndGraphAcrossSurfaces(t *testing.T) {
	local := newLocal(t)
	codec, raw := configureAdmission(t, local)
	must(t, sqlite.InitializeParents(local.ctx, local.path))
	parents, err := sqlite.OpenParents(local.ctx, local.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, parents.Close()) })
	trust := host.LocalTrust{Rows: local.store, Parents: parents, Repos: local.queries.Repos}
	local.app.Authorization, local.queries.Auth, local.gw.Backend.Authorizer = trust, trust, trust
	commands := &application.ParentCommands{Local: local.app, Service: parent.Service{Authority: parents, Auth: trust},
		Engine: &parent.Engine{Authority: parents, LocalLeases: parents}}
	local.app.Parent, local.queries.Parent = commands, commands
	f := newIssueWorkbench(t, local)
	spec := decode[map[string]json.RawMessage](t, raw)
	delete(spec, "worktree")
	spec["max_parallel"] = json.RawMessage("2")
	spec["children"], err = json.Marshal([]any{
		map[string]any{"child_key": "api", "depends_on": []string{}, "worker_contract": spec["worker_contract"]},
		map[string]any{"child_key": "consumer-a", "depends_on": []string{"api"}, "worker_contract": spec["worker_contract"]},
		map[string]any{"child_key": "consumer-b", "depends_on": []string{"api"}, "worker_contract": spec["worker_contract"]},
	})
	must(t, err)
	frozen, err := json.Marshal(spec)
	must(t, err)
	templatePath := "/api/v1/projects/" + string(f.project.ID) + "/templates"
	templateReply := f.call(t, "POST", templatePath, "create-template", map[string]any{"template": ports.IssueTemplate{
		Name: "API migration", Objective: "Migrate two consumers.", Repository: "demo", Spec: frozen,
	}})
	requireReply(t, templateReply, "")
	template := decode[ports.IssueTemplate](t, templateReply.Data)
	updated := template
	updated.Objective = "A different release."
	requireReply(t, f.call(t, "POST", templatePath, "new-template-version", map[string]any{"template": updated}), "")
	draft := ports.Draft{Project: f.project.ID, Template: template.ID, Version: template.Version, Source: "private source",
		Messages: []ports.DraftMessage{{ID: "chosen", Text: "Keep the optional field."}, {ID: "private", Text: "private deliberation"}}}
	saved := f.call(t, "POST", "/api/v1/me/drafts", "save-draft", map[string]any{"draft": draft})
	requireReply(t, saved, "")
	draft = decode[ports.Draft](t, saved.Data)
	if draft.Objective != template.Objective || draft.Title != template.Name || draft.Repository != "demo" {
		t.Fatal(draft)
	}
	copied := draft
	copied.Title = "My editable draft"
	requireReply(t, f.call(t, "POST", "/api/v1/me/drafts", "edit-draft", map[string]any{"draft": copied}), "")
	conflict := f.call(t, "POST", "/api/v1/me/drafts", "stale-edit", map[string]any{"draft": copied})
	requireReply(t, conflict, ports.ErrStaleRequest)
	path := "/api/v1/me/drafts/" + draft.ID + "/publish"
	requireReply(t, f.call(t, "POST", path, "bad-selection", map[string]any{"revision": 2, "selected": []string{"other"}}), ports.ErrUsage)
	requireReply(t, f.call(t, "POST", path, "foreign-draft", map[string]any{"revision": 2}, f.other.Token), ports.ErrNotFound)
	publish := map[string]any{"revision": 2, "selected": []string{"chosen"}, "dispatch": true}
	first := f.call(t, "POST", path, "publish", publish)
	requireReply(t, first, "")
	replay := f.call(t, "POST", path, "publish", publish)
	requireReply(t, replay, "")
	if !bytes.Equal(first.Data, replay.Data) || strings.Contains(string(first.Data), "private") {
		t.Fatalf("private draft replay: %s / %s", first.Data, replay.Data)
	}
	result := decode[application.PublishDraftResult](t, first.Data)
	if !strings.Contains(result.Issue.Objective, "Keep the optional field.") || result.Dispatch.State != ports.DispatchPending {
		t.Fatalf("incorrect publish result: %s", first.Data)
	}
	settled, err := f.projects.DispatchProjectIntent(f.ctx, result.Dispatch.ID)
	must(t, err)
	if settled.State != ports.DispatchAccepted {
		t.Fatal(settled)
	}
	repeated, err := f.projects.DispatchProjectIntent(f.ctx, result.Dispatch.ID)
	must(t, err)
	if repeated != settled {
		t.Fatalf("dispatch replay: %+v / %+v", settled, repeated)
	}
	issuePath := "/api/v1/issues/" + string(result.Issue.ID)
	taskPath := issuePath + "/tasks/" + string(settled.Root)
	got := f.call(t, "GET", taskPath, "", nil)
	requireReply(t, got, "")
	view := decode[presentation.TaskSurface](t, got.Data)
	if len(view.Edges) != 5 || len(view.Members) != 4 || view.Task.ID != settled.Root {
		t.Fatalf("missing native DAG: %s", got.Data)
	}
	if view.Edges[3].From != view.Edges[4].From {
		t.Fatalf("missing parallel fan-out: %+v", view.Edges)
	}
	requireReply(t, f.call(t, "GET", taskPath, "", nil, f.other.Token), ports.ErrNotFound)
	requireReply(t, f.call(t, "POST", taskPath+"/actions", "invalid-target", map[string]any{
		"operation": "resume", "child_task_id": taskTwo, "arguments": map[string]any{},
	}), ports.ErrNotFound)
	// A synthetic execution witness drives the real QA command and DAG
	// transition. Sending it with a superseded product cannot approve it.
	dag, err := parents.Parent(f.ctx, settled.Root)
	must(t, err)
	member := dag.Final
	product := workbenchProduct{artifact: ports.DependencyProduct{
		TaskID: member.Task.ID, RunID: runOne, Generation: member.Generation,
		ProductID: ports.ProductID("product-" + strings.Repeat("a", 64)),
		Commit:    ports.GitOID(strings.Repeat("b", 40)), Tree: ports.GitOID(strings.Repeat("c", 40)),
	}}
	doc := parentCheckpoint(t, dag.Document)
	final := doc["nodes"].(map[string]any)[parent.Final].(map[string]any)
	final["state"], final["run_id"] = "awaiting_acceptance", runOne
	final["manifest"] = map[string]any{"base_commit": dag.Definition.Spec.Base}
	final["artifact"] = map[string]any{"task_id": member.Task.ID, "run_id": runOne, "generation": member.Generation,
		"product_id": product.artifact.ProductID, "commit": product.artifact.Commit, "tree": product.artifact.Tree}
	next := dag
	next.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, parents.SaveTransition(f.ctx, ports.ParentTransition{Before: dag, After: next}))
	commands.Engine.Backend = product
	got = f.call(t, "GET", taskPath, "", nil)
	requireReply(t, got, "")
	view = decode[presentation.TaskSurface](t, got.Data)
	decision := view.Members[len(view.Members)-1].Acceptance
	if decision == nil || decision.Product != product.artifact.ProductID || decision.Occurrence == "" {
		t.Fatalf("missing versioned acceptance: %s", got.Data)
	}
	accept := func(key string, product ports.ProductID, tokens ...string) envelope.Result {
		return f.call(t, "POST", taskPath+"/actions", key, map[string]any{"operation": "accept", "child_task_id": member.Task.ID,
			"arguments": map[string]any{"product_id": product, "run_id": decision.Run, "generation": decision.Generation,
				"input_sha256": decision.Input, "evidence": "Checked both callers."}}, tokens...)
	}
	requireReply(t, accept("other-cannot-accept", decision.Product, f.other.Token), ports.ErrNotFound)
	requireReply(t, accept("stale-product", ports.ProductID("product-"+strings.Repeat("d", 64))), ports.ErrProductChanged)
	args := map[string]any{"operation": "accept", "child_task_id": member.Task.ID,
		"arguments": map[string]any{"occurrence_id": decision.Occurrence, "evidence": "Checked both callers."}}
	requireReply(t, f.call(t, "POST", taskPath+"/actions", "qa-accept", args), "")
	requireReply(t, f.call(t, "POST", taskPath+"/actions", "qa-accept", args), "")
	dag, err = parents.Parent(f.ctx, settled.Root)
	must(t, err)
	if dag.Final.Approval == nil || dag.Final.Approval.ProductID != decision.Product || dag.Final.State != "passed" {
		t.Fatalf("acceptance did not settle on the original product: %+v", dag.Final)
	}

	timeline := f.call(t, "GET", issuePath+"/timeline", "", nil)
	requireReply(t, timeline, "")
	events := decode[ports.ProjectPage[ports.IssueEvent]](t, timeline.Data)
	count := 0
	for _, event := range events.Items {
		if event.Effect != nil && event.Effect.Action == ports.OpAccept {
			if event.Effect.Product != decision.Product || event.Effect.Task != member.Task.ID {
				t.Fatal(event.Effect)
			}
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected one acceptance event after replay, got %d", count)
	}
	var output bytes.Buffer
	code := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &output, Err: &output}, []string{"project", "call", "issue-find", fmt.Sprintf(`{"project_id":%q}`, f.project.ID)})
	if code != 0 || !strings.Contains(output.String(), string(result.Issue.ID)) {
		t.Fatalf("CLI %d: %s", code, &output)
	}
	mcp := request(f.ctx, "POST", "/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ato_issue_get","arguments":{"issue_id":%q}}}`, result.Issue.ID), "")
	mcp.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, mcp)
	rpc := decode[struct {
		Result struct{ Content []struct{ Text string } }
	}](t, w.Body.Bytes())
	if w.Code != 200 || len(rpc.Result.Content) != 1 || !strings.Contains(rpc.Result.Content[0].Text, "Keep the optional field.") {
		t.Fatalf("MCP %d: %s", w.Code, w.Body)
	}
}

func TestIssueWorkbenchSessionAttachmentsBatchAndRevocation(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	newIssue := f.call(t, "POST", "/api/v1/issues", "issue", map[string]any{"project_id": f.project.ID, "title": "Private migration", "objective": "Update callers"})
	requireReply(t, newIssue, "")
	issue := decode[ports.Issue](t, newIssue.Data)
	path := "/api/v1/issues/" + string(issue.ID)
	issueLink := "/workbench?issue=" + string(issue.ID)
	origin := "https://fixture.invalid"
	browser := func(method, path, from, contentType, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		if from != "" {
			r.Header.Set("Origin", from)
		}
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	login := func(name ports.PrincipalID) *httptest.ResponseRecorder {
		return browser("POST", "/workbench", origin, "application/x-www-form-urlencoded",
			url.Values{"action": {"login"}, "credential": {f.cfg.Principals[name].Token}, "issue_id": {string(issue.ID)}}.Encode(), nil)
	}
	if w := browser("GET", issueLink, "", "", "", nil); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `name="issue_id" value="`+string(issue.ID)+`"`) ||
		strings.Contains(w.Body.String(), issue.Title) {
		t.Fatalf("unauthenticated issue link: %d %s", w.Code, w.Body)
	}
	if w := login("bot"); w.Code != 401 {
		t.Fatalf("service login: %d", w.Code)
	}
	w := login("fixture")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != issueLink || len(w.Result().Cookies()) != 1 {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	cookie := w.Result().Cookies()[0]
	if !cookie.HttpOnly || !cookie.Secure || cookie.Path != "/" {
		t.Fatalf("cookie: %+v", cookie)
	}
	w = browser("GET", w.Header().Get("Location"), "", "", "", cookie)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), issue.Title) ||
		!strings.Contains(w.Body.String(), issue.Objective) || strings.Contains(w.Body.String(), "<script") {
		t.Fatalf("browser issue context: %d %s", w.Code, w.Body)
	}
	otherLogin := login(f.other.Name)
	if otherLogin.Code != http.StatusSeeOther || len(otherLogin.Result().Cookies()) != 1 {
		t.Fatalf("other tenant login: %d %s", otherLogin.Code, otherLogin.Body)
	}
	if w := browser("GET", issueLink, "", "", "", otherLogin.Result().Cookies()[0]); w.Code != http.StatusNotFound ||
		strings.Contains(w.Body.String(), issue.Title) {
		t.Fatalf("issue context escaped its tenant: %d %s", w.Code, w.Body)
	}
	if w = browser("POST", "/workbench"+path+"/comments", "https://other.invalid", "application/json", `{}`, cookie); w.Code != 403 {
		t.Fatalf("cross-origin write: %d", w.Code)
	}
	comment := map[string]any{"revision": 1, "text": "Verify the API", "mentions": []string{"fixture"},
		"attachments": []ports.Attachment{{Name: "Acceptance notes", Text: "<immutable sample>"}}}
	commented := f.call(t, "POST", path+"/comments", "comment", comment)
	requireReply(t, commented, "")
	event := decode[ports.IssueEvent](t, commented.Data)
	file := event.Comment.Attachments[0]
	attachmentPath := path + "/attachments/" + file.ID
	requireReply(t, f.call(t, "GET", attachmentPath, "", nil, f.other.Token), ports.ErrNotFound)
	requireReply(t, f.call(t, "GET", path+"?issue_id=other", "", nil), ports.ErrUsage)
	if file.Text != "" || file.Digest != contract.SHA256([]byte("<immutable sample>")) {
		t.Fatal(file)
	}
	w = browser("GET", "/workbench"+attachmentPath, "", "", "", cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `\u003cimmutable sample\u003e`) {
		t.Fatalf("browser did not retrieve attachment: %d %s", w.Code, w.Body)
	}
	inbox := f.call(t, "GET", "/api/v1/me/inbox?kind=mention", "", nil)
	requireReply(t, inbox, "")
	if len(decode[ports.ProjectPage[ports.IssueInboxItem]](t, inbox.Data).Items) != 1 {
		t.Fatal(string(inbox.Data))
	}
	requireReply(t, f.call(t, "POST", "/api/v1/me/inbox/snooze", "snooze", map[string]any{"issue_id": issue.ID, "until": time.Now().Add(time.Hour)}), "")
	inbox = f.call(t, "GET", "/api/v1/me/inbox?kind=mention", "", nil)
	requireReply(t, inbox, "")
	if len(decode[ports.ProjectPage[ports.IssueInboxItem]](t, inbox.Data).Items) != 0 {
		t.Fatal(string(inbox.Data))
	}
	patch := func(key string, rev int, id ports.IssueID) any {
		return map[string]any{"issue_id": id, "request_id": key, "revision": rev, "patch": map[string]any{"stage": "review"}}
	}
	batch := f.call(t, "POST", "/api/v1/issues/batch", "", map[string]any{"items": []any{
		patch("edit-first", 2, issue.ID), patch("stale-second", 1, issue.ID), patch("unknown", 1, "issue-unknown"),
	}})
	requireReply(t, batch, "")
	results := decode[[]envelope.Result](t, batch.Data)
	requireReply(t, results[0], "")
	requireReply(t, results[1], ports.ErrStaleRequest)
	requireReply(t, results[2], ports.ErrNotFound)
	if !strings.Contains(string(results[1].Data), "changed_fields") {
		t.Fatal(string(results[1].Data))
	}

	other := f.other.Name
	member := ports.ProjectMembership{Project: f.project.ID, Principal: other, Role: ports.ProjectGuest, Active: true}
	_, err := f.projects.SetProjectMember(f.ctx, auth.LocalCaller(), "invite-guest", member)
	must(t, err)
	requireReply(t, f.call(t, "GET", path, "", nil, f.other.Token), ports.ErrNotFound)
	requireReply(t, f.call(t, "POST", path+"/shares", "share-issue", map[string]any{"revision": 3, "principal": other, "active": true}), "")
	requireReply(t, f.call(t, "GET", attachmentPath, "", nil, f.other.Token), "")
	requireReply(t, f.call(t, "POST", path+"/comments", "guest-write", map[string]any{"revision": 4, "text": "guest write"}, f.other.Token), ports.ErrForbidden)
	subscriptionPath := path + "/subscription"
	requireReply(t, f.call(t, "GET", subscriptionPath+"/events", "", nil, f.other.Token), ports.ErrNotFound)
	for range 2 {
		subscription := f.call(t, "POST", subscriptionPath, "guest-subscribe", map[string]any{"active": true}, f.other.Token)
		requireReply(t, subscription, "")
		if !decode[ports.IssueSubscription](t, subscription.Data).Active {
			t.Fatalf("subscription was not enabled: %s", subscription.Data)
		}
	}
	requireReply(t, f.call(t, "GET", subscriptionPath+"/events", "", nil, f.other.Token), "")
	member.Active = false
	_, err = f.projects.SetProjectMember(f.ctx, auth.LocalCaller(), "remove-guest", member)
	must(t, err)
	requireReply(t, f.call(t, "GET", attachmentPath, "", nil, f.other.Token), ports.ErrNotFound)
	requireReply(t, f.call(t, "GET", subscriptionPath+"/events", "", nil, f.other.Token), ports.ErrNotFound)
	for _, path := range []string{"/api/v1/issues?search=Private", "/api/v1/me/inbox"} {
		got := f.call(t, "GET", path, "", nil, f.other.Token)
		requireReply(t, got, "")
		if strings.Contains(string(got.Data), string(issue.ID)) {
			t.Fatal(string(got.Data))
		}
	}
	admin := application.ProjectIdentityAdmin{Repository: f.projects.Repository}
	must(t, admin.Bind(f.ctx, ports.VerifiedIdentity{Issuer: "ato-config", Subject: "fixture"}, "fixture", false))
	if w = browser("GET", "/workbench"+attachmentPath, "", "", "", cookie); w.Code != 401 {
		t.Fatalf("revoked identity: %d", w.Code)
	}
}

func TestCollaborationDeliveryIssueSubscriptionCursorAndRevocation(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	member := ports.ProjectMembership{Project: f.project.ID, Principal: f.other.Name, Role: ports.ProjectGuest, Active: true}
	_, err := f.projects.SetProjectMember(f.ctx, auth.LocalCaller(), "invite-subscription-guest", member)
	must(t, err)
	created := f.call(t, "POST", "/api/v1/issues", "subscription-issue",
		map[string]any{"project_id": f.project.ID, "title": "Follow this issue", "objective": "Synthetic notification"})
	requireReply(t, created, "")
	issue := decode[ports.Issue](t, created.Data)
	path := "/api/v1/issues/" + string(issue.ID)
	requireReply(t, f.call(t, "POST", path+"/shares", "share-subscription-issue",
		map[string]any{"revision": 1, "principal": f.other.Name, "active": true}), "")
	endpoint := path + "/subscription"
	guest := func(method, path, key string, body any) envelope.Result {
		return f.call(t, method, path, key, body, f.other.Token)
	}
	requireReply(t, guest("GET", endpoint+"/events", "", nil), ports.ErrNotFound)
	active := map[string]bool{"active": true}
	for range 2 {
		requireReply(t, guest("POST", endpoint, "subscribe", active), "")
	}
	first := guest("GET", endpoint+"/events?limit=1", "", nil)
	requireReply(t, first, "")
	page := decode[ports.ProjectPage[ports.IssueEvent]](t, first.Data)
	if len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("missing subscription cursor: %+v", page)
	}
	resumed := guest("GET", endpoint+"/events?cursor="+url.QueryEscape(page.NextCursor), "", nil)
	requireReply(t, resumed, "")
	next := decode[ports.ProjectPage[ports.IssueEvent]](t, resumed.Data)
	for _, event := range next.Items {
		if event.Kind == page.Items[0].Kind {
			t.Fatalf("duplicate event after reconnect: %+v", next)
		}
	}
	requireReply(t, guest("POST", endpoint, "unsubscribe", map[string]bool{"active": false}), "")
	requireReply(t, guest("GET", endpoint+"/events", "", nil), ports.ErrNotFound)
	requireReply(t, guest("POST", endpoint, "subscribe-again", active), "")
	member.Active = false
	_, err = f.projects.SetProjectMember(f.ctx, auth.LocalCaller(), "revoke-subscription", member)
	must(t, err)
	requireReply(t, guest("GET", endpoint+"/events?cursor="+url.QueryEscape(next.NextCursor), "", nil), ports.ErrNotFound)
}
