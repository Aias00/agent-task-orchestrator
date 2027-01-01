package integrationtests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/web/workbench"
)

type workbenchReloadAfterSubmit struct {
	ports.IngressStore
	reload func()
}

func (r workbenchReloadAfterSubmit) FinishIngress(ctx context.Context, attempt ports.IngressAttempt) error {
	err := r.IngressStore.FinishIngress(ctx, attempt)
	if err == nil && attempt.Operation == ports.OpSubmit && attempt.Outcome == "accepted" {
		r.reload()
	}
	return err
}

func TestSingleControlWorkbench(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	for _, key := range []string{"ATO_SOURCES_FILE", "ATO_TASK_SOURCES_FILE"} {
		t.Setenv(key, "")
		must(t, os.Unsetenv(key))
	}
	t.Run("sqlite", func(t *testing.T) { singleControlWorkbench(t, false) })
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres", func(t *testing.T) { singleControlWorkbench(t, true) })
	}
}

const boardOrigin = "http://127.0.0.1:8787"
const boardMount = "/workbench/board/"
const boardAPI = "/workbench/api/v1/"

type boardRequest func(method, path, body, key string) *httptest.ResponseRecorder
type boardCall func(method, path string, payload any, key string) json.RawMessage

func signedInBoard(res *httptest.ResponseRecorder) bool {
	return res.Code == http.StatusOK && strings.Contains(res.Body.String(), `name="ato-board-actions"`) &&
		!strings.Contains(res.Body.String(), "ato-board-session") && len(res.Result().Cookies()) == 0
}

func signInBoard(t *testing.T, handler http.Handler, token string) (boardRequest, boardCall) {
	t.Helper()
	ctx := t.Context()
	const origin, mount, api = boardOrigin, boardMount, boardAPI
	var cookie *http.Cookie
	send := func(method, path, body, key string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, method, origin+path, strings.NewReader(body))
		if strings.HasPrefix(path, "/api/v1/") {
			r.Header.Set("Authorization", "Bearer "+token)
		} else if cookie != nil {
			r.AddCookie(cookie)
		}
		if method == http.MethodPost {
			r.Header.Set("Origin", origin)
			r.Header.Set("Content-Type", "application/json")
			if key != "" {
				r.Header.Set("Idempotency-Key", key)
			}
			if path == mount {
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
		} else if strings.HasPrefix(path, mount) {
			r.Header.Set("Accept", "text/html")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}
	if res := send("GET", mount, "", ""); res.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous workbench: %d", res.Code)
	}
	form := url.Values{"action": {"login"}, "credential": {token}}
	login := send("POST", mount, form.Encode(), "")
	if login.Code != http.StatusSeeOther || len(login.Result().Cookies()) != 1 || login.Header().Get("Location") != mount {
		t.Fatalf("board sign-in: %d", login.Code)
	}
	cookie = login.Result().Cookies()[0]
	shell := send("GET", mount, "", "")
	if cookie.Value == "" || !cookie.HttpOnly || !signedInBoard(shell) {
		t.Fatalf("board shell: %d", shell.Code)
	}
	call := func(method, path string, payload any, key string) json.RawMessage {
		t.Helper()
		var body string
		if payload != nil {
			body = jsonText(t, payload)
		}
		res := send(method, api+path, body, key)
		if res.Code < 200 || res.Code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body)
		}
		if res.Header().Get("ATO-Board-Session") != "" || len(res.Result().Cookies()) != 0 {
			t.Fatalf("session changed on %s", path)
		}
		result := decode[envelope.Result](t, res.Body.Bytes())
		requireReply(t, result, "")
		return result.Data
	}
	return send, call
}

