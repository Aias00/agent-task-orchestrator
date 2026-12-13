package integrationtests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type taskSurfaceBackend struct {
	ports.ChildBackend
	f *localFixture
}

const taskBrowserFixtureOrigin = "https://fixture.invalid"

func signInTaskBrowser(t *testing.T, h http.Handler, path, token string) *http.Cookie {
	t.Helper()
	form := url.Values{"action": {"login"}, "credential": {token}}
	r := httptest.NewRequest(http.MethodPost, taskBrowserFixtureOrigin+path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", taskBrowserFixtureOrigin)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("browser login failed: %d", w.Code)
	}
	return cookies[0]
}

func readTaskBrowser(h http.Handler, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, taskBrowserFixtureOrigin+path, nil)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestTaskSurfaceResumedRunStartsWithoutStage(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	old := f.claim(t, taskOne, runOne)
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	stage := json.RawMessage(`{"stage_id":"verify","turn":3,"steps":[{"stage_id":"verify","step_id":"checks","state":"running","attempts":3}]}`)
	settled, err := f.store.SettleRun(f.ctx, ports.RunOutcome{Run: old, ExpectedRevision: row.Revision, State: "blocked", Stage: stage})
	must(t, err)
	previous, err := f.store.Run(f.ctx, settled.Binding.RunID)
	must(t, err)
	want := decode[map[string]any](t, stage)
	want["run_id"] = string(old.RunID)
	if got := decode[map[string]any](t, previous.Stage); !reflect.DeepEqual(got, want) {
		t.Fatalf("settled stage = %v, want %v", got, want)
	}
	row, err = f.store.Task(f.ctx, taskOne)
	must(t, err)
	prepared, err := f.store.PrepareRun(f.ctx, ports.RunPreparation{Task: row.Summary.Task, Frozen: row.Spec,
		RunID: runTwo, Kind: ports.RunResume, ExpectedRowRevision: row.Revision})
	must(t, err)
	identity, err := (platform.Inspector{}).Identify(f.ctx, os.Getpid())
	must(t, err)
	f.process.self = &identity
	current, err := f.store.ClaimRun(f.ctx, ports.RunClaim{TaskID: taskOne, RunID: runTwo, Identity: identity})
	must(t, err)

	operator := f.cfg.Principals["fixture"]
	operator.Personal = true
	f.cfg.Principals["fixture"] = operator
	f.cfg.AllowedOrigins = map[string]bool{taskBrowserFixtureOrigin: true}
	h := f.handler()
	path := presentation.TaskWebPath(taskOne)
	cookie := signInTaskBrowser(t, h, path, operator.Token)
	page := readTaskBrowser(h, path, cookie)
	body := page.Body.String()
	if page.Code != 200 || !strings.Contains(body, string(runTwo)) || !strings.Contains(body, "当前步骤未知") ||
		strings.Contains(body, "verify") || strings.Contains(body, "尝试 3") {
		t.Fatalf("resumed run inherited the previous stage: %d %s", page.Code, body)
	}
	if len(prepared.Stage) != 0 || len(current.Stage) != 0 {
		t.Fatal("storage returned the previous run's current stage")
	}
	stage = json.RawMessage(`{"stage_id":"implement","turn":1,"steps":[{"stage_id":"implement","step_id":"worker","state":"running","attempts":1}]}`)
	must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: current.Binding, Stage: stage}))
	page = readTaskBrowser(h, path, cookie)
	if page.Code != 200 || !strings.Contains(page.Body.String(), "implement · worker · 尝试 1") {
		t.Fatalf("first stage update did not appear on the resumed run: %d %s", page.Code, page.Body)
	}
}

func (b taskSurfaceBackend) QueryChild(ctx context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	_, run, err := b.f.store.WatchdogTarget(ctx, ex.Child.Task.ID)
	if err != nil {
		return ports.ChildReport{}, err
	}
	open := "open"
	questions, err := b.f.store.Questions(ctx, &ex.Child.Task.ID, &open)
	if err != nil {
		return ports.ChildReport{}, err
	}
	doc, err := contract.Encode(map[string]any{"open_questions": len(questions) != 0})
	return ports.ChildReport{State: "waiting_input", Run: run, Document: doc}, err
}

