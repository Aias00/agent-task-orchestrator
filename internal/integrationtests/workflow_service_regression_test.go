package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func workflowMCP(t *testing.T, f *localFixture, h http.Handler, tool string, arguments map[string]any) envelope.Result {
	t.Helper()
	wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": arguments}})
	must(t, err)
	req := request(f.ctx, "POST", "/mcp", string(wire), "")
	req.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	result := decode[struct {
		Result struct{ Content []struct{ Text string } }
		Error  *json.RawMessage
	}](t, w.Body.Bytes())
	if w.Code != 200 || result.Error != nil || len(result.Result.Content) != 1 {
		t.Fatalf("MCP tool %s: %d %s", tool, w.Code, w.Body.String())
	}
	return decode[envelope.Result](t, []byte(result.Result.Content[0].Text))
}

const workflowServiceSpec = `{
  "schema_version":1, "repo":"demo", "base_ref":"0000000000000000000000000000000000000001", "max_parallel":2,
  "worker_contract":{"objective":"parent","scope":"fixture","authorization":"fixture","acceptance":[{"id":"inspect","kind":"manual","description":"inspect"}]},
  "children":[{"child_key":"first","depends_on":[],"worker_contract":{"objective":"first","scope":"fixture","authorization":"fixture",
    "acceptance":[{"id":"inspect","kind":"manual","description":"inspect"}]}}]
}`

func workflowService(t *testing.T, f *localFixture) *sqlite.Parents {
	t.Helper()
	codec, _ := configureAdmission(t, f)
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	authority, err := sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, authority.Close()) })
	trust := host.LocalTrust{Parents: authority, Rows: f.store, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.app.Authorization, f.queries.Auth = trust, trust, trust
	service := parent.Service{Authority: authority, Auth: trust}
	commands := &application.ParentCommands{Local: f.app, Service: service, Engine: &parent.Engine{Authority: authority, LocalLeases: authority}}
	f.app.Parent, f.queries.Parent = commands, commands
	return authority
}

func TestWorkflowServiceValidationPreviewHasNoEffects(t *testing.T) {
	f := newLocal(t)
	authority := workflowService(t, f)
	f.app.Preflight = func(context.Context, ports.FrozenSpec) error {
		t.Fatal("preview or rejected submit reached worker preflight")
		return nil
	}
	worktrees := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = worktrees

	principal := f.cfg.Principals["fixture"]
	ctx := auth.WithPrincipal(f.ctx, principal)
	caller := auth.NetworkCaller(principal, ports.OriginMCP, ports.LocalAuthority)
	spec := decode[map[string]any](t, []byte(workflowServiceSpec))
	preview := f.gw.Call(ctx, caller, ports.OpValidate, map[string]any{"repo": "demo", "spec": spec})
	requireReply(t, preview, "")
	fields := decode[map[string]any](t, preview.Data)
	if fields["valid"] != true || fields["role"] != "parent" || fields["execution_deadline"] != nil || fields["spec_sha256"] == nil {
		t.Fatalf("unexpected parent preview: %s", preview.Data)
	}
	child := spec["children"].([]any)[0].(map[string]any)
	child["worker_contract"].(map[string]any)["timeout_seconds"] = -1
	rejected := f.gw.Call(ctx, caller, ports.OpSubmit, map[string]any{"repo": "demo", "spec": spec, "request_id": "invalid"})
	requireReply(t, rejected, ports.ErrInvalidSpec)
	ids, err := authority.LocalParentIDs(f.ctx)
	must(t, err)
	rows, err := f.store.Tasks(f.ctx, nil)
	must(t, err)
	if len(ids) != 0 || len(rows) != 0 || worktrees.creates != 0 {
		t.Fatalf("preview or rejected submission left parents %v, %d tasks, %d worktrees", ids, len(rows), worktrees.creates)
	}
}

