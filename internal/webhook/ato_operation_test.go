package webhook

import (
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
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestChatHostRequiresPersonalSessionForTeamResources(t *testing.T) {
	const (
		endpoint = "http://127.0.0.1:8765" + submitPath
		project  = "project-00000000000000000000000000000001"
		path     = "/api/v1/projects/" + project + "/team/agent"
	)
	agent := func(name string, repo ports.RepoAlias) ports.TeamResource {
		t.Helper()
		body, err := json.Marshal(ports.TeamAgentConfig{
			Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "batch",
			Repositories: []ports.RepoAlias{repo}, Instructions: "Fixture instructions for " + string(repo),
		})
		if err != nil {
			t.Fatal(err)
		}
		return ports.TeamResource{Project: project, Kind: ports.TeamAgent, TeamRef: ports.TeamRef{Name: name, Revision: 1}, Body: body}
	}
	inRoute, outside := agent("demo-agent", "demo"), agent("other-agent", "other")
	for _, tc := range []struct {
		name string
		op   ports.Operation
		args string
	}{
		{"list", catalog.TeamResources, ""},
		{"named revision", catalog.TeamResources, `,"name":"other-agent","revision":1`},
		{"save revision", catalog.TeamResourceSave, fmt.Sprintf(`,"name":%q,"expected_revision":1,"body":%s`, outside.Name, outside.Body)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := conversationSettings(t)
			cfg.chat = fixtureChatRuntime{}
			cfg.feishu.acceptGroupText = true
			cfg.chatAccess = chatAccess{Actions: true, Operations: true}
			cfg.endpoint, cfg.token = endpoint, webhooktest.BearerToken
			r := cfg.routes["oc_example"]
			r.project = project
			cfg.routes["oc_example"] = r
			db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
			ingress := newIngress(db, cfg)
			host := (&Receiver{cfg: cfg, ingress: ingress, worker: worker{store: db}}).ChatHost()
			var requests []string
			ingress.ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.Method+" "+req.URL.String())
				w := httptest.NewRecorder()
				switch {
				case req.URL.Path == path && req.Method == http.MethodGet && req.URL.Query().Get("name") == outside.Name:
					writeJSON(w, envelope.OK([]ports.TeamResource{outside}))
				case req.URL.Path == path && req.Method == http.MethodGet:
					writeJSON(w, envelope.OK([]ports.TeamResource{inRoute, outside}))
				case req.URL.Path == path && req.Method == http.MethodPost:
					saved := outside
					saved.Revision++
					writeJSON(w, envelope.OK(saved))
				default:
					t.Fatalf("unexpected team request: %s %s", req.Method, req.URL)
				}
				return w.Result(), nil
			})
			webhooktest.SendConversation(t, ingress, "om_team_resource", "oc_example", "", "", fmt.Sprintf(
				`/ato op %s {"project_id":%q,"kind":"agent"%s}`, tc.op, project, tc.args))
			turn, err := host.NextTurn(ctx)
			if err != nil || turn.ID != "om_team_resource" {
				t.Fatalf("missing authenticated turn: %+v %v", turn, err)
			}
			if routes := host.Routes(turn.ChatMessage); len(routes) != 1 || routes["demo"].Project != project {
				t.Fatalf("expected one route to the project's demo repository: %+v", routes)
			}
			result, code, err := host.CallOperation(ctx, turn.Key, tc.op)
			if err != nil || code != "operation_personal" || result.OK || len(result.Data) != 0 || len(requests) != 0 {
				t.Errorf("code %q, result %+v, requests %v, err %v", code, result, requests, err)
			}
			stored, err := host.NextTurn(ctx)
			if err != nil || stored.Key != turn.Key || stored.OperationStarted {
				t.Errorf("unexpected operation reservation: %+v %v", stored, err)
			}
		})
	}
}