func TestTaskSurfaceParentQuestionAndPersonalResume(t *testing.T) {
	f := newLocal(t)
	p, before := seedParentGraph(t, f, []string{"left", "right"}, json.RawMessage(`[
		{"id":"left","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}},
		{"id":"right","depends_on":["left"],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
	]`))
	child := before.Children[0]
	id := child.Task.ID
	manifest := json.RawMessage(`{"base_commit":"fixture-base"}`)
	_, err := f.store.CreateChildTask(f.ctx, ports.TaskRecord{
		Summary: ports.TaskSummary{Task: child.Task}, Origin: ports.SubmissionOrigin{Kind: "child_task"},
		Spec:     ports.FrozenSpec{Document: json.RawMessage(`{"worker_contract":{"acceptance":[]}}`), Base: "fixture-base", Digest: "fixture-child"},
		Worktree: &ports.Worktree{Task: child.Task, Path: filepath.Join(f.root, string(id)), Ref: "ato/" + string(id), Base: "fixture-base"},
	}, ports.IntegrationManifest{Document: manifest, Base: "fixture-base", Digest: contract.SHA256(manifest)})
	must(t, err)
	fixtureSQL(t, f, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','settled',1)", runOne, id)
	fixtureSQL(t, f, "UPDATE tasks SET active_run_id=? WHERE id=?", runOne, id)
	openQuestion, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: id, Kind: "question", Text: "Keep <old> field?", Reason: "compatibility"}, nil)
	must(t, err)
	doc := parentCheckpoint(t, before.Document)
	doc["status"] = "waiting_input"
	member := doc["nodes"].(map[string]any)["left"].(map[string]any)
	member["state"], member["run_id"] = "waiting_input", runOne
	after := before
	after.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))

	trust := host.LocalTrust{Parents: p, Rows: f.store, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.queries.Auth, f.app.Authorization = trust, trust, trust
	commands := &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: p, Auth: trust},
		Engine: &parent.Engine{Authority: p, LocalLeases: p, Backend: taskSurfaceBackend{f: f}}}
	f.queries.Parent, f.app.Parent = commands, commands
	operator := f.cfg.Principals["fixture"]
	operator.Personal = true
	f.cfg.Principals["fixture"] = operator
	bot := operator
	bot.Name, bot.Token, bot.Personal = "bot", "synthetic-bot-token", false
	bot.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	f.cfg.Principals["bot"] = bot
	const origin = "https://fixture.invalid"
	f.cfg.AllowedOrigins = map[string]bool{origin: true}
	h := f.handler()

	r := request(f.ctx, "GET", "/api/v1/tasks/"+string(before.Task.ID)+"/surface", "", "")
	r.Header.Set("Authorization", "Bearer "+bot.Token)
	reply := replyFrom(t, h, r)
	requireReply(t, reply, "")
	view := decode[presentation.TaskSurface](t, reply.Data)
	mcp := request(f.ctx, "POST", "/mcp", fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ato_task_surface","arguments":{"task_id":%q}}}`, before.Task.ID), "")
	mcp.Header.Set("Accept", "application/json, text/event-stream")
	mcp.Header.Set("Authorization", "Bearer "+bot.Token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, mcp)
	mcpReply := decode[struct {
		Result struct{ Content []struct{ Text string } }
	}](t, w.Body.Bytes())
	if w.Code != 200 || len(mcpReply.Result.Content) != 1 ||
		!strings.Contains(mcpReply.Result.Content[0].Text, string(id)) {
		t.Fatalf("MCP did not project the same child: %d %s", w.Code, w.Body)
	}
	if len(view.Members) != 3 || view.Members[0].ID != id || view.Members[0].Responsible != "human" ||
		view.Members[0].Generation == nil || view.Members[0].EvidenceAt == nil ||
		len(view.Members[0].Questions) != 1 || view.Members[0].Questions[0].ID != openQuestion.ID ||
		strings.Contains(string(reply.Data), "Keep") || slices.ContainsFunc(view.Members[0].Actions,
		func(a presentation.TaskSurfaceAction) bool { return a.Name == "answer" }) {
		t.Fatalf("bad bot projection: %s", reply.Data)
	}

	if view.Summary == nil || view.Summary.Primary.Member == nil || view.Summary.Primary.Member.TaskID != id ||
		view.Personal == nil || len(view.Personal.Items) != 1 || view.Personal.Items[0].Operation != "inspect" ||
		view.Personal.Items[0].Occurrence != "" {
		t.Fatalf("read-only caller did not get a safe parent action summary: %s", reply.Data)
	}
	path := presentation.TaskWebPath(id)
	questionPath := presentation.TaskQuestionWebPath(id, openQuestion.ID)
	sendPath := func(method, urlPath string, form url.Values, attestedOrigin string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		target, err := url.Parse(origin + urlPath)
		must(t, err)
		// Browsers keep the question fragment local to the page.
		target.Fragment = ""
		r := httptest.NewRequest(method, target.String(), strings.NewReader(form.Encode()))
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", attestedOrigin)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	send := func(method string, form url.Values, attestedOrigin string, cookie *http.Cookie) *httptest.ResponseRecorder {
		return sendPath(method, path, form, attestedOrigin, cookie)
	}
	guest := sendPath("GET", questionPath, nil, "", nil)
	if guest.Code != http.StatusUnauthorized || strings.Contains(guest.Body.String(), "Keep") ||
		!strings.Contains(guest.Body.String(), `name="question_id" value="`+string(openQuestion.ID)+`"`) {
		t.Fatalf("deep link disclosed details: %d", guest.Code)
	}
	if w := send("POST", url.Values{"action": {"login"}, "credential": {bot.Token}}, origin, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("service principal could sign in: %d", w.Code)
	}
	login := send("POST", url.Values{"action": {"login"}, "credential": {operator.Token}, "question_id": {string(openQuestion.ID)}}, origin, nil)
	cookies := login.Result().Cookies()
	if login.Code != http.StatusSeeOther || len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure ||
		strings.Contains(login.Body.String(), operator.Token) || login.Header().Get("Location") != questionPath {
		t.Fatalf("login result %d, cookies=%v", login.Code, cookies)
	}
	cookie := cookies[0]
	page := sendPath("GET", questionPath, nil, "", cookie)
	if page.Code != 200 || !strings.Contains(page.Body.String(), "Keep &lt;old&gt; field?") ||
		!strings.Contains(page.Body.String(), `id="`+string(openQuestion.ID)+`"`) ||
		!strings.Contains(page.Body.String(), "提交回答") || strings.Contains(page.Body.String(), "恢复任务") {
		t.Fatalf("open question page %d: %s", page.Code, page.Body)
	}
	timelinePath := path + "?run_id=" + string(runOne)
	if !strings.Contains(page.Body.String(), `href="`+timelinePath+`"`) {
		t.Fatalf("authorized page missing exact run timeline link: %s", page.Body)
	}
	if w := sendPath("GET", timelinePath, nil, "", nil); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `name="run_id" value="`+string(runOne)+`"`) ||
		strings.Contains(w.Body.String(), "运行时间线") || strings.Contains(w.Body.String(), "question_opened") {
		t.Fatalf("unauthenticated timeline response: %d %s", w.Code, w.Body)
	}
	if w := sendPath("GET", timelinePath, nil, "", cookie); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "运行时间线") ||
		!strings.Contains(w.Body.String(), "question_opened") || strings.Contains(w.Body.String(), "Keep") {
		t.Fatalf("run timeline did not retain bounded events: %d %s", w.Code, w.Body)
	}
	delete(operator.Repos, "demo")
	if w := sendPath("GET", timelinePath, nil, "", cookie); w.Code != http.StatusForbidden && w.Code != http.StatusNotFound ||
		strings.Contains(w.Body.String(), "question_opened") {
		t.Fatalf("timeline exposed after repository grant revocation: %d %s", w.Code, w.Body)
	}
	operator.Repos["demo"] = true
	form := url.Values{"action": {"answer"}, "request_id": {"personal-answer"}, "question_id": {string(openQuestion.ID)}, "answer": {"Keep it."}}
	if w := send("POST", form, "https://other.invalid", cookie); w.Code != http.StatusForbidden {
		t.Fatalf("accepted cross-origin POST: %d", w.Code)
	}
	delete(operator.Scopes, ports.ScopeHuman)
	if w := send("POST", form, origin, cookie); w.Code != http.StatusForbidden {
		t.Fatalf("accepted action after scope revocation: %d", w.Code)
	}
	operator.Scopes[ports.ScopeHuman] = true
	for range 2 {
		if w := send("POST", form, origin, cookie); w.Code != http.StatusOK {
			t.Fatalf("answer result %d: %s", w.Code, w.Body)
		}
	}
	answered, err := f.store.Question(f.ctx, openQuestion.ID)
	must(t, err)
	if answered.State != "answered" || answered.Answer == nil || *answered.Answer != "Keep it." {
		t.Fatalf("answer was not persisted: %+v", answered)
	}
	page = send("GET", nil, "", cookie)
	if page.Code != 200 || !strings.Contains(page.Body.String(), "恢复任务") {
		t.Fatalf("answered question has no resume: %d %s", page.Code, page.Body)
	}
	current, err := p.Parent(f.ctx, before.Task.ID)
	must(t, err)
	resume := url.Values{"action": {"resume"}, "request_id": {"personal-resume"},
		"binding": {`{"run_id":"` + string(runTwo) + `","generation":0,"control_epoch":0}`}}
	if w := send("POST", resume, origin, cookie); w.Code != http.StatusConflict {
		t.Fatalf("stale browser form advanced the DAG: %d %s", w.Code, w.Body)
	}
	bound, err := json.Marshal(ports.ResumeBinding{Run: pointer(runOne), Generation: &child.Generation, Epoch: &current.Epoch})
	must(t, err)
	resume.Set("binding", string(bound))
	if w := send("POST", resume, origin, cookie); w.Code != http.StatusOK {
		t.Fatalf("resume result %d: %s", w.Code, w.Body)
	}
	current, err = p.Parent(f.ctx, before.Task.ID)
	must(t, err)
	if current.Children[0].State != "retry_pending" || current.Children[1].State != "pending" {
		t.Fatalf("wrong member resumed: %+v", current.Children)
	}
	delete(operator.Repos, "demo")
	if w := send("GET", nil, "", cookie); w.Code != http.StatusNotFound {
		t.Fatalf("revoked repository still visible: %d", w.Code)
	}
}