func TestWorkflowServiceSubmissionReplayAcrossTransports(t *testing.T) {
	f := newLocal(t)
	authority := workflowService(t, f)
	initial := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, json.RawMessage(workflowServiceSpec)), "same-parent"))
	requireReply(t, initial, "")
	first := decode[map[string]json.RawMessage](t, initial.Data)
	reopened, err := sqlite.OpenParents(f.ctx, f.path, f.app.Codec, false)
	must(t, err)
	defer reopened.Close()
	f.queries.Parent.Service.Authority = reopened

	spec := decode[map[string]any](t, []byte(workflowServiceSpec))
	args := map[string]any{"repo": "demo", "spec": spec, "request_id": "same-parent"}
	replay := workflowMCP(t, f, f.handler(), "ato_submit", args)
	requireReply(t, replay, "")
	second := decode[map[string]json.RawMessage](t, replay.Data)
	if first["task_id"] == nil || string(first["task_id"]) != string(second["task_id"]) || string(first["children"]) != string(second["children"]) {
		t.Fatalf("replay changed task bindings: %s and %s", initial.Data, replay.Data)
	}
	spec["max_parallel"] = 3
	requireReply(t, workflowMCP(t, f, f.handler(), "ato_submit", args), ports.ErrRequestConflict)
	ids, err := authority.LocalParentIDs(f.ctx)
	must(t, err)
	if len(ids) != 1 {
		t.Fatalf("replay created parents: %v", ids)
	}
}

func TestWorkflowServiceStopRevalidatesTargetAndGrants(t *testing.T) {
	f := newLocal(t)
	parents := workflowService(t, f)
	h := f.handler()
	reply := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, []byte(workflowServiceSpec)), "parent-stop"))
	requireReply(t, reply, "")
	id := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, reply.Data).ID
	row, err := parents.Parent(f.ctx, id)
	must(t, err)
	child := row.Children[0].Task.ID
	path := func(id ports.TaskID) string { return "/api/v1/tasks/" + string(id) + "/stop" }
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path(child), "{}", "same-stop")), ports.ErrParentTaskControl)
	stopped := replyFrom(t, h, request(f.ctx, "POST", path(id), "{}", "same-stop"))
	requireReply(t, stopped, "")
	after, err := parents.Parent(f.ctx, id)
	must(t, err)
	if !after.Stop || after.Epoch == row.Epoch {
		t.Fatalf("STOP was not persisted: %+v", after)
	}
	bot := f.cfg.Principals["fixture"]
	call := func(principal auth.Principal) {
		t.Helper()
		ctx := auth.WithPrincipal(f.ctx, principal)
		caller := auth.NetworkCaller(principal, ports.OriginMCP, ports.LocalAuthority)
		replay := f.gw.Call(ctx, caller, ports.OpStop, map[string]any{"task_id": string(id), "request_id": "same-stop"})
		if principal.Repos["demo"] {
			requireReply(t, replay, "")
		} else {
			requireReply(t, replay, ports.ErrNotFound)
			if string(replay.Data) != "null" {
				t.Fatalf("revoked replay returned data: %s", replay.Data)
			}
		}
	}
	// A replay cannot acquire the engine or issue STOP a second time.
	f.queries.Parent.Engine = nil
	call(bot)
	bot.Repos = nil
	call(bot)
	last, err := parents.Parent(f.ctx, id)
	must(t, err)
	if !last.Stop || last.Epoch != after.Epoch {
		t.Fatalf("replay altered STOP: %+v", last)
	}
}

func TestWorkflowServiceRepositoryAndOwnerScope(t *testing.T) {
	f := newLocal(t)
	p := workflowService(t, f)
	res := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, []byte(workflowServiceSpec)), "owned"))
	requireReply(t, res, "")
	id := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, res.Data).ID
	row, err := p.Parent(f.ctx, id)
	must(t, err)
	child := row.Children[0].Task.ID
	reader := auth.Principal{Name: "other-owner", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
	call := func(principal auth.Principal, op ports.Operation, args map[string]any) bool {
		t.Helper()
		reply := f.gw.Call(auth.WithPrincipal(f.ctx, principal), auth.NetworkCaller(principal, ports.OriginMCP, ports.LocalAuthority), op, args)
		if !reply.OK {
			requireReply(t, reply, ports.ErrNotFound)
		}
		return reply.OK
	}
	for _, target := range []ports.TaskID{id, child} {
		if call(reader, ports.OpStatus, map[string]any{"task_id": string(target)}) {
			t.Fatalf("repository grant bypass through %s", target)
		}
	}
	reader.Repos = map[ports.RepoAlias]bool{"demo": true}
	if !call(reader, ports.OpStatus, map[string]any{"task_id": string(child)}) {
		t.Fatal("the Go repository-grant contract hid a parent member from a permitted reader")
	}
}

