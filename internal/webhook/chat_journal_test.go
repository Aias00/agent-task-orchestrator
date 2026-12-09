package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type fixtureChatRuntime struct{ ChatRuntime }

func (fixtureChatRuntime) ModelEnabled() bool { return true }
func (fixtureChatRuntime) Scope(ChatMessage, ChatRoutes) (string, error) {
	return "fixture-scope", nil
}
func (fixtureChatRuntime) Redact(text string) string { return text }

func (fixtureChatRuntime) IsOperation(text string) bool {
	_, _, ok := ChatOperationCommand(text)
	return ok
}

func (fixtureChatRuntime) Admit(ctx context.Context, h ChatHost, _ ChatMessage, _ ChatRoutes, _ time.Time) (bool, error) {
	return h.AdmitTurn(ctx, ChatTurnAdmission{Scope: "fixture-scope"})
}

func TestChatHostRejectsUnscopedOperationsBeforeTransport(t *testing.T) {
	const endpoint = "http://127.0.0.1:8765" + submitPath
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	cfg.feishu.acceptGroupText = true
	cfg.chatAccess = chatAccess{Actions: true, Operations: true, Worktrees: []string{"demo", "other"}}
	cfg.endpoint, cfg.token = endpoint, fixtureBearer
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	h := newIngress(db, cfg)
	h.ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("denied operation reached transport: %s %s", r.Method, r.URL.Path)
		return nil, nil
	})
	sendConversation(t, h, "om_scope", "oc_example", "", "", `/ato op list {"repo":"other"}`)
	host := chatHost{store: db, cfg: cfg, ato: h.ato}
	turn, err := host.NextTurn(t.Context())
	if err != nil || turn.Key == "" {
		t.Fatalf("missing authenticated turn: %+v %v", turn, err)
	}
	for _, tc := range []struct {
		op   ports.Operation
		code string
	}{{ports.OpList, "operation_repo"}, {ports.OpRuntimeDrain, "operation_unknown"}, {ports.OpAnswer, "operation_unknown"}} {
		_, code, err := host.CallOperation(t.Context(), turn.Key, tc.op)
		if err != nil || code != tc.code {
			t.Errorf("%s: code %q, err %v", tc.op, code, err)
		}
	}
	if _, ok := host.WorktreeFacts(t.Context(), turn.Key, "other"); ok {
		t.Fatal("host disclosed worktrees outside the turn route")
	}
	if revision, rejection := host.AppendAssociatedInput(t.Context()); revision != 0 || rejection != "" {
		t.Fatal("host accepted an append without an authenticated associated control")
	}
	if _, err := host.AdmitTurn(t.Context(), ChatTurnAdmission{Scope: "fixture-scope"}); err != errChatScope {
		t.Fatalf("host accepted an admission outside authenticated ingress: %v", err)
	}
}