func TestChatHostRequiresPersonalSessionForProjectAndRuntimeOperations(t *testing.T) {
	const (
		endpoint = "http://127.0.0.1:8765" + submitPath
		project  = "project-00000000000000000000000000000001"
		path     = "/api/v1/projects/" + project
	)
	for _, tc := range []struct {
		op   ports.Operation
		args string
	}{
		{catalog.ProjectMember, fmt.Sprintf(`{"project_id":%q,"principal":"fixture-user","role":"member","active":true}`, project)},
		{catalog.TeamAgentPreview, fmt.Sprintf(`{"project_id":%q,"repo":"demo","agent":{"name":"fixture-agent","revision":1}}`, project)},
		{ports.OpRuntimeStatus, ""},
	} {
		t.Run(string(tc.op), func(t *testing.T) {
			ctx := t.Context()
			cfg := conversationSettings(t)
			cfg.chat = fixtureChatRuntime{}
			cfg.feishu.acceptGroupText = true
			cfg.chatAccess = chatAccess{Actions: true, Operations: true}
			cfg.endpoint, cfg.token = endpoint, webhooktest.BearerToken
			r := cfg.routes["oc_example"]
			r.project, r.node = project, "node-a"
			cfg.routes["oc_example"] = r
			db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
			ingress := newIngress(db, cfg)
			host := chatHost{store: db, cfg: cfg, ato: ingress.ato}
			var requests []string
			ingress.ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
				call := req.Method + " " + req.URL.Path
				requests = append(requests, call)
				w := httptest.NewRecorder()
				switch call {
				case "GET " + path:
					writeJSON(w, envelope.OK(ports.Project{ID: project, Repositories: []ports.RepoAlias{"demo", "other"}}))
				case "POST " + path + "/members":
					writeJSON(w, envelope.OK(ports.ProjectMembership{Project: project, Principal: "fixture-user", Role: ports.ProjectMember, Active: true}))
				case "POST " + path + "/agent-preview":
					nodeA, nodeB := ports.NodeID("node-a"), ports.NodeID("node-b")
					writeJSON(w, envelope.OK(ports.TeamPreview{Candidates: []ports.TeamCandidate{
						{Node: &nodeA, Capacity: 2}, {Node: &nodeB, Capacity: 8, Reservations: 4},
					}}))
				case "GET /api/v1/repositories":
					writeJSON(w, envelope.OK(map[string]any{"repositories": []map[string]string{{"alias": "demo"}}}))
				case "GET /api/v1/runtime":
					writeJSON(w, envelope.OK(ports.RuntimeReport{RunOwners: []ports.RuntimeRunOwner{
						{TaskID: webhooktest.TaskID}, {TaskID: otherTaskID},
					}}))
				default:
					t.Fatalf("unexpected request: %s", call)
				}
				return w.Result(), nil
			})
			if tc.op == ports.OpRuntimeStatus {
				// Both tasks are in demo. Only the first belongs to this conversation's placement.
				webhooktest.SendConversation(t, ingress, "om_runtime_in_route", "oc_example", "", "", "/ato run in-route task")
				webhooktest.SendConversation(t, ingress, "om_runtime_other", "oc_other", "", "", "/ato run out-of-route task")
				if _, err := db.db.ExecContext(ctx, `UPDATE jobs SET state='submitted',
					task_id=CASE message_id WHEN 'om_runtime_in_route' THEN ? ELSE ? END`, webhooktest.TaskID, otherTaskID); err != nil {
					t.Fatal(err)
				}
			}
			webhooktest.SendConversation(t, ingress, "om_wide_operation", "oc_example", "", "", "/ato op "+string(tc.op)+" "+tc.args)
			turn, err := host.NextTurn(ctx)
			if err != nil || turn.ID != "om_wide_operation" {
				t.Fatalf("missing authenticated turn: %+v %v", turn, err)
			}
			result, code, err := host.CallOperation(ctx, turn.Key, tc.op)
			if err != nil || code != "operation_personal" || result.OK || len(result.Data) != 0 || len(requests) != 0 {
				t.Errorf("code %q, result %+v, requests %v, err %v", code, result, requests, err)
			}
			stored, err := db.chatTurn(ctx, turn.Key)
			if err != nil || stored.OperationStarted {
				t.Errorf("unexpected operation reservation: %+v %v", stored, err)
			}
		})
	}
}

