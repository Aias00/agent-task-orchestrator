package integrationtests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestUnifiedSurface(t *testing.T) {
	f := newLocal(t)
	f.queries.Layout.TasksDB = f.path
	f.seed(t, taskOne, runTwo, f.repo)
	fixtureSQL(t, f, "UPDATE runs SET phase='settled' WHERE id=?", runTwo)
	fixtureSQL(t, f, "UPDATE tasks SET status='blocked',reason='REVIEW_CHANGES_REQUESTED',active_run_id=? WHERE id=?", runTwo, taskOne)
	decision, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: taskOne, RunID: pointer(runTwo), Kind: ports.ReviewBudgetQuestion, Text: "Inspect findings and decide whether to grant more review rounds.", Reason: "REVIEW_CHANGES_REQUESTED"}, nil)
	must(t, err)
	parents, before := seedParentGraph(t, f, []string{"child", "peer"}, json.RawMessage(`[
        {"id":"child","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}},
        {"id":"peer","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
    ]`))
	child := before.Children[0].Task
	sourceSpec := json.RawMessage(`{"base_commit":"fixture-base"}`)
	_, err = f.store.CreateChildTask(f.ctx, ports.TaskRecord{
		Summary: ports.TaskSummary{Task: child}, Origin: ports.SubmissionOrigin{Kind: "child_task"}, Spec: fixtureWorkerSpec("fixture-base"),
		Worktree: &ports.Worktree{Task: child, Path: f.root + "/" + string(child.ID), Ref: "ato/" + string(child.ID), Base: "fixture-base"},
	}, ports.IntegrationManifest{Document: sourceSpec, Base: "fixture-base", Digest: contract.SHA256(sourceSpec)})
	must(t, err)
	fixtureSQL(t, f, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','settled',1)", runOne, child.ID)
	fixtureSQL(t, f, "UPDATE tasks SET active_run_id=? WHERE id=?", runOne, child.ID)
	question, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: child.ID, Kind: ports.ReviewBudgetQuestion, Text: "Grant more review rounds?", Reason: "REVIEW_CHANGES_REQUESTED"}, nil)
	must(t, err)
	doc := parentCheckpoint(t, before.Document)
	doc["status"] = "waiting_input"
	node := doc["nodes"].(map[string]any)[child.ChildName].(map[string]any)
	node["state"], node["run_id"] = "waiting_input", runOne
	after := before
	after.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, parents.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
	trust := host.LocalTrust{Rows: f.store, Parents: parents, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.queries.Auth, f.app.Authorization = trust, trust, trust
	f.queries.Parent = &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: parents, Auth: trust}}
	f.app.Parent = f.queries.Parent
	f.gw.Backend.Board = application.ExecutionBoard{Reader: sqlite.ExecutionBoard{Tasks: f.store, Parents: parents, Auth: trust}}

	// Use the controller's actual grants, projection and transport. Its
	// execution replica has the same ID as the standalone row.
	placement := ports.NodeBinding{Cluster: "team", Node: "east", Instance: "fixture-instance"}
	old := time.Now().UTC().Add(-time.Hour)
	a := unifiedAuthority{row: ports.ClusterTask{
		Task:      ports.TaskBinding{ID: taskTwo, Kind: ports.StandaloneTask, Repository: ports.Repository{Alias: "demo"}},
		Placement: ports.Placement{Node: placement, Repo: "demo", LocalTaskID: taskOne},
		Status:    "waiting_input", ObservedAt: &old, Snapshot: &ports.StatusView{Document: json.RawMessage(`{"status":"waiting_input","pending":[{"request_id":"request-00000000000000000000000000000005"}]}`)},
	}}
	// The node retains a private storage ID. Real status, inbox and
	// checkpoint reads must all resolve to the same public occurrence.
	memberParent := before
	memberParent.Children = slices.Clone(before.Children)
	memberParent.Definition.Children = slices.Clone(before.Definition.Children)
	memberParent.Document = after.Document
	memberParent.Task.Owner = "reader"
	for i := range memberParent.Definition.Children {
		memberParent.Definition.Children[i].Execution = &placement.Node
	}
	memberParent.Definition.FinalExecution = &placement.Node
	memberParent.Definition.NodeRepositories = map[ports.NodeID]ports.Repository{placement.Node: {Alias: "demo"}}
	memberParent.Children[0].RunID = pointer(runOne)
	memberParent.Children[0].State = "waiting_input"
	a.parent = &memberParent
	a.inputs = parents
	rpc := &surfaceQuestions{child: child.ID, generation: before.Children[0].Generation}
	stale := rpc.question(taskOne, nil)
	cached := presentation.InboxRow(stale)
	delete(cached, "occurrence") // legacy node checkpoint
	a.row.Snapshot.Document, err = contract.Encode(map[string]any{
		"status": "waiting_input", "execution": map[string]any{"run_id": runOne},
		"pending": []any{cached},
	})
	must(t, err)
	remote := httptest.NewUnstartedServer(nil)
	t.Cleanup(remote.Close)
	reader := &surfaceAuthority{unifiedAuthority: a, sampled: time.Now().UTC()}
	grants := cluster.Grants{Authority: reader, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{}}
	controller := auth.Config{ExecutionBoardEnabled: true, AllowedHosts: map[string]bool{remote.Listener.Addr().String(): true}, Principals: map[ports.PrincipalID]auth.Principal{}, MaxBodyBytes: 1 << 20}
	for _, name := range []ports.PrincipalID{"reader", "peer"} {
		scopes := map[ports.Scope]bool{ports.ScopeRead: true}
		grants.Principals[name] = cluster.PrincipalGrant{Scopes: scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"east": {"demo": true}}}
		controller.Principals[name] = auth.Principal{Name: name, Authority: ports.ClusterAuthority, Scopes: scopes, Token: "synthetic-" + string(name) + strings.Repeat("0", 32)}
	}
	svc := cluster.Service{Authority: reader, Index: reader, Auth: grants, NodesRPC: rpc, RPCTimeout: time.Second}
	remotePolicy := auth.NewConfigStore(controller)
	remote.Config.Handler = (&rest.Service{ConfigSource: remotePolicy.Current, Cluster: true, Gateway: host.NewClusterGateway(svc, ports.InsightPricing{}, nil), Ops: catalog.ServerOperations(ports.ClusterAuthority, false)}).NewHandler()
	remote.StartTLS()
	p := f.cfg.Principals["fixture"]
	delete(f.cfg.Principals, "fixture")
	p.Name = "reader"
	p.Personal = true
	p.Token = flowToken
	const boardOrigin = "http://127.0.0.1:8787"
	const boardAPI = "/workbench/api/v1/"
	f.cfg.AllowedHosts["127.0.0.1:8787"] = true
	f.cfg.AllowedOrigins = map[string]bool{boardOrigin: true}
	token := controller.Principals["reader"].Token
	endpoint := auth.TaskCluster{ID: "team", Origin: remote.URL, Client: remote.Client(), Token: token}
	p.TaskSources = &auth.TaskSources{Local: "desk", Clusters: []auth.TaskCluster{endpoint}}
	f.cfg.Principals[p.Name] = p
	f.cfg.ExecutionBoardEnabled = true
	policies := auth.NewConfigStore(f.cfg)
	h := (&rest.Service{ConfigSource: policies.Current, Gateway: f.gw, Ops: catalog.LocalOperations, MCPPath: "/mcp"}).NewHandler()
	read := func(path, etag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := request(f.ctx, http.MethodGet, "/api/v1/"+path, "", "")
		req.Header.Set("Authorization", "Bearer "+p.Token)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want || strings.Contains(w.Body.String(), token) || strings.Contains(w.Body.String(), remote.URL) {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return w
	}
	get := func(path string) string {
		t.Helper()
		return string(decode[envelope.Result](t, read(path, "", 200).Body.Bytes()).Data)
	}
	check := func(body string, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(body, part) {
				t.Fatalf("missing %s in %s", part, body)
			}
		}
	}
	tool := func(name string, args map[string]any) envelope.Result {
		t.Helper()
		res, _ := callMCP(t, f.ctx, h, p.Token, "", name, args)
		return res
	}
	native := get("tasks")
	if strings.Contains(native, "task_source") || strings.Contains(native, "team:") {
		t.Fatalf("legacy page %s", native)
	}
	check(get("tasks?source=all"), "team:"+string(taskTwo), "desk:"+string(taskOne))
	check(get("tasks/desk:"+string(taskOne)+"/activity"), "desk:"+string(taskOne), "summary")
	check(get("tasks/team:"+string(taskTwo)+"/inbox"), "team:"+string(taskTwo), "requests")
	check(get("execution-board?source=team&node=east"), "team:"+string(taskTwo))
	read("tasks/team:"+string(taskTwo)+"?child_task_id=desk:"+string(child.ID), "", 400)
	if strings.Contains(read("tasks?source=team&node=west", "", 404).Body.String(), string(taskTwo)) {
		t.Fatal("node filter exposed a different node")
	}
	oldDecisions := get("action-items?source=team")
	check(oldDecisions, `"freshness":"last_known"`, `"allowed_actions":["inspect"]`)
	if strings.Contains(oldDecisions, `"answer"`) {
		t.Fatal("expired observation enabled answer")
	}
	remoteOnly := get("tasks?source=all&node=east")
	check(remoteOnly, "team:"+string(taskTwo))
	if strings.Contains(remoteOnly, "desk:") {
		t.Fatal(remoteOnly)
	}
	check(get("tasks/team:"+string(taskTwo)), "team:"+string(taskTwo))
	check(get("tasks/desk:"+string(taskOne)+"/trace"), "desk:"+string(taskOne), "events")
	read("tasks/desk:"+string(taskOne)+"?source=team", "", 400)
	result := tool("ato_list", map[string]any{"source": "all", "limit": 1})
	requireReply(t, result, "")
	var page struct {
		Next *string `json:"next_cursor"`
	}
	must(t, json.Unmarshal(result.Data, &page))
	if page.Next == nil {
		t.Fatal("no aggregate cursor")
	}
	next := tool("ato_list", map[string]any{"source": "all", "cursor": *page.Next})
	requireReply(t, next, "")
	check(string(next.Data), "task_ref")
	must(t, json.Unmarshal([]byte(get("tasks?source=all&limit=1")), &page))
	result = tool("ato_status", map[string]any{"task_id": "team:" + string(taskTwo)})
	requireReply(t, result, "")
	check(string(result.Data), "team:"+string(taskTwo), "live_activity")
	result = tool("ato_status", map[string]any{"source": "team", "task_id": string(taskTwo), "command_limit": 1})
	requireReply(t, result, "")
	check(string(result.Data), "live_activity")
	for _, source := range []string{"team", "desk"} {
		id := taskTwo
		if source == "desk" {
			id = taskOne
		}
		for _, opt := range []map[string]any{{"result_key": "fixture-key"}, {"check_history": "true"}} {
			opt["source"], opt["task_id"] = source, string(id)
			if invalid := tool("ato_status", opt); invalid.OK || invalid.Error.Code != ports.ErrUsage {
				t.Fatalf("MCP status accepted %v: %+v", opt, invalid)
			}
		}
	}
	checkBudget := func(path string, public ports.TaskID, open bool) {
		t.Helper()
		body := get(path)
		if open {
			var evidence struct {
				Task    ports.TaskID `json:"task_id"`
				Pending []struct {
					Task     ports.TaskID             `json:"task_id"`
					Ref      string                   `json:"task_ref"`
					Decision ports.DecisionOccurrence `json:"occurrence"`
				} `json:"pending"`
			}
			must(t, json.Unmarshal([]byte(body), &evidence))
			if len(evidence.Pending) != 1 || evidence.Task != public || evidence.Pending[0].Task != public ||
				evidence.Pending[0].Ref != "team:"+string(public) || evidence.Pending[0].Decision.TaskID != public {
				t.Fatalf("wrong public question binding: %+v", evidence)
			}
			check(body, "awaiting_review_budget", "REVIEW_CHANGES_REQUESTED", "team:"+string(public), string(stale.ID))
			if strings.Contains(body, string(taskOne)) {
				t.Fatalf("private task leaked into pending: %s", body)
			}
		} else if strings.Contains(body, "awaiting_review_budget") || strings.Contains(body, string(stale.ID)) ||
			strings.Contains(body, `"answer"`) || strings.Contains(body, "Grant extra rounds") {
			t.Fatalf("unbound or answered question: %s", body)
		}
	}
	standalone := "tasks/team:" + string(taskTwo)
	checkBudget(standalone, taskTwo, false)
	rpc.mode.Store(1)
	checkBudget(standalone, taskTwo, true)
	inbox := get(standalone + "/inbox")
	check(inbox, string(stale.ID), stale.Occurrence.ID, "team:"+string(taskTwo))
	if strings.Contains(inbox, string(taskOne)) {
		t.Fatal("replica ID visible in the public inbox")
	}
	for _, mode := range []int32{7, 8} {
		rpc.mode.Store(mode)
		if invalid := tool("ato_inbox", map[string]any{"task_id": "team:" + string(taskTwo)}); invalid.OK || invalid.Error.Code != ports.ErrNodeProtocolError {
			t.Fatalf("accepted foreign inbox evidence in mode %d: %+v", mode, invalid)
		}
	}
	rpc.mode.Store(1)
	fresh, err := contract.Encode(map[string]any{
		"status": "waiting_input", "execution": map[string]any{"run_id": runOne}, "pending": []any{presentation.InboxRow(stale)},
	})
	must(t, err)
	reader.observed.Store(&ports.StatusView{Document: fresh})
	rows := get("action-items?source=team")
	check(rows, stale.Occurrence.ID, "review_budget", "team:"+string(taskTwo))
	if strings.Contains(rows, string(taskOne)) {
		t.Fatal("replica identity leaked into the inbox")
	}
	reader.observed.Store(nil)
	check(get(standalone), stale.Occurrence.ID)
	for _, mode := range []int32{2, 3, 4, 5, 9, 10, 0, 1} {
		rpc.mode.Store(mode)
		checkBudget(standalone, taskTwo, mode == 1)
	}
	t.Run("settled reviewer after answer", func(t *testing.T) {
		reader.settled.Store(true)
		defer reader.settled.Store(false)
		rpc.mode.Store(11)
		defer rpc.mode.Store(1)
		body := get(standalone)
		check(body, `"phase":"blocked"`, `"responsible":"operator"`, `"reason_code":"REVIEW_CHANGES_REQUESTED"`,
			`"next_action":"inspect_evidence"`, `"pending_current":true`, `"pending":[]`, `"stage_id":"review"`)
		for _, stale := range []string{"REVIEW_RUNNING", "awaiting_review_budget", "Grant extra rounds", `"answer"`, `"responsible":"reviewer"`} {
			if strings.Contains(body, stale) {
				t.Fatalf("settled review retained %s: %s", stale, body)
			}
		}
	})
	memberPath := "tasks/team:" + string(before.Task.ID) + "?child_task_id=" + string(child.ID)
	for _, mode := range []int32{0, 1, 2, 3, 4, 5, 6, 9, 10, 1} {
		rpc.mode.Store(mode)
		checkBudget(memberPath, child.ID, mode == 1)
	}
	rpc.mode.Store(0)
	parentRef := "desk:" + string(before.Task.ID)
	check(get("tasks/"+parentRef+"/inbox?child_task_id="+string(child.ID)), parentRef, "desk:"+string(child.ID), string(question.ID), "review_budget")
	check(get("tasks?parent_task_id="+parentRef), "desk:"+string(child.ID))
	check(get("action-items?source=all"), "desk:"+string(child.ID), "team:"+string(taskTwo))
	const board = "execution-board?source=all"
	login := func() *http.Cookie {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, boardOrigin+"/workbench/board/", strings.NewReader(url.Values{"credential": {p.Token}, "action": {"login"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", boardOrigin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 1 {
			t.Fatalf("login: %d", w.Code)
		}
		return w.Result().Cookies()[0]
	}
	cookie := login()
	fromBoard := func(path string, cookie *http.Cookie, tag string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", boardOrigin+boardAPI+path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		req.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("workbench %s: %d %s", path, w.Code, w.Body)
		}
		return w
	}
	browserPage := fromBoard(board, cookie, "", 200)
	check(browserPage.Body.String(), "team:"+string(taskTwo), parentRef)
	browserTag := browserPage.Header().Get("ETag")
	if browserTag == "" {
		t.Fatal("missing browser validator")
	}
	fromBoard(board, cookie, browserTag, 304)
	check(fromBoard("tasks/desk:"+string(taskOne), cookie, "", 200).Body.String(), "REVIEW_CHANGES_REQUESTED", "awaiting_review_budget")
	check(fromBoard("tasks/desk:"+string(taskOne)+"/trace", cookie, "", 200).Body.String(), "desk:"+string(taskOne), "events")
	check(fromBoard("tasks/desk:"+string(taskOne)+"/surface?details=true", cookie, "", 200).Body.String(), "desk:"+string(taskOne))
	check(fromBoard("board/capabilities", cookie, "", 200).Body.String(), `"task_sources":["desk","team"]`)
	card := decode[ports.ExecutionBoardPage](t, decode[envelope.Result](t, browserPage.Body.Bytes()).Data).Groups
	if !slices.ContainsFunc(card, func(g ports.ExecutionBoardGroup) bool {
		row := g.Root
		return row.TaskID == taskOne && row.Responsible == ports.ResponsibleHuman && row.Review == "awaiting_review_budget" &&
			row.Reason == "REVIEW_CHANGES_REQUESTED" && row.NextStep != "" && len(row.Questions) == 1 && row.Questions[0].QuestionID == decision.ID && row.ActiveWorker == nil
	}) {
		t.Fatal("budget decision missing human owner, bound evidence or guidance")
	}
	check(fromBoard("tasks/"+parentRef+"?child_task_id="+string(child.ID), cookie, "", 200).Body.String(), parentRef, "desk:"+string(child.ID))
	check(fromBoard("tasks/team:"+string(taskTwo), cookie, "", 200).Body.String(), "team:"+string(taskTwo))
	// Deep links name a specific public authority even when two workflows
	// and their members have identical public IDs.
	path := "execution-board?root_task_id=" + string(before.Task.ID)
	read(path+"&source=all", "", 409)
	for _, owner := range []string{"team", "desk"} {
		query := path + "&source=" + owner + "&member_limit=1"
		first := fromBoard(query, cookie, "", 200)
		check(first.Body.String(), owner+":"+string(before.Task.ID))
		groups := decode[ports.ExecutionBoardPage](t, decode[envelope.Result](t, first.Body.Bytes()).Data).Groups
		if len(groups) != 1 || len(groups[0].Members) != 1 || groups[0].NextMemberCursor == nil {
			t.Fatalf("missing child cursor at %s: %s", owner, first.Body.String())
		}
		again := fromBoard(query+"&member_cursor="+url.QueryEscape(*groups[0].NextMemberCursor), cookie, "", 200)
		check(again.Body.String(), owner+":"+string(before.Task.ID))
		last := decode[ports.ExecutionBoardPage](t, decode[envelope.Result](t, again.Body.Bytes()).Data).Groups
		if len(last) != 1 || len(last[0].Members) != 1 || groups[0].Members[0].TaskID == last[0].Members[0].TaskID {
			t.Fatal("missing or repeated member")
		}
		check(first.Body.String()+again.Body.String(), owner+":"+string(child.ID), owner+":"+string(before.Children[1].Task.ID))
	}
	rpc.mode.Store(1)
	memberStatus := fromBoard(memberPath, cookie, "", 200).Body.String()
	check(memberStatus, "team:"+string(child.ID), "awaiting_review_budget", `"pending_restricted":true`)
	if strings.Contains(memberStatus, rpc.question(child.ID, &rpc.generation).Occurrence.ID) || strings.Contains(memberStatus, stale.Text) {
		t.Error("personal human grant enlarged the controller reader's access")
	}
	memberResource := "tasks/team:" + string(before.Task.ID) + "/%s?child_task_id=" + string(child.ID)
	check(fromBoard(fmt.Sprintf(memberResource, "activity"), cookie, "", 200).Body.String(), "team:"+string(child.ID))
	// The board only offers the current question text to authorized answerers.
	memberInbox := fmt.Sprintf(memberResource, "inbox")
	fromBoard(memberInbox, cookie, "", 403)
	t.Run("workbench intersects local read and remote human grants", func(t *testing.T) {
		readonly := p
		readonly.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
		f.cfg.Principals[p.Name] = readonly
		policies.Swap(f.cfg)
		session := login()
		scopes := grants.Principals[p.Name].Scopes
		scopes[ports.ScopeHuman] = true
		remotePolicy.Swap(controller)
		defer func() {
			delete(scopes, ports.ScopeHuman)
			remotePolicy.Swap(controller)
			f.cfg.Principals[p.Name] = p
			policies.Swap(f.cfg)
			cookie = login()
		}()
		reader.open.Store(true)
		defer reader.open.Store(false)
		query := "execution-board?source=team&root_task_id=" + string(taskTwo)
		check(get(query), stale.Occurrence.ID, `"answer"`)
		page := fromBoard(query, session, "", 200).Body.String()
		check(page, "team:"+string(taskTwo), "awaiting_review_budget")
		if strings.Contains(page, stale.Occurrence.ID) || strings.Contains(page, `"answer"`) {
			t.Fatalf("read-only workbench advertised an answer: %s", page)
		}
		fromBoard(standalone+"/inbox", session, "", 403)
		check(fromBoard(standalone, session, "", 200).Body.String(), "awaiting_review_budget")
		// The remote human grant must not enlarge a read-only board session.
		reader.observed.Store(&ports.StatusView{Document: fresh})
		defer reader.observed.Store(nil)
		localStatus := "tasks/desk:" + string(taskOne)
		localParent := "tasks/" + parentRef
		localMember := localParent + "?child_task_id=" + string(child.ID)
		for _, path := range []string{localParent, localMember} {
			body := fromBoard(path, session, "", 200).Body.String()
			for _, restricted := range []string{question.Text, string(question.ID), `"occurrence"`, `"answer"`, `"inspect_inbox"`} {
				if strings.Contains(body, restricted) {
					t.Errorf("read-only %s exposed child %s", path, restricted)
				}
			}
			if !strings.Contains(body, `"pending_restricted":true`) || !strings.Contains(body, "awaiting_review_budget") {
				t.Errorf("read-only %s lost review evidence", path)
			}
		}
		remoteParent := "tasks/team:" + string(before.Task.ID)
		history := []string{standalone, remoteParent}
		for _, path := range history {
			if strings.Contains(fromBoard(path, session, "", 200).Body.String(), "private-receipt") {
				t.Fatal("expected empty history")
			}
		}
		reader.history.Store(true)
		defer reader.history.Store(false)
		for _, path := range history {
			body := fromBoard(path, session, "", 200).Body.String()
			check(body, "acknowledged")
			for _, restricted := range []string{"private-receipt", "private-actor", "private-occurrence"} {
				if strings.Contains(body, restricted) {
					t.Errorf("read-only %s exposed %s", path, restricted)
				}
			}
			check(get(path), "private-receipt")
			ordinary := tool("ato_status", map[string]any{"task_id": strings.TrimPrefix(path, "tasks/")})
			requireReply(t, ordinary, "")
			check(string(ordinary.Data), "private-receipt", "private-actor", "private-occurrence")
		}
		reader.history.Store(false)
		for _, path := range []string{standalone, memberPath, localStatus, "action-items?source=team", "action-items?source=all"} {
			body := fromBoard(path, session, "", 200).Body.String()
			if strings.HasPrefix(path, "tasks/") {
				check(body, "awaiting_review_budget", "REVIEW_CHANGES_REQUESTED", `"pending_current":true`, `"pending_restricted":true`)
			} else {
				check(body, `"items":[]`, `"count":0`, `"has_more":false`)
			}
			for _, field := range []string{stale.Text, string(stale.ID), decision.Text, string(decision.ID), question.Text, string(question.ID),
				`"occurrence"`, `"answer"`, `"inspect_inbox"`, `"clarification"`} {
				if strings.Contains(body, field) {
					t.Errorf("read-only %s disclosed %s: %s", path, field, body)
					break
				}
			}
		}
		// Counters and filters must be computed before pagination.
		const remoteBoard = "execution-board?source=team"
		readPage := func(path string, session *http.Cookie) ports.ExecutionBoardPage {
			t.Helper()
			r := fromBoard(path, session, "", 200)
			return decode[ports.ExecutionBoardPage](t, decode[envelope.Result](t, r.Body.Bytes()).Data)
		}
		first := readPage(remoteBoard+"&limit=1", session)
		if first.NextCursor == nil {
			t.Fatal("expected a multi-page board")
		}
		for _, page := range []ports.ExecutionBoardPage{first, readPage(remoteBoard+"&limit=1&cursor="+url.QueryEscape(*first.NextCursor), session)} {
			if page.AssignedCount != 0 || page.Insights == nil || len(page.Insights.Inbox) != 0 {
				t.Errorf("unexpected assignments for a reader: %d, %+v", page.AssignedCount, page.Insights)
			}
		}
		if assigned := readPage(remoteBoard+"&assigned_to_me=true&limit=1", session); len(assigned.Groups) != 0 || assigned.NextCursor != nil {
			t.Errorf("read-only inbox matched %d groups", len(assigned.Groups))
		}
		// A control-only reader retains a separate blocked task that can
		// be resumed, even when the original controller also grants answers.
		t.Run("control without human", func(t *testing.T) {
			reader.resumable.Store(true)
			scopes[ports.ScopeControl] = true
			remotePolicy.Swap(controller)
			defer func() {
				reader.resumable.Store(false)
				delete(scopes, ports.ScopeControl)
				remotePolicy.Swap(controller)
			}()
			readonly.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}
			f.cfg.Principals[p.Name] = readonly
			policies.Swap(f.cfg)
			assigned := readPage(remoteBoard+"&assigned_to_me=true&limit=1", login())
			if len(assigned.Groups) != 1 || assigned.AssignedCount != 1 || assigned.NextCursor != nil ||
				!assigned.Groups[0].Root.NeedsIntervention || !slices.Contains(assigned.Groups[0].Root.AllowedActions, "resume") ||
				assigned.Groups[0].Root.TaskID == taskTwo || assigned.Insights == nil || len(assigned.Insights.Inbox) != 1 {
				t.Fatalf("lost or overcounted control-only assignment: %+v", assigned)
			}
		})
		// Restore the personal grant, leaving the controller unchanged.
		f.cfg.Principals[p.Name] = p
		policies.Swap(f.cfg)
		human := login()
		for _, path := range []string{localParent, localMember} {
			check(fromBoard(path, human, "", 200).Body.String(), question.Text, string(question.ID), question.Occurrence.ID)
			check(get(path), question.Text, question.Occurrence.ID)
		}
		parentStatus := tool("ato_status", map[string]any{"task_id": parentRef})
		requireReply(t, parentStatus, "")
		check(string(parentStatus.Data), question.Text, question.Occurrence.ID)
		reader.history.Store(true)
		for _, path := range history {
			check(fromBoard(path, human, "", 200).Body.String(), "private-receipt", "private-actor", "private-occurrence")
		}
		reader.history.Store(false)
		fromBoard(remoteBoard+"&limit=1&cursor="+url.QueryEscape(*first.NextCursor), human, "", 409)
		if assigned := readPage(remoteBoard+"&assigned_to_me=true", human); len(assigned.Groups) == 0 || assigned.AssignedCount == 0 {
			t.Error("restored human cannot see the question")
		}
		check(fromBoard(standalone, human, "", 200).Body.String(), stale.Text, stale.Occurrence.ID)
		check(fromBoard(localStatus, human, "", 200).Body.String(), decision.Text, decision.Occurrence.ID)
		check(fromBoard("action-items?source=all", human, "", 200).Body.String(), decision.Occurrence.ID, stale.Occurrence.ID)
		check(fromBoard("action-items?source=team", human, "", 200).Body.String(), stale.Occurrence.ID)

	})
	t.Run("node recovery follows the personal and controller grants", func(t *testing.T) {
		scopes := grants.Principals[p.Name].Scopes
		scopes[ports.ScopeHuman] = true
		remotePolicy.Swap(controller)
		defer func() {
			delete(scopes, ports.ScopeHuman)
			remotePolicy.Swap(controller)
			rpc.recovery.Store(false)
			f.cfg.Principals[p.Name] = p
			policies.Swap(f.cfg)
			cookie = login()
		}()

		session := login()
		for _, target := range []struct {
			path string
			flag *atomic.Bool
			args map[string]any
		}{
			{standalone, &rpc.standaloneRecovery, map[string]any{"task_id": "team:" + string(taskTwo)}},
			{memberPath, &rpc.memberRecovery, map[string]any{"task_id": "team:" + string(before.Task.ID), "child_task_id": string(child.ID)}},
		} {
			assertRecovery := func(body string, wantEvidence, wantRequest bool) {
				t.Helper()
				if target.flag.Load() != wantRequest {
					t.Errorf("%s: requested recovery=%t, want %t", target.path, target.flag.Load(), wantRequest)
				}
				for _, marker := range []string{`"recovery":`, `"recovery_token":`, `"worker_event_id":42`, `"input_ids":["fixture-recovery-input"]`, surfaceRecoveryToken} {
					if strings.Contains(body, marker) != wantEvidence {
						t.Errorf("%s: recovery marker %q visible=%t, want %t", target.path, marker, !wantEvidence, wantEvidence)
					}
				}
			}
			browserStatus := func() string { return fromBoard(target.path, session, "", 200).Body.String() }
			rpc.recovery.Store(false)
			assertRecovery(browserStatus(), false, true)
			rpc.recovery.Store(true)
			assertRecovery(browserStatus(), true, true)
			assertRecovery(get(target.path), true, true)
			native := tool("ato_status", target.args)
			requireReply(t, native, "")
			assertRecovery(string(native.Data), true, true)

			readonly := p
			readonly.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
			f.cfg.Principals[p.Name] = readonly
			policies.Swap(f.cfg)
			assertRecovery(browserStatus(), false, false)
			f.cfg.Principals[p.Name] = p
			policies.Swap(f.cfg)
			assertRecovery(browserStatus(), true, true)
		}
	})
	check(get(memberInbox), "team:"+string(child.ID), rpc.question(child.ID, &rpc.generation).Occurrence.ID)
	rpc.mode.Store(0)
	fromBoard(board, nil, browserTag, 401)
	check(get("tasks/desk:"+string(taskOne)+"/inbox"), "review_budget", string(decision.ID), "REVIEW_CHANGES_REQUESTED")
	check(get("action-items?source=desk"), "review_budget", string(decision.ID))
	var actions struct {
		Items []ports.ActionItem `json:"items"`
	}
	must(t, json.Unmarshal([]byte(get("action-items?source=desk")), &actions))
	if !slices.ContainsFunc(actions.Items, func(row ports.ActionItem) bool {
		return row.TaskID == child.ID && row.ID == string(question.ID) && row.QuestionKind == ports.ReviewBudgetQuestion &&
			row.Occurrence != nil && row.Occurrence.QuestionID == question.ID && row.Occurrence.TaskID == child.ID &&
			row.Occurrence.RunID != nil && *row.Occurrence.RunID == runOne &&
			row.Occurrence.Generation != nil && *row.Occurrence.Generation == before.Children[0].Generation
	}) {
		t.Fatalf("member action lost binding: %+v", actions)
	}
	check(get("tasks/desk:"+string(taskOne)), "awaiting_review_budget", "REVIEW_CHANGES_REQUESTED")
	check(get("tasks/"+parentRef+"?overview=true"), parentRef, "desk:"+string(child.ID))
	boardReply := tool("ato_execution_board", map[string]any{"source": "all"})
	requireReply(t, boardReply, "")
	check(string(boardReply.Data), "team:"+string(taskTwo), "awaiting_review_budget", string(decision.ID))
	for _, invalid := range []map[string]any{{"limit": "1"}, {"assigned_to_me": "true"}} {
		invalid["source"] = "team"
		if result := tool("ato_execution_board", invalid); result.OK || result.Error.Code != ports.ErrUsage {
			t.Fatalf("accepted REST strings through the MCP board schema: %+v", result)
		}
	}
	check(get("execution-board?root_task_id="+parentRef), parentRef, "desk:"+string(child.ID))
	var roots struct {
		Next *string `json:"next_cursor"`
	}
	must(t, json.Unmarshal([]byte(get(board+"&limit=1")), &roots))
	if roots.Next == nil {
		t.Fatal("no board continuation")
	}
	check(get(board+"&limit=1&cursor="+url.QueryEscape(*roots.Next)), "task_ref")
	// The next page must bind even an unconsumed or exhausted source.
	grants.Principals["reader"].Repositories["east"]["extra"] = true
	read(board+"&limit=1&cursor="+url.QueryEscape(*roots.Next), "", 409)
	delete(grants.Principals["reader"].Repositories["east"], "extra")
	first := read(board, "", 200)
	check(first.Body.String(), "team:"+string(taskTwo), "desk:"+string(taskOne), parentRef)
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("absent validator: %s", first.Body)
	}
	read(board, etag, 304)
	t.Run("repository removal hides activity and status together", func(t *testing.T) {
		taskPath := "tasks/team:" + string(taskTwo)
		check(fromBoard(taskPath+"/activity", cookie, "", 200).Body.String(), "team:"+string(taskTwo))
		repositories := grants.Principals["reader"].Repositories["east"]
		delete(repositories, "demo")
		defer func() { repositories["demo"] = true }()
		for _, path := range []string{taskPath + "/activity", taskPath} {
			hidden := fromBoard(path, cookie, "", 404)
			if strings.Contains(hidden.Body.String(), string(taskTwo)) || hidden.Header().Get("ETag") != "" {
				t.Errorf("revoked task visible through %s", path)
			}
		}
		page := fromBoard(board, cookie, browserTag, 200)
		check(page.Body.String(), "desk:"+string(taskOne))
		if strings.Contains(page.Body.String(), "team:"+string(taskTwo)) {
			t.Fatal("conditional board retained the revoked task")
		}
	})
	check(fromBoard("tasks/team:"+string(taskTwo), cookie, "", 200).Body.String(), "team:"+string(taskTwo))
	// A previously valid conditional request has to re-enter the peer's
	// policy even when no local configuration has changed.
	grant := controller.Principals[p.Name]
	revokedReader := grant
	revokedReader.Scopes = map[ports.Scope]bool{}
	controller.Principals[p.Name] = revokedReader
	remotePolicy.Swap(controller)
	read("execution-board?source=team", etag, 403)
	lost := fromBoard(board, cookie, browserTag, 200)
	check(lost.Body.String(), `"source_errors":[{"task_source":"team","code":"FORBIDDEN"}]`)
	if strings.Contains(lost.Body.String(), "team:"+string(taskTwo)) || lost.Header().Get("ETag") != "" {
		t.Fatal("revoked grant retained stale data")
	}
	if denied := tool("ato_status", map[string]any{"task_id": "team:" + string(taskTwo)}); denied.OK || denied.Error.Code != ports.ErrForbidden {
		t.Fatalf("MCP read after revocation: %s", denied.Data)
	}
	controller.Principals[p.Name] = grant
	remotePolicy.Swap(controller)
	check(fromBoard(board, cookie, browserTag, 200).Body.String(), "team:"+string(taskTwo))
	read(board+"&limit=1&cursor="+url.QueryEscape(*roots.Next), "", 409)
	read("execution-board?source=desk", etag, 200)
	modify := func(c auth.TaskCluster) {
		p.TaskSources = &auth.TaskSources{Local: "desk", Clusters: []auth.TaskCluster{c}}
		f.cfg.Principals[p.Name] = p
		policies.Swap(f.cfg)
	}
	bad := endpoint
	bad.Token = "revoked-synthetic"
	modify(bad)
	fromBoard("execution-board?source=team", cookie, browserTag, 401)
	check(fromBoard(board, cookie, browserTag, 200).Body.String(), `"partial":true`)
	read("tasks?source=team", "", 401)
	read("tasks?source=all&cursor="+url.QueryEscape(*page.Next), "", 409)
	revoked := read(board, etag, 200)
	check(revoked.Body.String(), `"partial":true`)
	if strings.Contains(revoked.Body.String(), "team:"+string(taskTwo)) || revoked.Header().Get("ETag") != "" {
		t.Fatal("revoked board reused private data")
	}
	bad.Token = strings.Replace(token, "reader", "peer", 1)
	modify(bad)
	read("tasks?source=team", "", 403)
	fromBoard("execution-board?source=team", cookie, browserTag, 403)
	bad = endpoint
	bad.Origin = "https://127.0.0.1:0"
	modify(bad)
	check(get("tasks?source=all"), "NODE_UNAVAILABLE", "desk:"+string(taskOne))
	read("tasks/"+string(taskOne)+"?source=all", "", 409)
	check(get("tasks/desk:"+string(taskOne)), "desk:"+string(taskOne))
	modify(endpoint)
	cookie = login()
	check(fromBoard(board, cookie, browserTag, 200).Body.String(), "team:"+string(taskTwo))
	check(read(board, etag, 200).Body.String(), "team:"+string(taskTwo))
	if got := tool("ato_list", map[string]any{"source": "team"}); !got.OK || strings.Contains(string(got.Data), "desk:") {
		t.Fatalf("refresh: %+v", got)
	}
	t.Run("answered child leaves the inbox", func(t *testing.T) {
		_, err := f.store.RecordAnswer(f.ctx, child.ID, ports.AnswerRequest{QuestionID: question.ID, Answer: "1"})
		must(t, err)
		updated := get("action-items?source=desk")
		if strings.Contains(updated, string(question.ID)) {
			t.Fatal("answered member decision still listed")
		}
		check(updated, string(decision.ID), "review_budget")
	})
	t.Run("controller pagination and ownership", func(t *testing.T) {
		// Freeze the registry while data and effective grants change.
		// Each TLS listener is an independent authenticated authority.
		replicas := []auth.TaskCluster{}
		var peers []*surfaceAuthority

		var swaps []*auth.ConfigStore
		for i := range 4 {
			peer := &surfaceAuthority{unifiedAuthority: a, sampled: reader.sampled}
			peer.parent = nil
			if i == 0 {
				peer.row.Task.ID = taskOne
			}
			peer.row.Placement.Node.Cluster = ports.ClusterID(fmt.Sprintf("group%d", i))
			peer.ordinal = i
			peer.count.Store(2)
			service := svc
			policy := grants
			policy.Authority = peer
			service.Authority, service.Index, service.Auth = peer, peer, policy
			server := httptest.NewUnstartedServer(nil)
			t.Cleanup(server.Close)
			cfg := controller
			cfg.AllowedHosts = map[string]bool{server.Listener.Addr().String(): true}
			store := auth.NewConfigStore(cfg)
			api := &rest.Service{ConfigSource: store.Current, Cluster: true, Gateway: host.NewClusterGateway(service, ports.InsightPricing{}, nil), Ops: catalog.ServerOperations(ports.ClusterAuthority, false)}
			server.Config.Handler = api.NewHandler()
			server.StartTLS()
			replicas = append(replicas, auth.TaskCluster{ID: string(peer.row.Placement.Node.Cluster), Origin: server.URL, Client: server.Client(), Token: token})
			peers = append(peers, peer)
			swaps = append(swaps, store)
		}
		p.TaskSources = &auth.TaskSources{Local: "desk", Clusters: replicas}
		f.cfg.Principals[p.Name] = p
		policies.Swap(f.cfg)
		type joined struct {
			Next   *string `json:"next_cursor"`
			Groups []struct {
				Ref string `json:"task_ref"`
			} `json:"groups"`
		}
		sorted := board + "&sort=updated_desc"
		for _, transport := range []string{"REST", "MCP"} {
			after := ""
			seen := map[string]bool{}
			for i := 0; i < 5; i++ {
				var data []byte
				if transport == "REST" {
					path := sorted + "&limit=5"
					if after != "" {
						path += "&cursor=" + url.QueryEscape(after)
					}
					data = []byte(get(path))
				} else {
					args := map[string]any{"source": "all", "sort": "updated_desc", "limit": 5}
					if after != "" {
						args["cursor"] = after
					}
					r := tool("ato_execution_board", args)
					requireReply(t, r, "")
					data = r.Data
				}
				var page joined
				must(t, json.Unmarshal(data, &page))
				for _, group := range page.Groups {
					if group.Ref == "" || seen[group.Ref] {
						t.Fatalf("duplicate group %q", group.Ref)
					}
					seen[group.Ref] = true
				}
				if page.Next == nil {
					break
				}
				after = *page.Next
				if i == 0 && len(after) <= 1024 {
					t.Fatalf("did not exercise wide continuation (%d)", len(after))
				}
			}
			if len(seen) != 10 {
				t.Fatalf("%s read only %v", transport, seen)
			}
		}
		var first joined
		must(t, json.Unmarshal([]byte(get(sorted+"&limit=1")), &first))
		if first.Next == nil {
			t.Fatal("missing sorted cursor")
		}
		continued := sorted + "&limit=1&cursor=" + url.QueryEscape(*first.Next)
		// The third peer has no consumed groups on the first page.
		peers[2].move.Store(true)
		read(continued, "", 409)
		peers[2].move.Store(false)
		peers[2].count.Store(0)
		read(continued, "", 409)
		must(t, json.Unmarshal([]byte(get(sorted+"&limit=1")), &first))
		peers[2].count.Store(2)
		read(sorted+"&limit=1&cursor="+url.QueryEscape(*first.Next), "", 409)
		// A missing board route is inconclusive even for a visible same-ID task.
		cfg := swaps[0].Current()
		cfg.ExecutionBoardEnabled = false
		swaps[0].Swap(cfg)
		check(get("tasks/group0:"+string(taskOne)), "group0:"+string(taskOne))
		if reply := read("execution-board?source=all&root_task_id="+string(taskOne), "", 409); strings.Contains(reply.Body.String(), "desk:"+string(taskOne)) {
			t.Fatal("claimed unique local root during a capability outage")
		}
	})
	t.Run("member input replay stores one revision", func(t *testing.T) {
		cfg := policies.Current()
		cfg.ExecutionBoardActions = true
		policies.Swap(cfg)
		session := login()
		rows, err := parents.ReadParentInputs(f.ctx, child)
		must(t, err)
		original := len(rows)
		appendInput := func() ports.InputRecord {
			t.Helper()
			body := fmt.Sprintf(`{"child_task_id":%q,"text":"same input"}`, child.ID)
			req := httptest.NewRequest(http.MethodPost, boardOrigin+boardAPI+"tasks/"+string(before.Task.ID)+"/inputs", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", boardOrigin)
			req.Header.Set("Idempotency-Key", "fixture-uncertain-member-input")
			req.AddCookie(session)
			result := replyFrom(t, h, req)
			requireReply(t, result, "")
			return decode[ports.InputRecord](t, result.Data)
		}
		applied, replay := appendInput(), appendInput()
		rows, err = parents.ReadParentInputs(f.ctx, child)
		must(t, err)
		if len(rows) != original+1 || applied.TaskID != child.ID || replay.ID != applied.ID ||
			replay.Revision != applied.Revision || rows[original].ID != applied.ID {
			t.Fatalf("member input replay changed the revision: original=%d, rows=%d, applied=%+v, replay=%+v", original, len(rows), applied, replay)
		}
	})
}