type workflowLostParentReply struct {
	ports.ParentAuthority
	id ports.TaskID
}

func (p *workflowLostParentReply) CreateParent(ctx context.Context, a ports.ParentAdmission) (ports.ParentSnapshot, error) {
	row, err := p.ParentAuthority.CreateParent(ctx, a)
	if err == nil {
		p.id = row.Task.ID
		return ports.ParentSnapshot{}, errors.New("synthetic crash after parent creation")
	}
	return row, err
}

func TestWorkflowServiceRecoversLostParentSubmit(t *testing.T) {
	f := newLocal(t)
	parents := workflowService(t, f)
	lost := &workflowLostParentReply{ParentAuthority: parents}
	f.queries.Parent.Service.Authority = lost
	h := f.handler()
	full := submitBody(t, []byte(workflowServiceSpec))
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", full, "lost-parent")), ports.ErrRequestUnresolved)
	f.queries.Parent.Service.Authority = parents
	f.queries.Parent.Local.Preflight = func(context.Context, ports.FrozenSpec) error {
		t.Fatal("replay reached preparation")
		return nil
	}
	retry := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", full, "lost-parent"))
	requireReply(t, retry, "")
	row := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, retry.Data)
	if row.ID == "" || row.ID != lost.id {
		t.Fatalf("replay lost parent identity: %s vs %s", row.ID, lost.id)
	}
	single := decode[map[string]any](t, []byte(workflowServiceSpec))
	delete(single, "children")
	delete(single, "max_parallel")
	raw, err := json.Marshal(single)
	must(t, err)
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, raw), "lost-parent")), ports.ErrRequestConflict)
	ids, err := parents.LocalParentIDs(f.ctx)
	must(t, err)
	rows, err := f.store.Tasks(f.ctx, nil)
	must(t, err)
	if len(ids) != 1 || len(rows) != 0 {
		t.Fatalf("replay admitted extra tasks: parents=%v tasks=%+v", ids, rows)
	}
}

func TestWorkflowServiceAcceptPreparationAndReplay(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a", manual: true}}, false)
	trust := host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	g.gw.Backend.Authorizer, g.app.Authorization, g.queries.Auth = trust, trust, trust
	commands := &application.ParentCommands{Local: g.app, Engine: g.engine, Service: parent.Service{Authority: g.authority, Auth: trust}}
	g.app.Parent, g.queries.Parent = commands, commands
	g.tick(t)
	g.finish(t, "a")
	row := g.tick(t)
	ch := row.Children[0]
	if ch.Artifact == nil || ch.Manifest == nil || ch.RunID == nil {
		t.Fatalf("manual fixture has no verified product: %s", row.Document)
	}
	principal := g.cfg.Principals["fixture"]
	principal.Scopes = map[ports.Scope]bool{ports.ScopeHuman: true}
	ctx := auth.WithPrincipal(g.ctx, principal)
	caller := auth.NetworkCaller(principal, ports.OriginMCP, ports.LocalAuthority)
	args := map[string]any{"task_id": string(ch.Task.ID), "request_id": "human-key", "product_id": string(ch.Artifact.ProductID),
		"run_id": string(*ch.RunID), "generation": int64(ch.Generation), "input_sha256": string(ch.Manifest.Digest),
		"evidence": strings.Repeat("界", 3000)}
	accept := func() envelope.Result { return g.gw.Call(ctx, caller, ports.OpAccept, args) }
	requireReply(t, accept(), ports.ErrInvalidEvidence)
	args["evidence"] = "reviewed current fixture"
	args["product_id"] = "product-" + strings.Repeat("0", 64)
	requireReply(t, accept(), ports.ErrProductChanged)
	args["product_id"] = string(ch.Artifact.ProductID)
	must(t, g.authority.RequestParentStop(g.ctx, g.parentID, row.Epoch))
	requireReply(t, accept(), ports.ErrStopped)
	stopped, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	reset := stopped
	reset.Stop, reset.Epoch = false, stopped.Epoch+1
	must(t, g.authority.SaveTransition(g.ctx, ports.ParentTransition{Before: stopped, After: reset}))
	saved := accept()
	requireReply(t, saved, "")
	commands.Engine = nil
	replayed := accept()
	requireReply(t, replayed, "")
	if !bytes.Equal(replayed.Data, saved.Data) {
		t.Fatalf("same key changed acceptance result: %s vs %s", replayed.Data, saved.Data)
	}
	commands.Engine = g.engine
	args["request_id"], args["evidence"] = "next-decision", "different decision"
	requireReply(t, accept(), ports.ErrDecisionConflict)
	args["evidence"] = "reviewed current fixture"
	requireReply(t, accept(), "")
}