func TestChatHostBatchCleanupChecksEachTaskPlacement(t *testing.T) {
	const (
		endpoint      = "http://127.0.0.1:8765" + submitPath
		projectA      = "project-00000000000000000000000000000001"
		projectB      = "project-00000000000000000000000000000002"
		issue         = "issue-00000000000000000000000000000001"
		dispatch      = "dispatch-00000000000000000000000000000001"
		otherIssue    = "issue-00000000000000000000000000000002"
		otherDispatch = "dispatch-00000000000000000000000000000002"
	)
	ctx, now := t.Context(), time.Now()
	cfg := conversationSettings(t)
	cfg.chat = fixtureChatRuntime{}
	cfg.feishu.acceptGroupText = true
	cfg.chatAccess = chatAccess{Actions: true, Worktrees: []string{"demo"}}
	cfg.endpoint, cfg.token = endpoint, webhooktest.BearerToken
	for chat, project := range map[string]ports.ProjectID{"oc_example": projectA, "oc_other": projectB} {
		r := cfg.routes[chat]
		r.project = project
		cfg.routes[chat] = r
	}
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	host := chatHost{store: db, cfg: cfg, ato: ingress.ato}
	for _, binding := range []struct{ id, chat, task, issue, dispatch string }{
		{"om_cleanup_in_route", "oc_example", webhooktest.TaskID, issue, dispatch},
		{"om_cleanup_outside", "oc_other", otherTaskID, otherIssue, otherDispatch},
	} {
		webhooktest.SendConversation(t, ingress, binding.id, binding.chat, "", "", "/ato run cleanup fixture task")
		if err := expectOne(db.db.ExecContext(ctx, `UPDATE jobs SET state='submitted',task_id=?,issue_id=?,dispatch_id=? WHERE message_id=?`,
			binding.task, binding.issue, binding.dispatch, binding.id)); err != nil {
			t.Fatal(err)
		}
	}
	head := strings.Repeat("1", 40)
	facts := WorktreeFacts{Repo: "demo"}
	for _, id := range []string{webhooktest.TaskID, otherTaskID} {
		f := WorktreeFact{Name: id, Branch: "ato/" + id, Head: head, Managed: true,
			GitStatus: "clean", Ancestry: "reachable", ATOLedger: "eligible"}
		if !EligibleCleanupWorktree(f) {
			t.Fatalf("fixture has ineligible worktree: %+v", f)
		}
		facts.Worktrees = append(facts.Worktrees, f)
	}
	var cleanupPosts []string
	ingress.ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
		call := req.Method + " " + req.URL.Path
		w := httptest.NewRecorder()
		switch call {
		case "GET /api/v1/repositories/demo/worktrees":
			writeJSON(w, envelope.OK(facts))
		case "GET /api/v1/issues/" + issue + "/dispatches/" + dispatch:
			writeJSON(w, envelope.OK(ports.DispatchReceipt{ID: dispatch, Issue: issue, State: ports.DispatchAccepted, Root: webhooktest.TaskID}))
		case "GET " + submitPath + "/" + webhooktest.TaskID:
			writeJSON(w, envelope.OK(map[string]string{"task_id": webhooktest.TaskID, "repo": "demo", "status": "completed"}))
		case "POST " + submitPath + "/" + webhooktest.TaskID + "/cleanup", "POST " + submitPath + "/" + otherTaskID + "/cleanup":
			cleanupPosts = append(cleanupPosts, req.URL.Path)
			w.WriteHeader(http.StatusAccepted)
			writeJSON(w, envelope.OK(map[string]any{}))
		default:
			t.Fatalf("unexpected request: %s", call)
		}
		return w.Result(), nil
	})
	webhooktest.SendConversation(t, ingress, "om_cleanup_list", "oc_example", "", "", "查看可清理的工作树")
	listTurn, err := host.NextTurn(ctx)
	if err != nil || listTurn.ID != "om_cleanup_list" {
		t.Fatalf("missing cleanup list turn: %+v %v", listTurn, err)
	}
	list := fmt.Sprintf(`{"repo":"demo","candidates":[{"id":%q,"head":%q},{"id":%q,"head":%q}]}`, webhooktest.TaskID, head, otherTaskID, head)
	if err := host.RecordCleanupList(ctx, listTurn.Key, []byte(list), "cleanup list", now); err != nil {
		t.Fatal(err)
	}
	const listReply = "om_cleanup_list_reply"
	worker := controlWorker{store: db, cfg: cfg, send: func(_ context.Context, reply replyIntent) (string, string) {
		if reply.id != listTurn.ID {
			t.Fatalf("unexpected reply: %+v", reply)
		}
		return listReply, "sent"
	}}
	if !webhooktest.Step(t, worker.stepReply) {
		t.Fatal("cleanup list was not delivered")
	}
	webhooktest.SendConversation(t, ingress, "om_cleanup_selection", "oc_example", listReply, "", "清理前2个")
	selection, err := host.NextTurn(ctx)
	if err != nil || selection.ID != "om_cleanup_selection" {
		t.Fatalf("missing cleanup selection: %+v %v", selection, err)
	}
	if err := host.SaveCleanupProgress(ctx, selection.Key, []byte(list)); err != nil {
		t.Fatal(err)
	}
	if result, code := host.CleanupWorktree(ctx, selection.Key, "demo", webhooktest.TaskID, head); code != "" || !result.OK {
		t.Errorf("in-route cleanup: code %q, result %+v", code, result)
	}
	if result, code := host.CleanupWorktree(ctx, selection.Key, "demo", otherTaskID, head); code != "unavailable" || result.OK {
		t.Errorf("out-of-route cleanup: code %q, result %+v", code, result)
	}
	if want := []string{submitPath + "/" + webhooktest.TaskID + "/cleanup"}; !slices.Equal(cleanupPosts, want) {
		t.Errorf("cleanup POSTs %v, want %v", cleanupPosts, want)
	}
}