func singleControlWorkbench(t *testing.T, shared bool) {
	ctx := t.Context()
	d := openDecisionDeployment(t, shared)
	local, peer := d.sites[0], d.sites[1]
	var ingress ports.IngressStore
	if shared {
		ingress = d.decisionStore.(ports.IngressStore)
	} else {
		ingress = d.decisionStore.(*sqlite.Controller).Ingress()
	}
	files, err := workbench.Release()
	must(t, err)
	assets, err := rest.LoadExecutionBoardAssets(files)
	must(t, err)
	const origin, mount, api = boardOrigin, boardMount, boardAPI
	p := d.actor
	p.Token = fixturePrincipalToken
	cfg := auth.Config{
		AllowedHosts: map[string]bool{"127.0.0.1:8787": true, "fixture.invalid": true}, AllowedOrigins: map[string]bool{origin: true},
		Principals: map[ports.PrincipalID]auth.Principal{p.Name: p}, MaxBodyBytes: 1 << 20,
		ExecutionBoardEnabled: true, ExecutionBoardActions: true,
	}
	store := auth.NewConfigStore(cfg)
	gw := host.NewClusterGateway(d.service, ports.InsightPricing{}, ingress)
	handler := (&rest.Service{ConfigSource: store.Current, Gateway: gw, Cluster: true,
		Ops: catalog.ServerOperations(ports.ClusterAuthority, false), ExecutionBoardAssets: assets, MCPPath: "/mcp"}).NewHandler()
	send, call := signInBoard(t, handler, p.Token)
	read := func(path string) json.RawMessage { return call("GET", path, nil, "") }
	capabilities := read("board/capabilities")
	if strings.Contains(string(capabilities), "task_sources") || !strings.Contains(string(capabilities), `"default_node":"local"`) {
		t.Fatalf("ordinary placement capabilities: %s", capabilities)
	}
	nodes := func() []ports.NodeID {
		t.Helper()
		inventory := decode[struct {
			Nodes []struct {
				ID           ports.NodeID      `json:"node_id"`
				Repositories []ports.RepoAlias `json:"repositories"`
			} `json:"nodes"`
		}](t, read("nodes"))
		ids := make([]ports.NodeID, 0, len(inventory.Nodes))
		for _, node := range inventory.Nodes {
			if !slices.Equal(node.Repositories, []ports.RepoAlias{local.repo.Alias}) {
				t.Fatalf("incorrect grants for %s: %v", node.ID, node.Repositories)
			}
			ids = append(ids, node.ID)
		}
		slices.Sort(ids)
		return ids
	}
	if found := nodes(); !slices.Equal(found, []ports.NodeID{"local", "west"}) {
		t.Fatalf("board inventory: %v", found)
	}
	// REST and the personal browser session share one authorized projection.
	native := func(query string) ports.ExecutionBoardPage {
		t.Helper()
		res := send("GET", "/api/v1/execution-board"+query, "", "")
		if res.Code != http.StatusOK {
			t.Fatalf("native board HTTP %d: %s", res.Code, res.Body)
		}
		result := decode[envelope.Result](t, res.Body.Bytes())
		requireReply(t, result, "")
		return decode[ports.ExecutionBoardPage](t, result.Data)
	}
	page := func(query string) ports.ExecutionBoardPage {
		t.Helper()
		raw := read("execution-board" + query)
		if strings.Contains(string(raw), `"task_source"`) || strings.Contains(string(raw), `"task_ref"`) {
			t.Fatal("native board returned qualified IDs")
		}
		return decode[ports.ExecutionBoardPage](t, raw)
	}
	spec := func(title string) map[string]any {
		return map[string]any{"schema_version": 1, "repo": local.repo.Alias, "base_ref": local.spec.Base,
			"worker_contract": map[string]any{"objective": title, "scope": "temporary checkout", "authorization": "fixture only",
				"acceptance": []any{map[string]any{"id": "fixture", "kind": "manual", "description": "inspect fixture"}}}}
	}
	submitPayload := func(node ports.NodeID, definition map[string]any) map[string]any {
		body := map[string]any{"repo": local.repo.Alias, "spec": definition}
		if node != "" {
			body["node"] = node
		}
		return body
	}
	submit := func(name string, node ports.NodeID, definition map[string]any) ports.TaskID {
		t.Helper()
		data := call("POST", "board/tasks", submitPayload(node, definition), name)
		return decode[struct {
			ID ports.TaskID `json:"task_id"`
		}](t, data).ID
	}
	awaitQuestion := func(id ports.TaskID, site *maintenanceFixture) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; {
			_, err := d.scheduler.Tick(ctx)
			must(t, err)
			task, err := d.ClusterTask(ctx, id)
			must(t, err)
			if task.Status == "waiting_input" && !task.Placement.Reserved {
				must(t, site.node.RecordHeartbeat(ctx, d.decisionStore))
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("worker on %s did not ask for input: %s", site.node.Binding.Node, task.Status)
			}
			time.Sleep(80 * time.Millisecond)
		}
	}
	must(t, os.WriteFile(filepath.Join(peer.root, "ask"), nil, 0600))
	const westKey = "west-question"
	westSpec := spec("West question")
	westBody := jsonText(t, submitPayload("west", westSpec))
	requireInterruptedSubmit := func(code ports.ErrorCode) {
		t.Helper()
		res := send("POST", api+"board/tasks", westBody, westKey)
		if res.Code != http.StatusConflict {
			t.Fatalf("expected %s on creation: %d %s", code, res.Code, res.Body)
		}
		requireReply(t, decode[envelope.Result](t, res.Body.Bytes()), code)
	}
	// Let the real controller commit before reloading the listener policy.
	// The retry then encounters an unavailable ingress before it can read that receipt.
	gw.Backend.Ingress = workbenchReloadAfterSubmit{ingress, func() { store.Swap(cfg) }}
	requireInterruptedSubmit(ports.ErrStaleRequest)
	gw.Backend.Ingress = failIngressStart{ingress}
	requireInterruptedSubmit(ports.ErrBusy)
	gw.Backend.Ingress = ingress
	admitted := page("?node=west")
	if len(admitted.Groups) != 1 {
		t.Fatalf("interrupted submission admitted %d west tasks", len(admitted.Groups))
	}
	west := submit(westKey, "west", westSpec)
	if west != admitted.Groups[0].Root.TaskID {
		t.Fatalf("retry returned %s for the admitted task %s", west, admitted.Groups[0].Root.TaskID)
	}
	awaitQuestion(west, peer)
	if filtered := page("?node=west"); len(filtered.Groups) != 1 || filtered.Groups[0].Root.TaskID != west {
		t.Fatal("west task missing from filtered board")
	}
	must(t, os.WriteFile(filepath.Join(local.root, "ask"), nil, 0600))
	here := submit("ordinary-placement", "", spec("Ordinary placement"))
	awaitQuestion(here, local)
	all := page("")
	if len(all.Groups) != 2 || len(all.Filters.Nodes) != 2 {
		t.Fatalf("expected both nodes in one session: %+v", all)
	}
	placements := map[ports.TaskID]ports.NodeID{west: "west", here: "local"}
	for _, group := range all.Groups {
		expected := placements[group.Root.TaskID]
		if expected == "" || group.Root.Node == nil || *group.Root.Node != expected {
			t.Fatalf("placement mismatch: %+v", group.Root)
		}
		delete(placements, group.Root.TaskID)
	}
	if v := native("?node=west"); len(v.Groups) != 1 || v.Groups[0].Root.TaskID != west {
		t.Fatal("REST and browser filters disagree")
	}
	reply, _ := callMCP(t, ctx, handler, p.Token, "", "ato_execution_board", map[string]any{"node": "west"})
	requireReply(t, reply, "")
	if v := decode[ports.ExecutionBoardPage](t, reply.Data); len(v.Groups) != 1 || v.Groups[0].Root.TaskID != west {
		t.Fatal("MCP and browser filters disagree")
	}
	questions := map[ports.TaskID]ports.ExecutionQuestionRef{}
	mine := page("?assigned_to_me=true")
	for _, group := range mine.Groups {
		card := group.Root
		if len(card.Questions) != 1 || card.Questions[0].OccurrenceID == "" {
			t.Fatalf("missing inbox binding: %+v", card)
		}
		questions[card.TaskID] = card.Questions[0]
	}
	if mine.AssignedCount != 2 || len(questions) != 2 || questions[here].OccurrenceID == "" || questions[west].OccurrenceID == "" {
		t.Fatalf("expected questions from both nodes: %+v", mine)
	}
	question := questions[west]
	path := "tasks/" + string(west)
	inbox := read(path + "/inbox")
	if !strings.Contains(string(inbox), question.OccurrenceID) || !strings.Contains(string(read("tasks/"+string(here)+"/inbox")), questions[here].OccurrenceID) {
		t.Fatal("board question not bound to the inbox occurrence")
	}
	if got := read(path); !strings.Contains(string(got), string(west)) || !strings.Contains(string(got), "waiting_input") {
		t.Fatal("workbench lost the remote blocker")
	}
	// Scope changes on this login must remove the question text and its actions
	// before any mutation is admitted. Repository visibility remains intact.
	reader := p
	reader.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	cfg.Principals[p.Name] = reader
	store.Swap(cfg)
	if info := read("board/capabilities"); strings.Contains(string(info), "default_node") ||
		!slices.Equal(nodes(), []ports.NodeID{"local", "west"}) {
		t.Fatalf("read-only diagnostics require submission privileges: %s", info)
	}
	if restricted := page(""); len(restricted.Groups) != 2 || restricted.AssignedCount != 0 ||
		strings.Contains(jsonText(t, restricted), question.OccurrenceID) {
		t.Fatal("inbox retained a read-only occurrence")
	}
	answer := path + "/questions/" + string(question.QuestionID) + "/answer"
	body := map[string]any{"answer": "inspect the fixture", "occurrence_id": question.OccurrenceID}
	if blocked := send("POST", api+answer, jsonText(t, body), "workbench-denied"); blocked.Code != 403 {
		t.Fatalf("read-only session answered: %d", blocked.Code)
	}
	if blocked := send("GET", api+path+"/inbox", "", ""); blocked.Code != 403 || strings.Contains(blocked.Body.String(), question.OccurrenceID) {
		t.Fatalf("read-only session received question text: %d", blocked.Code)
	}
	cfg.Principals[p.Name] = p
	store.Swap(cfg)
	if filtered := page("?node=local"); len(filtered.Groups) != 1 || filtered.Groups[0].Root.TaskID != here {
		t.Fatal("filter changed the local assignment")
	}
	// The board's answer is admitted once and reconciled by the actual node.
	postAnswer := func() ports.ControlReceipt {
		return decode[ports.ControlReceipt](t, call("POST", answer, body, "workbench-answer"))
	}
	queued := postAnswer()
	for deadline := time.Now().Add(25 * time.Second); ; {
		_, err = d.scheduler.Tick(ctx)
		must(t, err)
		pending, err := d.PendingCommand(ctx, west)
		must(t, err)
		if pending == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("remote answer did not settle")
		}
		time.Sleep(80 * time.Millisecond)
	}
	replayed := postAnswer()
	if queued.Command == nil || !ports.Equal(queued.Command, replayed.Command) || replayed.State != ports.EffectApplied {
		t.Fatalf("same answer admitted twice or not settled: %+v", replayed)
	}
	receipt := read(path + "/decisions/" + question.OccurrenceID)
	if !strings.Contains(string(receipt), question.OccurrenceID) || strings.Contains(string(read(path+"/inbox")), question.OccurrenceID) {
		t.Fatal("answer receipt and open questions disagree")
	}

	workflow := spec("Integrated result")
	workflow["max_parallel"], workflow["integration_node_id"], workflow["final_node_id"] = 1, "local", "west"
	workflow["children"] = []any{map[string]any{
		"child_key": "produce", "execution_node_id": "west", "depends_on": []string{},
		"worker_contract": spec("Produce evidence")["worker_contract"],
	}}
	root := submit("board-workflow", "", workflow)
	var child ports.TaskID
	for deadline := time.Now().Add(35 * time.Second); ; {
		_, err = d.scheduler.Parents.Tick(ctx)
		must(t, err)
		graph, err := d.Parent(ctx, root)
		must(t, err)
		if len(graph.Children) == 1 && graph.Children[0].State == "waiting_input" {
			child = graph.Children[0].Task.ID
			must(t, peer.node.RecordHeartbeat(ctx, d.decisionStore))
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("workflow did not publish a child question: %s", graph.Status)
		}
		time.Sleep(100 * time.Millisecond)
	}
	deep := mount + "tasks/" + string(root) + "/" + string(child) + "?node=west"
	if got := send("GET", deep, "", ""); !signedInBoard(got) {
		t.Fatalf("deep link lost the login session: %d", got.Code)
	}
	lane := page("?root_task_id=" + string(root) + "&search=" + string(child))
	if len(lane.Groups) != 1 || len(lane.Groups[0].Members) != 1 {
		t.Fatalf("child lookup: %+v", lane.Groups)
	}
	group := lane.Groups[0]
	member := group.Members[0]
	if group.Root.TaskID != root || group.Root.DisplayPhase != ports.PhaseNeedsInput || member.RootTaskID != root ||
		member.TaskID != child || member.DisplayPhase != ports.PhaseNeedsInput || len(member.Questions) != 1 ||
		group.Summary.WaitingOn == nil || group.Summary.WaitingOn.TaskID != child {
		t.Fatalf("lost dependency or decision: %+v", group)
	}
	childPath := "tasks/" + string(root)
	childQuery := "?child_task_id=" + string(child)
	occurrence := member.Questions[0].OccurrenceID
	if !strings.Contains(string(read(childPath+childQuery)), string(child)) ||
		!strings.Contains(string(read(childPath+"/inbox"+childQuery)), occurrence) ||
		!strings.Contains(string(read(childPath+"?overview=true")), string(child)) {
		t.Fatal("child link lost the question or its parent")
	}
	// Withdraw only the peer grant on the same listener and cookie.
	grants := d.service.Auth.(cluster.Grants).Principals
	grant := grants[p.Name]
	grant.Repositories = map[ports.NodeID]map[ports.RepoAlias]bool{"local": {local.repo.Alias: true}}
	grants[p.Name] = grant
	store.Swap(cfg)
	remaining := page("")
	if len(remaining.Groups) != 1 || remaining.Groups[0].Root.TaskID != here || remaining.AssignedCount != 1 || slices.Contains(remaining.Filters.Nodes, "west") {
		t.Fatalf("revoked placement retained: %+v", remaining)
	}
	if found := nodes(); !slices.Equal(found, []ports.NodeID{"local"}) {
		t.Fatalf("node inventory retained revoked peer: %v", found)
	}
	for _, endpoint := range []string{path, path + "/inbox", path + "/decisions/" + question.OccurrenceID,
		"execution-board?root_task_id=" + string(west), childPath + childQuery, childPath + "/inbox" + childQuery} {
		res := send("GET", api+endpoint, "", "")
		if res.Code != 404 && res.Code != 403 || strings.Contains(res.Body.String(), question.OccurrenceID) || strings.Contains(res.Body.String(), occurrence) {
			t.Fatalf("revoked evidence on %s: %d", endpoint, res.Code)
		}
	}
}