func TestWorkflowServiceRejectsRemotePlacementAndExpandedRoots(t *testing.T) {
	f := newLocal(t)
	parents := workflowService(t, f)
	f.queries.Parent.Local.Preflight = func(context.Context, ports.FrozenSpec) error {
		t.Fatal("invalid local permissions reached dispatch preflight")
		return nil
	}
	for _, tc := range []struct {
		name       string
		specChange func(map[string]any, map[string]any)
		want       ports.ErrorCode
	}{
		{"remote", func(_, child map[string]any) { child["execution_node_id"] = "isolated" }, ports.ErrInvalidSpec},
		{"writable_roots", func(_, child map[string]any) {
			child["worker_contract"].(map[string]any)["permissions"] = map[string]any{"writable_roots": []string{f.root}}
		}, ports.ErrForbidden},
		{"unsupported_network", func(spec, child map[string]any) {
			spec["worker_contract"].(map[string]any)["permissions"] = map[string]any{"network_access": true}
			worker := child["worker_contract"].(map[string]any)
			worker["sandbox"] = "read-only"
			worker["permissions"] = map[string]any{"network_access": true}
		}, ports.ErrUnsupportedCapability},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := decode[map[string]any](t, []byte(workflowServiceSpec))
			tc.specChange(spec, spec["children"].([]any)[0].(map[string]any))
			raw, err := json.Marshal(spec)
			must(t, err)
			req := request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, raw), tc.name)
			requireReply(t, replyFrom(t, f.handler(), req), tc.want)
			ids, err := parents.LocalParentIDs(f.ctx)
			must(t, err)
			rows, err := f.store.Tasks(f.ctx, nil)
			must(t, err)
			if len(ids) != 0 || len(rows) != 0 {
				t.Fatalf("rejected graph left tasks: %v %v", ids, rows)
			}
		})
	}
}

func TestWorkflowServiceListsAuthorizedMembersInStablePages(t *testing.T) {
	f := newLocal(t)
	p := workflowService(t, f)
	f.seed(t, taskTwo, "", f.repo)
	hidden := ports.Repository{Alias: "hidden", Root: f.root + "/hidden", Key: ports.RepoKey(f.root + "/hidden/.git")}
	f.seed(t, taskOne, "", hidden)
	spec := decode[map[string]any](t, []byte(workflowServiceSpec))
	children := spec["children"].([]any)
	child := children[0].(map[string]any)
	children = append(children, map[string]any{"child_key": "join", "depends_on": []string{"first"}, "worker_contract": child["worker_contract"]})
	spec["children"] = children
	raw, err := json.Marshal(spec)
	must(t, err)
	h := f.handler()
	reply := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, raw), "list"))
	requireReply(t, reply, "")
	id := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, reply.Data).ID
	row, err := p.Parent(f.ctx, id)
	must(t, err)
	first, join, final := row.Children[0].Task.ID, row.Children[1].Task.ID, row.Final.Task.ID
	type listRow struct {
		ID           ports.TaskID `json:"task_id"`
		Parent       ports.TaskID `json:"parent_task_id"`
		Dependencies []struct {
			ID ports.TaskID `json:"task_id"`
		}
	}
	list := func(query string) ([]listRow, *string) {
		t.Helper()
		reply := replyFrom(t, h, request(f.ctx, "GET", "/api/v1/tasks"+query, "", ""))
		requireReply(t, reply, "")
		out := decode[struct {
			Tasks []listRow
			Next  *string `json:"next_cursor"`
		}](t, reply.Data)
		return out.Tasks, out.Next
	}
	want := []ports.TaskID{id, taskTwo, first, join, final}
	slices.Sort(want)
	query := "?limit=1"
	for i, id := range want {
		rows, next := list(query)
		if len(rows) != 1 || rows[0].ID != id || (next == nil) != (i == len(want)-1) {
			t.Fatalf("page %d: %+v cursor=%v", i, rows, next)
		}
		if next != nil {
			query = "?limit=1&cursor=" + *next
		}
	}
	members, _ := list("?parent_task_id=" + string(id))
	if len(members) != 3 {
		t.Fatalf("filtered members: %+v", members)
	}
	for _, member := range members {
		if member.Parent != id {
			t.Fatalf("member %s wrong parent %s", member.ID, member.Parent)
		}
		if member.ID == join && (len(member.Dependencies) != 1 || member.Dependencies[0].ID != first) {
			t.Fatalf("join dependencies: %+v", member.Dependencies)
		}
	}
}