func TestChatHostRequiresPersonalSessionForRuntimeAdmission(t *testing.T) {
	const endpoint = "http://127.0.0.1:8765" + submitPath
	ctx := t.Context()
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	cfg.feishu.acceptGroupText = true
	cfg.chatAccess = chatAccess{Actions: true, Operations: true}
	cfg.endpoint, cfg.token = endpoint, fixtureBearer
	r := cfg.routes["oc_example"]
	r.node = "node-a"
	cfg.routes["oc_example"] = r
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	host := chatHost{store: db, cfg: cfg, ato: ingress.ato}
	ingress.ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/api/v1/repositories" {
			t.Fatalf("runtime admission reached ATO: %s %s", req.Method, req.URL.Path)
		}
		// The receiver's repository coverage matches the node-pinned route.
		w := httptest.NewRecorder()
		writeJSON(w, envelope.OK(map[string]any{"repositories": []map[string]string{{"alias": r.repo}}}))
		return w.Result(), nil
	})
	for _, mode := range []ports.DrainMode{ports.Drain, ports.Open} {
		messageID := "om_runtime_" + string(mode)
		sendConversation(t, ingress, messageID, "oc_example", "", "", fmt.Sprintf(`/ato op runtime_drain {"mode":%q}`, mode))
		turn, err := host.NextTurn(ctx)
		if err != nil || turn.ID != messageID {
			t.Fatalf("missing authenticated turn: %+v %v", turn, err)
		}
		result, code, err := host.CallOperation(ctx, turn.Key, ports.OpRuntimeDrain)
		if err != nil || code != "operation_personal" || result.OK {
			t.Fatalf("mode %s: code %q, result %+v, err %v", mode, code, result, err)
		}
		stored, err := db.chatTurn(ctx, turn.Key)
		if err != nil || stored.OperationStarted {
			t.Fatalf("runtime admission reserved a mutation: %+v %v", stored, err)
		}
		if err := host.RecordReply(ctx, turn.Key, "", "done", code, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChatHostChecksBothIssueProjectsBeforeRelating(t *testing.T) {
	const endpoint = "http://127.0.0.1:8765" + submitPath
	const (
		projectA = "project-00000000000000000000000000000001"
		projectB = "project-00000000000000000000000000000002"
		issueA   = "issue-00000000000000000000000000000001"
		issueB   = "issue-00000000000000000000000000000002"
		issueC   = "issue-00000000000000000000000000000003"
	)
	ctx := t.Context()
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	cfg.feishu.acceptGroupText = true
	cfg.chatAccess = chatAccess{Actions: true, Operations: true}
	cfg.endpoint, cfg.token = endpoint, fixtureBearer
	r := cfg.routes["oc_example"]
	r.project = projectA
	cfg.routes["oc_example"] = r
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	h := newIngress(db, cfg)
	const issuesPath = "/api/v1/issues/"
	projects := map[string]ports.ProjectID{issueA: projectA, issueB: projectB, issueC: projectA}
	var requests []string
	h.ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.Method+" "+req.URL.Path)
		w := httptest.NewRecorder()
		id := strings.TrimPrefix(req.URL.Path, issuesPath)
		switch req.Method {
		case http.MethodGet:
			if projects[id] == "" {
				t.Fatalf("unexpected issue lookup: %s", req.URL.Path)
			}
			writeJSON(w, envelope.OK(ports.Issue{ID: ports.IssueID(id), Project: projects[id]}))
		case http.MethodPost:
			var body struct {
				Related string `json:"related_issue_id"`
			}
			if json.NewDecoder(req.Body).Decode(&body) != nil || body.Related != issueC || req.Header.Get("Idempotency-Key") == "" {
				t.Fatalf("unexpected relationship mutation: %s, %+v", req.URL.Path, body)
			}
			writeJSON(w, envelope.OK(map[string]any{}))
		default:
			t.Fatalf("unexpected issue method: %s", req.Method)
		}
		return w.Result(), nil
	})
	host := chatHost{store: db, cfg: cfg, ato: h.ato}
	for _, tc := range []struct{ messageID, related, code string }{
		{"om_relate_outside", issueB, "operation_repo"}, {"om_relate_inside", issueC, ""},
	} {
		requests = nil
		sendConversation(t, h, tc.messageID, "oc_example", "", "",
			fmt.Sprintf(`/ato op issue_relate {"issue_id":%q,"related_issue_id":%q,"revision":1}`, issueA, tc.related))
		turn, err := host.NextTurn(ctx)
		if err != nil || turn.Key == "" {
			t.Fatalf("missing authenticated turn: %+v %v", turn, err)
		}
		result, code, err := host.CallOperation(ctx, turn.Key, catalog.IssueRelate)
		want := []string{"GET " + issuesPath + issueA, "GET " + issuesPath + tc.related}
		if tc.code == "" {
			want = append(want, "POST "+issuesPath+issueA+"/relationships")
		}
		if err != nil || code != tc.code || result.OK != (tc.code == "") || !slices.Equal(requests, want) {
			t.Fatalf("related issue %s: code %q, result OK %t, requests %v, err %v", tc.related, code, result.OK, requests, err)
		}
		stored, err := host.NextTurn(ctx)
		if err != nil || stored.OperationStarted != (tc.code == "") {
			t.Fatalf("unexpected operation reservation: %+v %v", stored, err)
		}
		if err := host.RecordReply(ctx, turn.Key, "", "done", code, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChatHostAuthorizesIssueOperationTasks(t *testing.T) {
	const (
		endpoint      = "http://127.0.0.1:8765" + submitPath
		projectA      = "project-00000000000000000000000000000001"
		issue         = "issue-00000000000000000000000000000001"
		otherIssue    = "issue-00000000000000000000000000000002"
		dispatch      = "dispatch-00000000000000000000000000000001"
		otherDispatch = "dispatch-00000000000000000000000000000002"
		outsideChild  = "task-00000000000000000000000000000003"
		path          = "/api/v1/issues/" + issue
	)
	ctx := t.Context()
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	cfg.feishu.acceptGroupText = true
	cfg.chatAccess = chatAccess{Actions: true, Operations: true}
	cfg.endpoint, cfg.token = endpoint, fixtureBearer
	for _, chat := range []string{"oc_example", "oc_other"} {
		r := cfg.routes[chat]
		r.project = projectA
		cfg.routes[chat] = r
	}
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	sendConversation(t, ingress, "om_own_task", "oc_example", "", "", "/ato run in-route task")
	sendConversation(t, ingress, "om_other_task", "oc_other", "", "", "/ato run out-of-route task")
	// ATO already links both tasks to the issue. The second binding is held
	// by another conversation and is outside the requesting route.
	for _, binding := range []struct{ task, message, issue, dispatch string }{
		{fixtureTaskID, "om_own_task", issue, dispatch},
		{otherTaskID, "om_other_task", otherIssue, otherDispatch},
	} {
		if err := expectOne(db.db.ExecContext(ctx, `UPDATE jobs SET state='submitted',task_id=?,issue_id=?,dispatch_id=? WHERE message_id=?`,
			binding.task, binding.issue, binding.dispatch, binding.message)); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]ports.IssueTaskLink{
		fixtureTaskID: {Issue: issue, Root: fixtureTaskID},
		otherTaskID:   {Issue: issue, Root: otherTaskID},
	}
	workflow := ports.IssueWorkflow{Repair: &ports.IssueRepair{
		Request: ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: otherTaskID}},
	}}
	var requests []string
	ingress.ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
		call := req.Method + " " + req.URL.Path
		requests = append(requests, call)
		w := httptest.NewRecorder()
		switch call {
		case "GET " + path:
			writeJSON(w, envelope.OK(ports.Issue{ID: issue, Project: projectA}))
		case "GET " + path + "/dispatches/" + dispatch:
			writeJSON(w, envelope.OK(ports.DispatchReceipt{ID: dispatch, Issue: issue, State: ports.DispatchAccepted, Root: fixtureTaskID}))
		case "GET " + path + "/dispatches/" + otherDispatch:
			writeJSON(w, envelope.OK(ports.IssueDispatchDetail{
				DispatchReceipt: ports.DispatchReceipt{ID: otherDispatch, Issue: issue, State: ports.DispatchAccepted, Root: otherTaskID},
				Repository:      "demo", Plan: &ports.DispatchPlan{Objective: "private plan"},
			}))
		case "GET /api/v1/issues/" + otherIssue + "/dispatches/" + otherDispatch:
			writeJSON(w, envelope.OK(ports.DispatchReceipt{ID: otherDispatch, Issue: otherIssue, State: ports.DispatchAccepted, Root: otherTaskID}))
		case "GET " + path + "/task-links":
			writeJSON(w, envelope.OK([]ports.IssueTaskLink{links[fixtureTaskID], links[otherTaskID]}))
		case "GET " + submitPath:
			writeJSON(w, envelope.OK(map[string]any{"tasks": []map[string]string{
				{"task_id": fixtureTaskID, "repo": "demo", "status": "running"},
				{"task_id": otherTaskID, "repo": "demo", "status": "running"},
			}, "next_cursor": otherTaskID, "has_more": true}))
		case "GET /api/v1/action-items":
			writeJSON(w, envelope.OK(ports.ActionItemsPage{Items: []ports.ActionItem{
				{TaskID: fixtureTaskID, Repo: "demo", Type: ports.ActionQuestion},
				{TaskID: otherTaskID, Repo: "demo", Type: ports.ActionQuestion},
			}, Count: 2, HasMore: true, NextCursor: new("receiver-wide-cursor")}))
		case "GET " + submitPath + "/" + fixtureTaskID:
			writeJSON(w, envelope.OK(map[string]string{"task_id": fixtureTaskID, "repo": "demo", "status": "running"}))
		case "GET " + submitPath + "/" + otherTaskID:
			writeJSON(w, envelope.OK(map[string]string{"task_id": otherTaskID, "repo": "demo", "status": "running"}))
		case "GET " + submitPath + "/" + fixtureTaskID + "/surface", "POST " + submitPath + "/" + fixtureTaskID + "/stop":
			writeJSON(w, envelope.OK(map[string]string{"task_id": outsideChild, "status": "running"}))
		case "GET " + path + "/workflow", "POST " + path + "/workflow":
			writeJSON(w, envelope.OK(workflow))
		case "POST " + path + "/task-links":
			var args map[string]any
			if json.NewDecoder(req.Body).Decode(&args) != nil || (args["task_id"] != fixtureTaskID && args["root_task_id"] != fixtureTaskID) ||
				req.Header.Get("Idempotency-Key") == "" {
				t.Fatalf("unexpected link mutation: %v", args)
			}
			writeJSON(w, envelope.OK(map[string]any{}))
		case "POST " + path + "/deliveries":
			var args struct {
				TaskID string `json:"task_id"`
			}
			if json.NewDecoder(req.Body).Decode(&args) != nil || links[args.TaskID].Root == "" || req.Header.Get("Idempotency-Key") == "" {
				t.Fatalf("unexpected delivery mutation: %+v", args)
			}
			writeJSON(w, envelope.OK(links[args.TaskID]))
		case "GET " + path + "/tasks/" + fixtureTaskID, "GET " + path + "/tasks/" + otherTaskID:
			taskID := string(links[strings.TrimPrefix(req.URL.Path, path+"/tasks/")].Root)
			if child := req.URL.Query().Get("child_task_id"); child == outsideChild && taskID == fixtureTaskID {
				taskID = child
			}
			writeJSON(w, envelope.OK(map[string]string{"task_id": taskID, "status": "running"}))
		case "POST " + path + "/workflow/evidence":
			var body struct{ Target ports.TeamTaskTarget }
			if json.NewDecoder(req.Body).Decode(&body) != nil || body.Target.TaskID != fixtureTaskID || body.Target.ChildTaskID != nil {
				t.Fatalf("out-of-route evidence request: %+v", body)
			}
			writeJSON(w, envelope.OK(ports.TeamTaskFacts{Target: body.Target, State: "running"}))
		case "POST " + path + "/dispatches":
			var body struct {
				Continuation ports.Continuation `json:"continuation"`
			}
			if json.NewDecoder(req.Body).Decode(&body) != nil || body.Continuation.Target.TaskID != fixtureTaskID ||
				body.Continuation.Target.ChildTaskID != nil || req.Header.Get("Idempotency-Key") == "" {
				t.Fatalf("unexpected dispatch: %+v", body)
			}
			writeJSON(w, envelope.OK(ports.DispatchReceipt{ID: dispatch, Issue: issue, State: ports.DispatchPending}))
		default:
			t.Fatalf("unexpected request: %s", call)
		}
		return w.Result(), nil
	})
	host := chatHost{store: db, cfg: cfg, ato: ingress.ato}
	taskChecks := []string{"GET " + path + "/dispatches/" + dispatch, "GET " + submitPath + "/" + fixtureTaskID}
	const continuation = `"repo":"demo","request":"continue the task","revision":1,"continuation":{"run_id":"run-00000000000000000000000000000001","product_id":"product-0000000000000000000000000000000000000000000000000000000000000001","generation":1,"material":"continue the task","target":%s}`
	for _, tc := range []struct {
		name         string
		op           ports.Operation
		fields       string
		checks       []string
		target       string
		wantReserved bool
	}{
		{"link by task ID outside route", catalog.IssueLink, fmt.Sprintf(`"task_id":%q,"revision":1`, otherTaskID), nil, "", false},
		{"link by task ID in route", catalog.IssueLink, fmt.Sprintf(`"task_id":%q,"revision":1`, fixtureTaskID), taskChecks, "POST " + path + "/task-links", true},
		{"link by root ID outside route", catalog.IssueLink, fmt.Sprintf(`"root_task_id":%q,"revision":1`, otherTaskID), nil, "", false},
		{"link by root ID in route", catalog.IssueLink, fmt.Sprintf(`"root_task_id":%q,"revision":1`, fixtureTaskID), taskChecks, "POST " + path + "/task-links", true},
		{"deliver outside route", catalog.IssueDelivery, fmt.Sprintf(`"task_id":%q,"revision":1,"url":"https://example.test/result"`, otherTaskID), nil, "", false},
		{"deliver in route", catalog.IssueDelivery, fmt.Sprintf(`"task_id":%q,"revision":1,"url":"https://example.test/result"`, fixtureTaskID), taskChecks, "POST " + path + "/deliveries", true},
		{"read root outside route", catalog.IssueTaskRead, fmt.Sprintf(`"root_task_id":%q`, otherTaskID), nil, "", false},
		{"read root in route", catalog.IssueTaskRead, fmt.Sprintf(`"root_task_id":%q`, fixtureTaskID), taskChecks, "GET " + path + "/tasks/" + fixtureTaskID, false},
		{"read child outside route", catalog.IssueTaskRead, fmt.Sprintf(`"root_task_id":%q,"child_task_id":%q`, fixtureTaskID, outsideChild), taskChecks, "", false},
		{"evidence root outside route", catalog.TeamTaskFacts, fmt.Sprintf(`"target":{"task_id":%q}`, otherTaskID), nil, "", false},
		{"evidence child outside route", catalog.TeamTaskFacts, fmt.Sprintf(`"target":{"task_id":%q,"child_task_id":%q}`, fixtureTaskID, outsideChild), taskChecks, "", false},
		{"evidence root in route", catalog.TeamTaskFacts, fmt.Sprintf(`"target":{"task_id":%q}`, fixtureTaskID), taskChecks, "POST " + path + "/workflow/evidence", false},
		{"dispatch continuation root outside route", catalog.IssueDispatch, fmt.Sprintf(continuation, fmt.Sprintf(`{"task_id":%q}`, otherTaskID)), nil, "", false},
		{"dispatch continuation child outside route", catalog.IssueDispatch, fmt.Sprintf(continuation, fmt.Sprintf(`{"task_id":%q,"child_task_id":%q}`, fixtureTaskID, outsideChild)), taskChecks, "", false},
		{"dispatch continuation in route", catalog.IssueDispatch, fmt.Sprintf(continuation, fmt.Sprintf(`{"task_id":%q}`, fixtureTaskID)), taskChecks, "POST " + path + "/dispatches", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests = nil
			messageID := "om_" + strings.ReplaceAll(tc.name, " ", "_")
			sendConversation(t, ingress, messageID, "oc_example", "", "",
				fmt.Sprintf(`/ato op %s {"issue_id":%q,%s}`, tc.op, issue, tc.fields))
			turn, err := host.NextTurn(ctx)
			if err != nil || turn.ID != messageID {
				t.Fatalf("missing authenticated turn: %+v %v", turn, err)
			}
			result, code, err := host.CallOperation(ctx, turn.Key, tc.op)
			wantCode, wantRequests := "operation_task", append([]string{"GET " + path}, tc.checks...)
			if tc.target != "" {
				wantCode = ""
				wantRequests = append(wantRequests, tc.target)
			}
			if err != nil || code != wantCode || result.OK != (tc.target != "") || !slices.Equal(requests, wantRequests) {
				t.Errorf("code %q, result OK %t, requests %v, err %v", code, result.OK, requests, err)
			}
			stored, err := db.chatTurn(ctx, turn.Key)
			if err != nil || stored.OperationStarted != tc.wantReserved {
				t.Errorf("unexpected operation reservation: %+v %v", stored, err)
			}
			if err := host.RecordReply(ctx, turn.Key, "", "done", code, time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, tc := range []struct {
		name, args, code string
		op               ports.Operation
		checks           []string
	}{
		{"native child read", fmt.Sprintf(`{"task_id":%q,"child_task_id":%q}`, fixtureTaskID, outsideChild), "operation_task", ports.OpTaskSurface, taskChecks},
		{"native child stop", fmt.Sprintf(`{"task_id":%q,"child_task_id":%q}`, fixtureTaskID, outsideChild), "operation_task", ports.OpStop, taskChecks},
		{"workflow read", fmt.Sprintf(`{"issue_id":%q}`, issue), "operation_personal", catalog.TeamWorkflowGet, nil},
		{"workflow repair reconcile", fmt.Sprintf(`{"issue_id":%q,"action":"reconcile_repair","revision":1,"reason":"reconcile the repair"}`, issue), "operation_personal", catalog.TeamWorkflowAction, nil},
		{"issue timeline", fmt.Sprintf(`{"issue_id":%q}`, issue), "operation_personal", catalog.IssueTimeline, nil},
		{"issue subscription events", fmt.Sprintf(`{"issue_id":%q}`, issue), "operation_personal", catalog.IssueSubscriptionEvents, nil},
		{"issue insights", fmt.Sprintf(`{"issue_id":%q}`, issue), "operation_personal", catalog.IssueInsights, nil},
		{"project insights", fmt.Sprintf(`{"project_id":%q}`, projectA), "operation_personal", catalog.ProjectInsights, nil},
		{"mixed issue links", fmt.Sprintf(`{"issue_id":%q}`, issue), "operation_personal", catalog.IssueLinks, nil},
		{"dispatch detail outside route", fmt.Sprintf(`{"issue_id":%q,"dispatch_id":%q}`, issue, otherDispatch), "operation_personal", catalog.IssueDispatchGet, nil},
		{"task list in shared repo", `{"repo":"demo","limit":2}`, "operation_personal", ports.OpList, nil},
		{"action items in shared repo", `{"repo":"demo","limit":2}`, "operation_personal", ports.OpActionItems, nil},
		{"task list without repo", `{}`, "operation_personal", ports.OpList, nil},
		{"action items without repo", `{}`, "operation_personal", ports.OpActionItems, nil},
		{"dispatch with shadow target", fmt.Sprintf(`{"issue_id":%q,"repo":"demo","request":"continue the task","continuation":{"Target":{"child_task_id":%q},"target":{"task_id":%q}}}`, issue, outsideChild, fixtureTaskID), "operation_arguments", catalog.IssueDispatch, []string{"GET " + path}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests = nil
			messageID := "om_" + strings.ReplaceAll(tc.name, " ", "_")
			sendConversation(t, ingress, messageID, "oc_example", "", "", fmt.Sprintf(`/ato op %s %s`, tc.op, tc.args))
			turn, err := host.NextTurn(ctx)
			if err != nil || turn.ID != messageID {
				t.Fatalf("missing authenticated turn: %+v %v", turn, err)
			}
			result, code, err := host.CallOperation(ctx, turn.Key, tc.op)
			if err != nil || code != tc.code || result.OK || len(result.Data) != 0 || !slices.Equal(requests, tc.checks) {
				t.Errorf("code %q, result %+v, requests %v, err %v", code, result, requests, err)
			}
			stored, err := db.chatTurn(ctx, turn.Key)
			if err != nil || stored.OperationStarted {
				t.Errorf("unexpected operation reservation: %+v %v", stored, err)
			}
			if err := host.RecordReply(ctx, turn.Key, "", "done", code, time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestChatHostScopesIssueAttachmentsAndTemplates(t *testing.T) {
	const (
		endpoint     = "http://127.0.0.1:8765" + submitPath
		project      = "project-00000000000000000000000000000001"
		issue        = "issue-00000000000000000000000000000001"
		issuePath    = "/api/v1/issues/" + issue
		templatePath = "/api/v1/projects/" + project + "/templates"
		commit       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	ctx := t.Context()
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	cfg.feishu.acceptGroupText = true
	cfg.chatAccess = chatAccess{Actions: true, Operations: true}
	cfg.endpoint, cfg.token = endpoint, fixtureBearer
	r := cfg.routes["oc_example"]
	r.project, r.repo = project, "demo"
	cfg.routes["oc_example"] = r
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	host := chatHost{store: db, cfg: cfg, ato: ingress.ato}

	// Both repositories belong to the project and the receiver may read both.
	// The conversation grants access to demo only.
	var requests []string
	ingress.ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
		call := req.Method + " " + req.URL.Path
		requests = append(requests, call)
		w := httptest.NewRecorder()
		switch call {
		case "GET " + issuePath:
			writeJSON(w, envelope.OK(ports.Issue{ID: issue, Project: project}))
		case "POST " + issuePath + "/comments":
			var comment ports.IssueComment
			if err := json.NewDecoder(req.Body).Decode(&comment); err != nil || req.Header.Get("Idempotency-Key") == "" {
				t.Fatalf("invalid comment submission: %+v %v", comment, err)
			}
			writeJSON(w, envelope.OK(ports.IssueEvent{Issue: issue, Kind: "issue.commented", Comment: &comment}))
		case "GET " + issuePath + "/attachments/attachment-other":
			writeJSON(w, envelope.OK(ports.Attachment{Text: "private Git content",
				Git: &ports.GitAttachment{Repository: "other", Commit: commit, Path: "notes.txt"}}))
		case "GET " + templatePath:
			writeJSON(w, envelope.OK(ports.ProjectPage[ports.IssueTemplate]{Items: []ports.IssueTemplate{
				{ID: "demo-template", Project: project, Repository: "demo", Spec: json.RawMessage(`{"objective":"demo"}`)},
				{ID: "other-template", Project: project, Repository: "other", Node: new(ports.NodeID("node-b")),
					Spec: json.RawMessage(`{"objective":"private work"}`)},
			}, NextCursor: "receiver-wide-cursor", HasMore: true}))
		default:
			t.Fatalf("unexpected request: %s", call)
		}
		return w.Result(), nil
	})
	demo := fmt.Sprintf(`{"name":"demo","git":{"repo":"demo","commit":%q,"path":"notes.txt"}}`, commit)
	other := fmt.Sprintf(`{"name":"other","Git":{"Repo":"other","commit":%q,"path":"notes.txt"}}`, commit)
	comment := func(attachments string) string {
		return fmt.Sprintf(`{"issue_id":%q,"revision":1,"text":"Review notes","attachments":[%s]}`, issue, attachments)
	}
	for _, tc := range []struct {
		name, args, code string
		op               ports.Operation
		checks           []string
	}{
		{"scoped_comment", comment(demo), "", catalog.IssueComment, []string{"GET " + issuePath, "POST " + issuePath + "/comments"}},
		{"mixed_comment", comment(demo + "," + other), "operation_repo", catalog.IssueComment, []string{"GET " + issuePath}},
		{"attachment_read", fmt.Sprintf(`{"issue_id":%q,"attachment_id":"attachment-other"}`, issue), "operation_personal", catalog.IssueAttachment, nil},
		{"template_list", fmt.Sprintf(`{"project_id":%q,"limit":2}`, project), "operation_personal", catalog.TemplateList, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests = nil
			messageID := "om_" + tc.name
			sendConversation(t, ingress, messageID, "oc_example", "", "", fmt.Sprintf("/ato op %s %s", tc.op, tc.args))
			turn, err := host.NextTurn(ctx)
			if err != nil || turn.ID != messageID {
				t.Fatalf("missing authenticated turn: %+v %v", turn, err)
			}
			result, code, err := host.CallOperation(ctx, turn.Key, tc.op)
			allowed := tc.code == ""
			if err != nil || code != tc.code || result.OK != allowed || !allowed && len(result.Data) != 0 || !slices.Equal(requests, tc.checks) {
				t.Errorf("code %q, result %+v, requests %v, err %v", code, result, requests, err)
			}
			stored, err := db.chatTurn(ctx, turn.Key)
			if err != nil || stored.OperationStarted != allowed {
				t.Errorf("unexpected operation reservation: %+v %v", stored, err)
			}
			if err := host.RecordReply(ctx, turn.Key, "", "done", code, time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestChatHostRequiresPersonalSessionToRevokeProjectResource(t *testing.T) {
	const (
		endpoint = "http://127.0.0.1:8765" + submitPath
		project  = "project-00000000000000000000000000000001"
	)
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	cfg.feishu.acceptGroupText = true
	cfg.chatAccess = chatAccess{Actions: true, Operations: true}
	cfg.endpoint, cfg.token = endpoint, fixtureBearer
	for chat, repo := range map[string]string{"oc_example": "demo", "oc_other": "other"} {
		r := cfg.routes[chat]
		r.project, r.repo = project, repo
		cfg.routes[chat] = r
	}
	ctx := t.Context()
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	host := chatHost{store: db, cfg: cfg, ato: ingress.ato}
	for _, resource := range []ports.ProjectResource{
		{ID: "resource-00000000000000000000000000000001", Project: project, Repository: "demo"},
		{ID: "resource-00000000000000000000000000000002", Project: project, Repository: "other"},
	} {
		t.Run(string(resource.Repository), func(t *testing.T) {
			calls := 0
			ingress.ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
				w := httptest.NewRecorder()
				writeJSON(w, envelope.OK(resource))
				return w.Result(), nil
			})
			messageID := "om_revoke_" + string(resource.Repository)
			sendConversation(t, ingress, messageID, "oc_example", "", "",
				fmt.Sprintf(`/ato op project_resource_revoke {"project_id":%q,"resource_id":%q}`, resource.Project, resource.ID))
			turn, err := host.NextTurn(ctx)
			if err != nil || turn.ID != messageID {
				t.Fatalf("missing authenticated turn: %+v %v", turn, err)
			}
			result, code, err := host.CallOperation(ctx, turn.Key, ports.OpProjectResourceRevoke)
			if err != nil || code != "operation_personal" || result.OK || calls != 0 {
				t.Errorf("code %q, result OK %t, requests %d, err %v", code, result.OK, calls, err)
			}
			stored, err := db.chatTurn(ctx, turn.Key)
			if err != nil || stored.OperationStarted {
				t.Errorf("unexpected revoke reservation: %+v %v", stored, err)
			}
			if err := host.RecordReply(ctx, turn.Key, "", "done", code, time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestChatHostScopesProjectResourceOperations(t *testing.T) {
	const (
		endpoint = "http://127.0.0.1:8765" + submitPath
		project  = "project-00000000000000000000000000000001"
		path     = "/api/v1/projects/" + project + "/resources"
		nodes    = "/api/v1/projects/" + project + "/resource-nodes"
	)
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	cfg.feishu.acceptGroupText = true
	cfg.chatAccess = chatAccess{Actions: true, Operations: true}
	cfg.endpoint, cfg.token = endpoint, fixtureBearer
	for chat, node := range map[string]string{"oc_example": "node-a", "oc_other": ""} {
		r := cfg.routes[chat]
		r.project, r.repo, r.node = project, "demo", node
		cfg.routes[chat] = r
	}
	ctx := t.Context()
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	host := chatHost{store: db, cfg: cfg, ato: ingress.ato}

	// The receiver can list both repositories and capture on either node for demo.
	// The conversation grants access only to demo on node-a.
	var requests []string
	ingress.ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.Method+" "+req.URL.Path)
		if req.Header.Get("Authorization") != "Bearer "+fixtureBearer {
			t.Fatalf("unexpected resource request: %s %s", req.Method, req.URL.Path)
		}
		w := httptest.NewRecorder()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == nodes:
			writeJSON(w, envelope.OK([]ports.NodeID{"node-a", "node-b"}))
		case req.Method == http.MethodGet && req.URL.Path == path:
			writeJSON(w, envelope.OK(ports.ProjectPage[ports.ProjectResource]{Items: []ports.ProjectResource{
				{Project: project, Repository: "demo", Nodes: []ports.NodeID{"node-a"}},
				{Project: project, Repository: "other", Selected: []string{"private.txt"}},
			}, NextCursor: "receiver-wide-cursor", HasMore: true}))
		case req.Method == http.MethodPost && req.URL.Path == path:
			var capture ports.CaptureProjectResource
			if err := json.NewDecoder(req.Body).Decode(&capture); err != nil || capture.Repository != "demo" || req.Header.Get("Idempotency-Key") == "" {
				t.Fatalf("missing capture route or receipt key: %+v %v", capture, err)
			}
			writeJSON(w, envelope.OK(ports.ProjectResource{Project: project, Repository: capture.Repository, Nodes: capture.Nodes}))
		default:
			t.Fatalf("unexpected method: %s", req.Method)
		}
		return w.Result(), nil
	})
	for _, tc := range []struct {
		name, chat, args, code string
		op                     ports.Operation
	}{
		{"list", "oc_example", `,"limit":1`, "operation_personal", ports.OpProjectResourceList},
		{"nodes", "oc_example", `,"repo":"demo"`, "operation_personal", ports.OpProjectResourceNodes},
		{"capture_other", "oc_example", `,"repo":"demo","nodes":["node-b"]`, "operation_personal", ports.OpProjectResourceCapture},
		{"capture_mixed", "oc_example", `,"repo":"demo","nodes":["node-a","node-b"]`, "operation_personal", ports.OpProjectResourceCapture},
		{"capture_unpinned", "oc_other", `,"repo":"demo","nodes":["node-a"]`, "operation_personal", ports.OpProjectResourceCapture},
		{"capture_allowed", "oc_example", `,"repo":"demo","nodes":["node-a"]`, "", ports.OpProjectResourceCapture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests = nil
			messageID := "om_" + tc.name
			sendConversation(t, ingress, messageID, tc.chat, "", "", fmt.Sprintf(`/ato op %s {"project_id":%q%s}`, tc.op, project, tc.args))
			turn, err := host.NextTurn(ctx)
			if err != nil || turn.ID != messageID {
				t.Fatalf("missing authenticated turn: %+v %v", turn, err)
			}
			result, code, err := host.CallOperation(ctx, turn.Key, tc.op)
			var wantRequests []string
			allowed := tc.code == ""
			if allowed {
				wantRequests = []string{"POST " + path}
				var resource ports.ProjectResource
				if !decodeObject(result.Data, &resource) || !slices.Equal(resource.Nodes, []ports.NodeID{"node-a"}) {
					t.Errorf("wrong resource placement: %s", result.Data)
				}
			} else if len(result.Data) != 0 {
				t.Errorf("resource data disclosed for denied operation: %s", result.Data)
			}
			if err != nil || code != tc.code || result.OK != allowed || !slices.Equal(requests, wantRequests) {
				t.Errorf("code %q, result OK %t, requests %v, err %v", code, result.OK, requests, err)
			}
			stored, err := db.chatTurn(ctx, turn.Key)
			if err != nil || stored.OperationStarted != allowed {
				t.Errorf("unexpected resource reservation: %+v %v", stored, err)
			}
			if err := host.RecordReply(ctx, turn.Key, "", "done", code, time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestChatHistoryUsesPersistedTurnScope(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), "http://127.0.0.1:8765"+submitPath)
	host := chatHost{store: db}
	admit := func(id, sender, parent, scope, prompt string, threaded bool) ChatTurnRecord {
		t.Helper()
		m := message{provider: "feishu", tenant: "tenant_example", app: "cli_example", chat: "oc_example",
			id: id, parent: parent, sender: sender, kind: ChatTurn, material: prompt, threaded: threaded, chatFallback: true}
		admitter := chatHost{store: db, inbound: &chatAdmission{message: m, now: now}}
		_, err := admitter.AdmitTurn(ctx, ChatTurnAdmission{Scope: scope, Summary: []ChatSummaryItem{{Label: "choice", MessageID: id}}})
		if err != nil {
			t.Fatal(err)
		}
		turn, err := host.NextTurn(ctx)
		if err != nil || turn.ID != id {
			t.Fatalf("missing turn %s: %+v %v", id, turn, err)
		}
		return turn
	}
	finish := func(turn ChatTurnRecord, answer string) {
		t.Helper()
		if err := host.RecordReply(ctx, turn.Key, answer, "done", "", now); err != nil {
			t.Fatal(err)
		}
	}
	own := admit("om_own", "ou_first", "", "scope-first", "own prompt", true)
	finish(own, "own answer")
	other := admit("om_other", "ou_second", "", "scope-second", "other prompt", true)
	finish(other, "other answer")
	current := admit("om_current", "ou_first", own.ID, own.Scope, "own followup", true)
	if current.Conversation == "" || current.Conversation != own.Conversation || current.Conversation == other.Conversation {
		t.Fatalf("fixture needs two distinct topics: %+v %+v", current, other)
	}
	forged := other
	forged.Key = current.Key
	history, err := host.RecentTurns(ctx, forged, time.Time{}, 5)
	if err != nil || !slices.Equal(history, []ChatExchange{{Prompt: "own prompt", Answer: "own answer"}}) {
		t.Fatalf("history did not stay with the persisted turn: %+v %v", history, err)
	}
	records, err := host.SummaryRecords(ctx, forged, time.Time{}, 0)
	if err != nil || len(records) != 1 || records[0].MessageID != own.ID {
		t.Fatalf("summaries did not stay with the persisted turn: %+v %v", records, err)
	}
	sources, err := host.AlternativeSources(ctx, forged, "choice")
	if err != nil || !slices.Equal(sources, []ChatSource{{MessageID: own.ID, Text: "own prompt"}}) {
		t.Fatalf("sources did not stay with the persisted turn: %+v %v", sources, err)
	}
	finish(current, "own followup answer")
	legacy := admit("om_legacy", "ou_first", "", "legacy-first", "legacy prompt", false)
	finish(legacy, "legacy answer")
	legacyCurrent := admit("om_legacy_current", "ou_first", legacy.ID, legacy.Scope, "legacy followup", false)
	if legacyCurrent.Conversation != "" || legacyCurrent.Previous != legacy.Key {
		t.Fatalf("fixture needs a legacy predecessor: %+v", legacyCurrent)
	}
	legacyCurrent.Scope, legacyCurrent.Previous = other.Scope, other.Key
	history, err = host.RecentTurns(ctx, legacyCurrent, time.Time{}, 5)
	if err != nil || !slices.Equal(history, []ChatExchange{{Prompt: "legacy prompt", Answer: "legacy answer"}}) {
		t.Fatalf("legacy history did not stay with the persisted predecessor: %+v %v", history, err)
	}
}

func TestChatCleanupListUsesPersistedTurn(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), "http://127.0.0.1:8765"+submitPath)
	host := chatHost{store: db}
	admit := func(id, chat, sender, parent, scope string) ChatTurnRecord {
		t.Helper()
		m := message{provider: "feishu", tenant: "tenant_example", app: "cli_example", chat: chat,
			id: id, parent: parent, sender: sender, kind: ChatTurn, material: "cleanup fixture", threaded: true, chatFallback: true}
		admitter := chatHost{store: db, inbound: &chatAdmission{message: m, now: now}}
		if _, err := admitter.AdmitTurn(ctx, ChatTurnAdmission{Scope: scope}); err != nil {
			t.Fatal(err)
		}
		turn, err := host.NextTurn(ctx)
		if err != nil || turn.ID != id {
			t.Fatalf("missing turn %s: %+v %v", id, turn, err)
		}
		return turn
	}
	deliverList := func(turn ChatTurnRecord, list string) string {
		t.Helper()
		if err := host.RecordCleanupList(ctx, turn.Key, []byte(list), "cleanup list", now); err != nil {
			t.Fatal(err)
		}
		r, err := db.dueReply(ctx)
		if err != nil || r.key != turn.Key {
			t.Fatalf("missing list reply: %+v %v", r, err)
		}
		if err := db.reserveReply(ctx, r); err != nil {
			t.Fatal(err)
		}
		id := turn.ID + "_reply"
		if err := db.finishReply(ctx, r, inFlight, "sent", id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	const ownList = `{"repo":"demo"}`
	own := admit("om_own_list", "oc_example", "ou_first", "", "own-list-scope")
	ownReply := deliverList(own, ownList)
	other := admit("om_other_list", "oc_other", "ou_other", "", "other-scope")
	deliverList(other, `{"repo":"other"}`)

	// A routed group member can use the list by quoting the delivered reply.
	current := admit("om_selection", own.Chat, "ou_second", ownReply, "own-selection-scope")
	if current.Previous != own.Key || current.Conversation != own.Conversation || current.Conversation == other.Conversation {
		t.Fatalf("fixture did not bind the quoted list in a distinct conversation: %+v", current)
	}
	mismatch := other
	mismatch.Key, mismatch.Previous = current.Key, other.Key
	got, err := host.CleanupList(ctx, mismatch)
	if err != nil || string(got) != ownList {
		t.Fatalf("cleanup list did not stay with the persisted turn: %s %v", got, err)
	}
	mismatch.Key = "missing-turn"
	if got, err := host.CleanupList(ctx, mismatch); err != nil || len(got) != 0 {
		t.Fatalf("missing turn returned a cleanup list: %s %v", got, err)
	}
}

func TestChatRouteSnapshotsPreserveCoreStatusAndTaskTemplate(t *testing.T) {
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	r := cfg.routes["oc_example"]
	r.taskIDs = map[string]bool{fixtureTaskID: true}
	cfg.routes["oc_example"] = r
	m := message{provider: "feishu", tenant: "tenant_example", app: "cli_example", id: "om_route",
		chat: "oc_example", sender: "ou_sender", material: "fixture request"}
	before, err := r.freeze(m)
	if err != nil {
		t.Fatal(err)
	}
	host := chatHost{cfg: cfg}
	snapshot := host.Routes(m.forChat())
	exposed := snapshot[r.repo]
	exposed.Spec["base_ref"][1] = 'f'
	exposed.Spec["schema_version"] = json.RawMessage(`2`)
	delete(exposed.TaskIDs, fixtureTaskID)
	exposed.TaskIDs[otherTaskID] = true
	delete(snapshot, r.repo)
	core, allowed := cfg.admissionRoute(m, r.repo)
	if !allowed || !core.taskIDs[fixtureTaskID] || core.taskIDs[otherTaskID] {
		t.Fatal("extension edits changed core task status grants")
	}
	after, err := core.freeze(m)
	if err != nil || !bytes.Equal(before.request, after.request) {
		t.Fatalf("extension edits changed the frozen core task: %v", err)
	}
}

func TestCoreOnlyRestartReleasesSameTopicSubmission(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "state")
	const endpoint = "http://127.0.0.1:8765" + submitPath
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	cfg.endpoint, cfg.token = endpoint, fixtureBearer
	cfg.directRoutes = map[string]route{"ou_sender": cfg.routes["oc_example"]}
	db := openFixtureStore(t, dir, endpoint)
	h := newIngress(db, cfg)
	send := func(id, body string) {
		t.Helper()
		plain := strings.NewReplacer("om_example", id, "oc_example", "oc_private", `"chat_type": "group"`, `"chat_type": "p2p"`).
			Replace(fixtureEvent(t, id, body))
		if rec := sendFixture(h, encryptFixture(t, plain), true); rec.Code != http.StatusOK {
			t.Fatalf("callback %s returned %d", id, rec.Code)
		}
	}
	send("om_reserved", "queued conversation")
	host := chatHost{store: db}
	turn, err := host.NextTurn(ctx)
	if err != nil || turn.Key == "" || turn.Conversation == "" {
		t.Fatalf("missing queued topic turn: %+v %v", turn, err)
	}
	if err := host.reserveOperation(ctx, turn.Key); err != nil {
		t.Fatal(err)
	}
	send("om_pending", "another turn")
	send("om_core", "/ato run fixture task")
	if j, err := db.due(ctx, time.Now()); err != nil || j.key != "" {
		t.Fatalf("core task overtook the pending chat: %+v %v", j, err)
	}
	if err := db.close(); err != nil {
		t.Fatal(err)
	}

	db = openFixtureStore(t, dir, endpoint)
	cfg.chat = nil
	submissions := 0
	receiver := Receiver{cfg: cfg, worker: worker{store: db, now: time.Now, submit: func(_ context.Context, j job) outcome {
		submissions++
		if j.message.id != "om_core" {
			t.Fatalf("unexpected submission %s", j.message.id)
		}
		return outcome{state: submitted, taskID: fixtureTaskID}
	}}}
	if !stepFixture(t, receiver.Step) || submissions != 0 {
		t.Fatal("first recovered turn must settle before the core task")
	}
	if !stepFixture(t, receiver.Step) || submissions != 1 {
		t.Fatal("same-topic submission remained blocked after recovery")
	}
	rows := make(map[string]Status)
	for _, row := range statusFixture(t, dir) {
		rows[row.MessageID] = row
	}
	reserved, later, core := rows["om_reserved"], rows["om_pending"], rows["om_core"]
	if reserved.State != uncertain || reserved.Outcome != "operation_unconfirmed" ||
		later.State != rejected || later.Outcome != "chat_disabled" || core.State != submitted ||
		reserved.Conversation != later.Conversation || reserved.Conversation != core.Conversation {
		t.Fatalf("unexpected restart outcomes: %+v", rows)
	}
}

func TestLegacyChatCompletionSuppressedAfterOutboxAttempt(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "state")
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	db := openFixtureStore(t, dir, "http://127.0.0.1:8765"+submitPath)
	m := message{provider: "feishu", tenant: "tenant_example", app: "cli_example",
		id: "om_pending_legacy", chat: "oc_example", sender: "ou_sender", material: "synthetic work"}
	a, err := cfg.freezeCommand(m, cfg.routes[m.chat], cfg.chatRoutes(m))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := db.admit(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	j, err := db.due(ctx, now)
	if err != nil || j.key == "" {
		t.Fatalf("missing legacy submission: %+v %v", j, err)
	}
	if err := db.reserve(ctx, j, now); err != nil {
		t.Fatal(err)
	}
	j.attempts++
	if err := db.settle(ctx, j, outcome{state: submitted, taskID: fixtureTaskID}, now, now); err != nil {
		t.Fatal(err)
	}
	host := chatHost{store: db, cfg: cfg}
	watch, err := host.DueCompletion(ctx, now)
	if err != nil || watch.Key != a.key {
		t.Fatalf("missing legacy completion watch: %+v %v", watch, err)
	}
	if _, err := db.db.ExecContext(ctx, `INSERT INTO feishu_notice_receipts(route_id,delivery_id,attempt_id,task_id,target,kind,state)
		VALUES ('synthetic-route','synthetic-delivery','synthetic-attempt',?,?,'completed','uncertain')`, fixtureTaskID, feishuTarget(m)); err != nil {
		t.Fatal(err)
	}
	if next, err := host.DueCompletion(ctx, now); err != nil || next.Key != "" {
		t.Fatalf("legacy rollback picked up a possibly delivered outbox notice: %+v %v", next, err)
	}
	// The pending completion may already have been read before the outbox attempt.
	if err := host.RecordCompletion(ctx, watch.Key, "旧终态回信", now); err != nil {
		t.Fatal(err)
	}
	worker := controlWorker{store: db, cfg: cfg, now: time.Now, send: func(context.Context, replyIntent) (string, string) {
		t.Fatal("queued legacy reply duplicated a possibly delivered outbox notice")
		return "", ""
	}}
	if handled, err := worker.stepReply(ctx); err != nil || !handled {
		t.Fatalf("legacy reply was not settled: %t %v", handled, err)
	}
	var completion, delivery string
	key, err := completionReplyKey(a.key)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRowContext(ctx, `SELECT j.completion_state, r.reply_state FROM jobs j JOIN jobs r ON r.key=? WHERE j.key=?`, key, a.key).
		Scan(&completion, &delivery); err != nil || completion != "queued" || delivery != "skipped" {
		t.Fatalf("legacy completion=%q delivery=%q: %v", completion, delivery, err)
	}
}

func TestChatCompletionRepliesToPersistedSource(t *testing.T) {
	const reply = "ATO task completed"
	ctx := t.Context()
	now := time.Now()
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), "http://127.0.0.1:8765"+submitPath)
	m := message{provider: "feishu", tenant: "tenant_example", app: "cli_example", id: "om_source",
		chat: "oc_example", sender: "ou_sender", parent: "om_parent", material: "fixture task"}
	r := cfg.routes[m.chat]
	r.node = "fixture-node"
	cfg.routes[m.chat] = r
	a, err := cfg.freezeCommand(m, r, cfg.chatRoutes(m))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.admit(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	j, err := db.due(ctx, now)
	if err != nil || j.key != a.key {
		t.Fatalf("missing submission: %+v %v", j, err)
	}
	if err := db.reserve(ctx, j, now); err != nil {
		t.Fatal(err)
	}
	j.attempts++
	if err := db.settle(ctx, j, outcome{state: submitted, taskID: fixtureTaskID}, now, now); err != nil {
		t.Fatal(err)
	}
	host := chatHost{store: db, cfg: cfg}
	watch, err := host.DueCompletion(ctx, now)
	if err != nil || watch.Key != a.key {
		t.Fatalf("missing completion watch: %+v %v", watch, err)
	}
	watch.ID, watch.Chat, watch.Parent = "om_other", "oc_other", "om_other_parent"
	watch.Scope, watch.Repo, watch.TaskID, watch.node = "other-scope", "other", otherTaskID, "other-node"
	if err := host.RecordCompletion(ctx, watch.Key, reply, now); err != nil {
		t.Fatal(err)
	}
	if err := host.RecordCompletion(ctx, watch.Key, "duplicate", now); err != errChatScope {
		t.Fatalf("completion accepted a closed watch: %v", err)
	}
	queued, err := db.dueReply(ctx)
	if err != nil || queued.id != m.id || queued.chat != m.chat || queued.chatScope != a.chatScope ||
		queued.repo != a.repo || queued.project != a.project || queued.node != a.node || queued.taskID != fixtureTaskID {
		t.Fatalf("completion lost the persisted destination or route: %+v %v", queued, err)
	}
	var parent string
	if err := db.db.QueryRowContext(ctx, `SELECT parent_id FROM jobs WHERE key=?`, queued.key).Scan(&parent); err != nil || parent != m.parent {
		t.Fatalf("completion parent = %q, err %v", parent, err)
	}
	posts := 0
	client := &http.Client{Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if req.Method != http.MethodPost || req.URL.Path != "/open-apis/im/v1/messages/"+m.id+"/reply" {
			t.Fatalf("completion POST reached %s %s", req.Method, req.URL.Path)
		}
		var body, content map[string]string
		if json.NewDecoder(req.Body).Decode(&body) != nil || json.Unmarshal([]byte(body["content"]), &content) != nil || content["text"] != reply {
			t.Fatalf("unexpected completion reply: %+v", content)
		}
		posts++
		writeJSON(w, map[string]any{"code": 0, "data": map[string]string{"message_id": "om_reply", "chat_id": m.chat, "parent_id": m.id}})
		return w.Result(), nil
	})}
	provider := feishuReplies{app: m.app, client: client, token: "fixture-token", refreshAt: now.Add(time.Hour)}
	worker := controlWorker{store: db, cfg: cfg, send: provider.send}
	if !stepFixture(t, worker.stepReply) || posts != 1 || stepFixture(t, worker.stepReply) {
		t.Fatalf("completion delivery sent %d replies", posts)
	}
}

type legacyCompletionFixtureRuntime struct{ fixtureChatRuntime }

const legacyCompletionFixtureScope = "base-version-scope"

func (legacyCompletionFixtureRuntime) LegacyPlacementScope(ChatMessage, ChatRoutes) (string, error) {
	return legacyCompletionFixtureScope, nil
}

func TestBaseVersionQueuedCompletionUsesSourcePlacement(t *testing.T) {
	const reply = "ATO task completed before upgrade"
	for _, tc := range []struct {
		node, wantState string
	}{
		{"node-a", "sent"},
		{"node-b", "skipped"},
	} {
		t.Run(tc.node, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now()
			cfg := conversationSettings(t)
			cfg.chat = legacyCompletionFixtureRuntime{}
			db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), "http://127.0.0.1:8765"+submitPath)
			m := message{provider: "feishu", tenant: "tenant_example", app: "cli_example", id: "om_legacy_source",
				chat: "oc_example", sender: "ou_sender", material: "fixture task"}
			r := cfg.routes[m.chat]
			r.node = "node-a"
			source, err := r.freezeWithChatResult(m)
			if err != nil {
				t.Fatal(err)
			}
			source.chatScope = legacyCompletionFixtureScope
			key, err := completionReplyKey(source.key)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := db.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := insertAdmission(ctx, tx, source, now); err != nil {
				t.Fatal(err)
			}
			if err := expectOne(tx.ExecContext(ctx, `UPDATE jobs SET state='submitted',task_id=?,completion_state='queued' WHERE key=?`, fixtureTaskID, source.key)); err != nil {
				t.Fatal(err)
			}
			// Reproduce the base version's finishCompletion row, which stored
			// the source key in explicit_id and left the reply's placement empty.
			m.kind, m.target = ChatCompletion, source.key
			if err := insertAdmission(ctx, tx, admission{key: key, fingerprint: key, message: m, repo: source.repo}, now); err != nil {
				t.Fatal(err)
			}
			if err := expectOne(tx.ExecContext(ctx, `UPDATE jobs SET state='done',chat_scope=?,task_id=?,reply_state='pending',reply_text=? WHERE key=?`,
				source.chatScope, fixtureTaskID, reply, key)); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}

			r.node = tc.node
			cfg.routes[m.chat] = r
			sends := 0
			worker := controlWorker{store: db, cfg: cfg, send: func(_ context.Context, intent replyIntent) (string, string) {
				sends++
				if intent.id != m.id || intent.chat != m.chat || intent.node != source.node || intent.text != reply {
					t.Errorf("wrong queued reply: %+v", intent)
				}
				return "om_delivered", "sent"
			}}
			if !stepFixture(t, worker.stepReply) || stepFixture(t, worker.stepReply) {
				t.Fatal("queued completion did not settle exactly once")
			}
			var state string
			if err := db.db.QueryRowContext(ctx, `SELECT reply_state FROM jobs WHERE key=?`, key).Scan(&state); err != nil ||
				state != tc.wantState || sends > 1 || (sends == 1) != (tc.wantState == "sent") {
				t.Fatalf("completion state %q, %d sends, err %v", state, sends, err)
			}
		})
	}
}

func TestCoreRedactionWithCustomChatRuntime(t *testing.T) {
	cfg := settings{chat: fixtureChatRuntime{}, hostSecrets: []string{"fixture-core-bearer", "fixture-provider-secret"}}
	got := cfg.redactChat("result fixture-core-bearer and fixture-provider-secret")
	if got != "result [redacted] and [redacted]" || strings.Contains(got, "fixture-") {
		t.Fatalf("custom runtime bypassed core redaction: %q", got)
	}
}