// mode 0 simulates loss of contact, 1 a current question, 2 a recorded
// answer, 3 a mismatched run, 4 an expired read, 5 a corrupt
// occurrence and 6 a valid question for another member generation.
// Modes 7 and 8 supply an unrelated inbox row or answer occurrence.
// Mode 9 returns a current run with explicitly historical questions.
// Mode 10 has a confirmed empty inbox before execution reaches idle.
// Mode 11 retains the review stage on a settled, blocked task after an answer.
type surfaceQuestions struct {
	unifiedNode
	mode               atomic.Int32
	recovery           atomic.Bool
	standaloneRecovery atomic.Bool
	memberRecovery     atomic.Bool
	child              ports.TaskID
	generation         ports.Generation
}

const surfaceRecoveryToken = "153a0cdcf4398b78c1e83b8a527572e4c19ab2cdf0eec843c9897fbd1c09e8dd"

func (n *surfaceQuestions) Health(_ context.Context, b ports.NodeBinding) (ports.NodeObservation, error) {
	if n.mode.Load() == 0 {
		return ports.NodeObservation{}, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	return ports.NodeObservation{Binding: b, Ready: true, Current: true}, nil
}

func (n *surfaceQuestions) question(local ports.TaskID, generation *ports.Generation) ports.Question {
	q := ports.Question{ID: "request-00000000000000000000000000000005", TaskID: local, RunID: pointer(runOne),
		Kind: ports.ReviewBudgetQuestion, Reason: "REVIEW_CHANGES_REQUESTED", Text: "Grant more rounds?"}
	o := task.BindDecision(ports.DecisionOccurrence{TaskID: local, QuestionID: q.ID, Kind: ports.CommandAnswer, RunID: q.RunID, Generation: generation})
	q.Occurrence = &o
	return q
}

func (n *surfaceQuestions) Evidence(_ context.Context, node ports.NodeBinding, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	return n.read(node, req, taskOne, nil)
}

func (n *surfaceQuestions) ChildEvidence(_ context.Context, node ports.NodeBinding, _ ports.ParentFence, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	return n.read(node, req, n.child, &n.generation)
}

func (n *surfaceQuestions) read(node ports.NodeBinding, req ports.NodeEvidenceRequest, local ports.TaskID, generation *ports.Generation) (ports.NodeEvidence, error) {
	q := n.question(local, generation)
	mode := n.mode.Load()
	if req.Operation == ports.OpInbox {
		switch mode {
		case 7:
			q = n.question(n.child, generation)
		case 8:
			q.Occurrence = n.question(n.child, generation).Occurrence
		}
		return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{Items: []ports.Question{q}, InboxTotal: pointer(int64(1))}}, nil
	}
	if req.Operation != ports.OpStatus || mode == 0 {
		return ports.NodeEvidence{}, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	if generation == nil {
		n.standaloneRecovery.Store(req.Status != nil && req.Status.IncludeRecovery)
	} else {
		n.memberRecovery.Store(req.Status != nil && req.Status.IncludeRecovery)
	}
	b := ports.TaskBinding{ID: local, Generation: generation, Node: &node}
	pending := []any{}
	if mode == 5 {
		q.Occurrence.RunID = pointer(runTwo)
	}
	if mode == 6 && generation != nil {
		staleGeneration := *generation + 1
		o := *q.Occurrence
		o.Generation = &staleGeneration
		*q.Occurrence = task.BindDecision(o)
	}
	if mode != 2 && mode != 10 && mode != 11 {
		pending = append(pending, presentation.InboxRow(q))
	}
	fields := map[string]any{"pending": pending, "next_step": "Grant extra rounds"}
	if mode == 9 {
		fields["pending_current"] = false
	}
	run := runOne
	if mode == 3 {
		run = runTwo
	}
	// Even a node that returns recovery unsolicited must respect the
	// controller's visibility check before its evidence is merged.
	if n.recovery.Load() {
		fields["recovery"] = map[string]any{"run_id": run, "recovery_token": surfaceRecoveryToken,
			"worker_event_id": ports.EventID(42), "input_ids": []string{"fixture-recovery-input"}}
	}
	doc, _ := contract.Encode(fields)
	state := "idle"
	if mode == 10 {
		state = "waiting_input"
	}
	observed := &ports.StatusView{
		Task:      ports.TaskSummary{Task: b, State: "waiting_input"},
		Run:       &ports.RunRecord{Binding: ports.RunBinding{Task: b, RunID: run}, State: ports.RunSettled},
		Execution: ports.ExecutionView{Current: mode != 4, Explanation: ports.Explanation{State: state}}, Document: doc,
	}
	if mode == 11 {
		observed.Task.State = "blocked"
		observed.Run.Reason = pointer(ports.ErrorCode("REVIEW_CHANGES_REQUESTED"))
		observed.Run.Stage, _ = contract.Encode(map[string]any{"run_id": run, "stage_id": "review"})
	}
	return ports.NodeEvidence{Status: observed}, nil
}

// The controller can refresh a task observation without rotating the
// registry, credentials or static grants.
type surfaceAuthority struct {
	unifiedAuthority
	history   atomic.Bool
	sampled   time.Time
	ordinal   int
	count     atomic.Int32
	move      atomic.Bool
	observed  atomic.Pointer[ports.StatusView]
	settled   atomic.Bool
	open      atomic.Bool
	resumable atomic.Bool
}

const settledAnswer = `{"ok":true,"data":{"Detail":{"decision":{"receipt_id":"private-receipt","actor_ref":"private-actor","occurrence":{"occurrence_id":"private-occurrence"}}}}}`

func (a *surfaceAuthority) CommandHistory(_ context.Context, id ports.TaskID, _ ports.InputPage) (page ports.Page[ports.CommandRecord], err error) {
	if a.history.Load() {
		page.Items = []ports.CommandRecord{{TaskID: id, Kind: ports.CommandAnswer, State: ports.CommandAcknowledged, Result: json.RawMessage(settledAnswer)}}
	}
	return
}

func (a *surfaceAuthority) ParentCommandHistory(_ context.Context, id ports.TaskID, _ ports.InputPage) (page ports.Page[ports.ParentCommand], err error) {
	if a.history.Load() {
		page.Items = []ports.ParentCommand{{ParentID: id, Kind: ports.CommandAnswer, State: ports.CommandAcknowledged, Result: json.RawMessage(settledAnswer)}}
	}
	return
}

func (a *surfaceAuthority) ClusterTask(ctx context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	row, err := a.unifiedAuthority.ClusterTask(ctx, id)
	if err == nil && a.settled.Load() {
		row.Status = "blocked"
		row.Snapshot = &ports.StatusView{Document: json.RawMessage(`{"status":"blocked","reason":"REVIEW_CHANGES_REQUESTED","execution":{"run_id":"` + string(runOne) + `"}}`)}
	}
	return row, err
}

func (a *surfaceAuthority) ClusterTasks(ctx context.Context, req ports.ListRequest) ([]ports.ClusterTask, error) {
	rows, err := a.unifiedAuthority.ClusterTasks(ctx, req)
	if current := a.observed.Load(); current != nil && len(rows) > 0 {
		rows[0].Snapshot = current
		rows[0].ObservedAt = &a.sampled
	}
	return rows, err
}

func (a *surfaceAuthority) ClusterBoardAuthority(ctx context.Context, scope ports.ClusterBoardReadScope) (ports.ClusterBoardAuthorityView, error) {
	view, err := a.unifiedAuthority.ClusterBoardAuthority(ctx, scope)
	// A conditional read sees the same persisted node observation.
	row := view.Observations[a.row.Task.ID]
	row.ObservedAt = a.sampled
	row.ActiveWorkerAt = &a.sampled
	if a.open.Load() {
		q := (&surfaceQuestions{}).question(a.row.Placement.LocalTaskID, nil)
		row.Questions = []ports.BoardQuestion{{ID: q.ID, Occurrence: q.Occurrence, ReviewBudget: true}}
	}
	view.Observations[a.row.Task.ID] = row
	if a.resumable.Load() {
		blocked := a.row
		blocked.Task.ID = "task-fffffffffffffffffffffffffffffffe"
		blocked.Placement.LocalTaskID = "task-fffffffffffffffffffffffffffffffd"
		blocked.Status, blocked.Snapshot = "blocked", nil
		view.Tasks = append(view.Tasks, blocked)
	}
	if a.row.Placement.Node.Cluster == "team" {
		if a.parent != nil {
			view.Parents = append(view.Parents, *a.parent)
		}
		return view, err
	}
	view.Tasks = nil
	for i := 0; i < int(a.count.Load()); i++ {
		row := a.row
		row.Task.ID = ports.TaskID(fmt.Sprintf("task-%032x", 100+i*4+a.ordinal))
		if i == 0 && a.ordinal == 0 {
			row.Task.ID = a.row.Task.ID
		}
		at := a.sampled.Add(-time.Duration(10+i*4+a.ordinal) * time.Hour)
		if a.move.Load() {
			at = a.sampled.Add(time.Hour)
		}
		row.Lifecycle.UpdatedAt = &at
		view.Tasks = append(view.Tasks, row)
	}
	return view, err
}