func TestWorkflowServiceLegacyParentHistoryDoesNotDispatch(t *testing.T) {
	f := newLocal(t)
	p := workflowService(t, f)
	path := sqlite.ParentPath(f.path)
	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer db.Close()
	legacy := "workflow-" + strings.Repeat("0", 32)
	doc := `{"state":"stopped"}`
	_, err = db.ExecContext(f.ctx, `INSERT INTO workflows VALUES(?,?,?,?,?,?,?,0,0,0,0,'stopped')`,
		legacy, "fixture", "legacy", "fixture", "{}", contract.SHA256([]byte("{}")), doc)
	must(t, err)
	_, err = db.ExecContext(f.ctx, "INSERT INTO workflow_tasks VALUES(?,?)", taskOne, legacy)
	must(t, err)
	h := f.handler()
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", "/api/v1/tasks/"+legacy, "", "")), ports.ErrInvalidID)
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", "/api/v1/tasks/"+string(taskOne), "", "")), ports.ErrLegacyTaskState)
	reply := replyFrom(t, h, request(f.ctx, "GET", "/api/v1/tasks", "", ""))
	requireReply(t, reply, "")
	ids, err := p.ActiveParents(f.ctx, nil, 100)
	must(t, err)
	var kept string
	must(t, db.QueryRowContext(f.ctx, "SELECT workflow_id FROM workflow_tasks WHERE task_id=?", taskOne).Scan(&kept))
	if kept != legacy || len(ids) != 0 || !bytes.Contains(reply.Data, []byte(`"tasks":[]`)) {
		t.Fatalf("historical row escaped dispatch boundary: binding=%s active=%v list=%s", kept, ids, reply.Data)
	}
}

func TestWorkflowServiceLeaseContentionPrecedesJournal(t *testing.T) {
	f := newLocal(t)
	p := workflowService(t, f)
	h := f.handler()
	reply := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, []byte(workflowServiceSpec)), "lease-parent"))
	requireReply(t, reply, "")
	id := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, reply.Data).ID
	row, err := p.Parent(f.ctx, id)
	must(t, err)
	updateWorkflowFixture(t, p, row, func(doc map[string]any) {
		doc["status"] = "blocked"
		doc["nodes"].(map[string]any)["first"].(map[string]any)["state"] = "blocked"
	})
	path := "/api/v1/tasks/" + string(id) + "/resume"
	lease, err := p.AcquireParentLease(f.ctx, id, false)
	must(t, err)
	ctx, cancel := context.WithTimeout(f.ctx, 6*time.Second)
	defer cancel()
	requireReply(t, replyFrom(t, h, request(ctx, "POST", path, "{}", "contended")), ports.ErrBusy)
	must(t, lease.Release())
	lease, err = p.AcquireParentLease(f.ctx, id, false)
	must(t, err)
	released := make(chan error, 1)
	go func() {
		time.Sleep(75 * time.Millisecond)
		released <- lease.Release()
	}()
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path, "{}", "contended")), "")
	must(t, <-released)
}