func TestTaskSurfaceConcurrentInputAndHistoricalCoverage(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	h := f.handler()
	base := "/api/v1/tasks/" + string(taskOne)
	first := replyFrom(t, h, request(f.ctx, "POST", base+"/inputs", `{"text":"first revision"}`, "first"))
	requireReply(t, first, "")
	binding := f.claim(t, taskOne, runOne)
	snapshot, err := f.store.FreezeInputs(f.ctx, binding)
	must(t, err)
	if snapshot.Revision != 1 {
		t.Fatalf("bad initial snapshot: %+v", snapshot)
	}

	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, key := range []string{"second", "third"} {
		wg.Go(func() {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, request(f.ctx, "POST", base+"/inputs", `{"text":"concurrent material"}`, key))
			results <- w
		})
	}
	wg.Wait()
	close(results)
	for w := range results {
		requireReply(t, decode[envelope.Result](t, w.Body.Bytes()), "")
	}

	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	checks, err := contract.ProductChecksDigest(nil)
	must(t, err)
	must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: binding,
		Event: &ports.Event{Kind: "checks_finished", Detail: json.RawMessage(`{"passed":true,"attempt":1}`)}}))
	doc, err := contract.Encode(map[string]any{"product_id": product, "run_id": runOne, "base": row.Spec.Base,
		"checks_sha256": checks, "task_input": map[string]any{"revision": snapshot.Revision, "sha256": snapshot.Digest}})
	must(t, err)
	row, err = f.store.Task(f.ctx, taskOne)
	must(t, err)
	_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: binding, State: "completed", ExpectedRevision: row.Revision,
		ExpectedInputs: snapshot, Product: &ports.Product{ID: product, Run: binding, Base: row.Spec.Base,
			ChecksSHA256: checks, InputRevision: &snapshot.Revision, InputSHA256: &snapshot.Digest, Document: doc}})
	must(t, err)
	current := replyFrom(t, h, request(f.ctx, "GET", base+"/surface?details=true", "", ""))
	requireReply(t, current, "")
	projected := decode[presentation.TaskSurface](t, current.Data)
	if projected.Task.Inputs == nil || projected.Task.Inputs.Covered == nil ||
		projected.Task.Inputs.Covered.Revision != 1 || projected.Task.Inputs.Stored != 3 || !projected.Task.Inputs.Pending {
		t.Fatalf("settlement covered a later append: %s", current.Data)
	}
	fixtureSQL(t, f, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'resume','settled',2)", runTwo, taskOne)
	fixtureSQL(t, f, "UPDATE tasks SET active_run_id=?,status='blocked',product_json=NULL WHERE id=?", runTwo, taskOne)

	reply := replyFrom(t, h, request(f.ctx, "GET", base+"/surface?details=true", "", ""))
	requireReply(t, reply, "")
	view := decode[presentation.TaskSurface](t, reply.Data)
	if view.Task.Run == nil || *view.Task.Run != runTwo || view.Task.Inputs == nil || view.Task.Inputs.Stored != 3 ||
		view.Task.Inputs.Covered != nil || !view.Task.Inputs.Pending || len(view.Details.Inputs) != 3 {
		t.Fatalf("stored and covered revisions were conflated: %s", reply.Data)
	}
	if !slices.ContainsFunc(view.Details.Receipts, func(r presentation.TaskInputReceipt) bool {
		return r.Run == runOne && !r.CurrentRun && r.Stage == "covered" && r.Revision == 1 && r.Product == product
	}) || strings.Contains(string(reply.Data), "concurrent material") {
		t.Fatalf("old coverage or input redaction lost: %s", reply.Data)
	}
}