func TestWorkflowServiceResumeChecksQuestionsAndState(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	trust := host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	g.gw.Backend.Authorizer, g.app.Authorization, g.queries.Auth = trust, trust, trust
	commands := &application.ParentCommands{Local: g.app, Engine: g.engine, Service: parent.Service{Authority: g.authority, Auth: trust}}
	g.app.Parent, g.queries.Parent = commands, commands
	bot := g.cfg.Principals["fixture"]
	bot.Scopes = map[ports.Scope]bool{ports.ScopeControl: true}
	human := auth.Principal{Name: "human", Authority: ports.LocalAuthority, Repos: bot.Repos, Scopes: map[ports.Scope]bool{ports.ScopeHuman: true}}
	initial, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	child := initial.Children[0].Task.ID
	call := func(p auth.Principal, op ports.Operation, args map[string]any) envelope.Result {
		return g.gw.Call(auth.WithPrincipal(g.ctx, p), auth.NetworkCaller(p, ports.OriginMCP, ports.LocalAuthority), op, args)
	}
	resume := func() envelope.Result {
		return call(bot, ports.OpResume, map[string]any{"task_id": string(child), "request_id": "resume-child"})
	}
	requireReply(t, resume(), ports.ErrNotResumable)
	running := g.tick(t)
	requireReply(t, resume(), ports.ErrNotResumable)
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(context.Context, ports.WorkerRequest) (ports.WorkerResult, error) {
		return ports.WorkerResult{Status: ports.WorkerNeedsInput, Reported: true, Summary: "Which fixture?", Blocker: "need selection"}, nil
	})
	g.finish(t, "a")
	open := "open"
	questions, err := g.store.Questions(g.ctx, &child, &open)
	must(t, err)
	if len(questions) != 1 {
		t.Fatalf("missing worker question: %+v", questions)
	}
	q := questions[0]
	updateWorkflowFixture(t, g.authority, running, func(doc map[string]any) {
		node := doc["nodes"].(map[string]any)["a"].(map[string]any)
		node["state"] = "integration_conflict"
	})
	requireReply(t, resume(), ports.ErrNotResumable)
	waiting := g.tick(t)
	if waiting.Children[0].State != "integration_conflict" {
		t.Fatalf("tick changed explicit conflict: %s", waiting.Document)
	}
	waiting = updateWorkflowFixture(t, g.authority, waiting, func(doc map[string]any) {
		doc["nodes"].(map[string]any)["a"].(map[string]any)["state"] = "waiting_input"
	})
	requireReply(t, resume(), ports.ErrNotResumable)
	updateWorkflowFixture(t, g.authority, waiting, func(doc map[string]any) {
		doc["nodes"].(map[string]any)["a"].(map[string]any)["state"] = "running"
	})
	if q.RunID == nil || *q.RunID != *running.Children[0].RunID {
		t.Fatal("question was not bound to the admitted run")
	}
	fixtureSQL(t, g.localFixture, "UPDATE questions SET created_at=0 WHERE id=?", q.ID)
	path := sqlite.ParentPath(g.path)
	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer db.Close()
	write, err := db.Conn(g.ctx)
	must(t, err)
	defer write.Close()
	_, err = write.ExecContext(g.ctx, "BEGIN IMMEDIATE")
	must(t, err)
	answer := map[string]any{"task_id": string(child), "question_id": string(q.ID), "answer": "Fixture one", "request_id": "answer-child"}
	requireReply(t, call(bot, ports.OpAnswer, answer), ports.ErrForbidden)
	requireReply(t, call(human, ports.OpAnswer, answer), ports.ErrRequestUnresolved)
	openQuestion, err := g.store.Question(g.ctx, q.ID)
	must(t, err)
	if openQuestion.State != "open" {
		t.Fatal("answer changed the question while the parent writer was locked")
	}
	_, err = write.ExecContext(g.ctx, "ROLLBACK")
	must(t, err)
	// The question is current by durable run binding despite its backward timestamp.
	saved := call(human, ports.OpAnswer, answer)
	requireReply(t, saved, "")
	if retry := call(human, ports.OpAnswer, answer); !retry.OK || !bytes.Equal(retry.Data, saved.Data) {
		t.Fatalf("answer replay: %s", retry.Data)
	}
	waiting = g.tick(t)
	if waiting.Children[0].State != "waiting_input" {
		t.Fatalf("unexpected state: %s", waiting.Document)
	}
	requireReply(t, resume(), "")
	next, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	if next.Children[0].State != "retry_pending" {
		t.Fatalf("answered child did not queue a retry: %s", next.Document)
	}
}
