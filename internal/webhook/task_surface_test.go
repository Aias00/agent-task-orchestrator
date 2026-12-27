package webhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestTaskSurfaceSanitizesHostCheckGuidance(t *testing.T) {
	const origin = "https://tasks.example.invalid"
	view := presentation.TaskSurface{
		Task: presentation.TaskSurfaceRow{ID: webhooktest.TaskID, Status: "blocked"},
	}
	row := &view.Task
	check := &ports.HostCheckProgress{
		Executor: ports.HostCheckIdentity{Principal: "check-host", Node: ports.NodeBinding{Node: "node-a"}},
		Missing:  "host_check_receipt",
		NextStep: "Wait for the authorized host to execute the frozen checks.",
	}
	row.HostCheckExecution = check
	wantLink := origin + presentation.TaskWebPath(row.ID)
	for _, want := range []string{"检查主体 · check-host · node-a", "缺少证据 · host_check_receipt", "下一步 · " + check.NextStep, wantLink} {
		if got := FormatTaskStatus(view, origin); !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	check.Executor.Principal = "check-host\r\n注入"
	check.Executor.Node.Node = "node-a\t注入"
	check.Missing = "host_check_receipt\u2028注入"
	check.NextStep = "Wait\n注入 https://injected.example.invalid"
	assertSafe := func(want string) {
		t.Helper()
		got := FormatTaskStatus(view, origin)
		if !strings.Contains(got, want) || !strings.Contains(got, wantLink) ||
			strings.Contains(got, "注入") || strings.Contains(got, "injected") ||
			strings.ContainsAny(got, "\r\t\u2028\u202e") || strings.Count(got, "https://") != 1 {
			t.Fatalf("unsafe host-check guidance: %q", got)
		}
	}
	assertSafe("检查主体 · unknown\n缺少证据 · unknown\n下一步 · unknown")
	check.Executor.Principal = ports.PrincipalID(strings.Repeat("a", 65))
	check.Executor.Node.Node = ports.NodeID(strings.Repeat("a", 65))
	check.Missing = strings.Repeat("a", 129)
	check.NextStep = strings.Repeat("a", 241)
	assertSafe("检查主体 · unknown\n缺少证据 · unknown\n下一步 · unknown")

	row.HostCheckExecution = nil
	row.HostCheck = &ports.HostCheckGuidance{
		Missing: []string{"authorized host receipt", "successful host loopback probe"},
		Next:    "Refresh the check plan for the current input; use explicit resume to reopen the worker when needed.",
	}
	assertSafe("缺少证据 · authorized host receipt, successful host loopback probe\n下一步 · " + row.HostCheck.Next)
	row.HostCheck.Missing = []string{"valid evidence", "broken\r\n注入", "injected.example.invalid",
		"strings\u202e注入", strings.Repeat("a", 241), "sftp://injected.example.invalid", "over-budget"}
	row.HostCheck.Next = "Open injected.example.invalid"
	assertSafe("缺少证据 · valid evidence, unknown, unknown, unknown, unknown, unknown\n下一步 · unknown")
	if got := FormatTaskStatus(view, origin); strings.Contains(got, "over-budget") {
		t.Fatalf("missing evidence was unbounded: %s", got)
	}
}

func TestTaskSurfaceFeishuExistingParentAndRevocation(t *testing.T) {
	cfg := conversationSettings(t)
	const webOrigin = "https://tasks.example.invalid"
	cfg.taskWebURL = webOrigin
	route := cfg.routes["oc_example"]
	route.taskIDs = map[string]bool{webhooktest.TaskID: true}
	cfg.routes["oc_example"] = route
	endpoint := "http://127.0.0.1:8765" + submitPath
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	now := time.Now().Add(time.Minute)
	var reads int
	controllerRevoked := false
	var sent []string
	w := controlWorker{store: db, cfg: cfg, ato: newSubmitter(endpoint, webhooktest.BearerToken), now: func() time.Time { return now },
		send: func(_ context.Context, r replyIntent) (string, string) {
			sent = append(sent, r.text)
			return r.id + "_reply", "sent"
		}}
	parent := ports.TaskID(webhooktest.TaskID)
	child := ports.TaskID(otherTaskID)
	generation := ports.Generation(2)
	question := ports.RequestID("request-11223344556677889900aabbccddeeff")
	w.ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != submitPath+"/"+webhooktest.TaskID+"/surface" ||
			r.Header.Get("Authorization") != "Bearer "+webhooktest.BearerToken || r.URL.RawQuery != "" {
			t.Fatalf("unexpected task request: %s %s", r.Method, r.URL.Path)
		}
		reads++
		recorder := httptest.NewRecorder()
		if controllerRevoked {
			recorder.WriteHeader(http.StatusNotFound)
			writeJSON(recorder, envelope.Fail(ports.ErrNotFound, "", nil))
			return recorder.Result(), nil
		}
		writeJSON(recorder, envelope.OK(presentation.TaskSurface{Version: 1,
			Task: presentation.TaskSurfaceRow{ID: parent, Repo: "demo", Status: "waiting_input", EvidenceAt: &now},
			Members: []presentation.TaskSurfaceRow{{ID: child, Parent: &parent, Name: "child-b", Status: "waiting_input",
				Reason: "NEEDS_INPUT", Responsible: "human", EvidenceAt: &now, Generation: &generation,
				Questions: []presentation.TaskQuestion{{ID: question, Text: "private question"}}}}}))
		return recorder.Result(), nil
	})
	webhooktest.SendConversation(t, ingress, "om_surface", "oc_example", "", "", "状态 "+webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	webhooktest.Step(t, w.step)
	if reads != 1 || len(sent) != 1 ||
		!strings.Contains(sent[0], webOrigin+presentation.TaskQuestionWebPath(child, question)) ||
		!strings.Contains(sent[0], "代次 2") || !strings.Contains(sent[0], "授权人员回答") ||
		strings.Contains(sent[0], "private question") || strings.Contains(sent[0], webhooktest.BearerToken) {
		t.Fatalf("wrong Feishu projection: reads=%d replies=%v", reads, sent)
	}
	webhooktest.SendConversation(t, ingress, "om_revoked_controller", "oc_example", "", "", "状态 "+webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	controllerRevoked = true
	webhooktest.Step(t, w.step)
	if reads != 2 || len(sent) != 2 || sent[1] != taskUnavailable {
		t.Fatalf("projection Visible after ATO grant removal: reads=%d replies=%v", reads, sent)
	}
	webhooktest.SendConversation(t, ingress, "om_revoked_route", "oc_example", "", "", "状态 "+webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	delete(route.taskIDs, webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	if reads != 2 || len(sent) != 2 {
		t.Fatalf("reply was delivered after route grant removal: reads=%d replies=%v", reads, sent)
	}
}

func TestCollaborationDeliveryFeishuExistingParentAndRevocation(t *testing.T) {
	cfg := conversationSettings(t)
	const webOrigin = "https://tasks.example.invalid"
	cfg.taskWebURL = webOrigin
	route := cfg.routes["oc_example"]
	route.taskIDs = map[string]bool{webhooktest.TaskID: true}
	cfg.routes["oc_example"] = route
	endpoint := "http://127.0.0.1:8765" + submitPath
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	now := time.Now().Add(time.Minute)
	var reads int
	controllerRevoked := false
	var sent []string
	w := controlWorker{store: db, cfg: cfg, ato: newSubmitter(endpoint, webhooktest.BearerToken), now: func() time.Time { return now },
		send: func(_ context.Context, r replyIntent) (string, string) {
			sent = append(sent, r.text)
			return r.id + "_reply", "sent"
		}}
	parent := ports.TaskID(webhooktest.TaskID)
	child := ports.TaskID(otherTaskID)
	generation := ports.Generation(2)
	question := ports.RequestID("request-11223344556677889900aabbccddeeff")
	w.ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != submitPath+"/"+webhooktest.TaskID+"/surface" ||
			r.Header.Get("Authorization") != "Bearer "+webhooktest.BearerToken || r.URL.RawQuery != "" {
			t.Fatalf("unexpected task request: %s %s", r.Method, r.URL.Path)
		}
		reads++
		recorder := httptest.NewRecorder()
		if controllerRevoked {
			recorder.WriteHeader(http.StatusNotFound)
			writeJSON(recorder, envelope.Fail(ports.ErrNotFound, "", nil))
			return recorder.Result(), nil
		}
		writeJSON(recorder, envelope.OK(presentation.TaskSurface{Version: 1,
			Task: presentation.TaskSurfaceRow{ID: parent, Repo: "demo", Status: "waiting_input", EvidenceAt: &now},
			Members: []presentation.TaskSurfaceRow{{ID: child, Parent: &parent, Name: "child-b", Status: "waiting_input",
				Reason: "NEEDS_INPUT", Responsible: "human", EvidenceAt: &now, Generation: &generation,
				Questions: []presentation.TaskQuestion{{ID: question, Text: "private question"}}}}}))
		return recorder.Result(), nil
	})
	webhooktest.SendConversation(t, ingress, "om_surface", "oc_example", "", "", "状态 "+webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	webhooktest.Step(t, w.step)
	if reads != 1 || len(sent) != 1 ||
		!strings.Contains(sent[0], webOrigin+presentation.TaskQuestionWebPath(child, question)) ||
		!strings.Contains(sent[0], "代次 2") || !strings.Contains(sent[0], "授权人员回答") ||
		strings.Contains(sent[0], "private question") || strings.Contains(sent[0], webhooktest.BearerToken) {
		t.Fatalf("wrong Feishu projection: reads=%d replies=%v", reads, sent)
	}
	webhooktest.SendConversation(t, ingress, "om_revoked_controller", "oc_example", "", "", "状态 "+webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	controllerRevoked = true
	webhooktest.Step(t, w.step)
	if reads != 2 || len(sent) != 2 || sent[1] != taskUnavailable {
		t.Fatalf("projection Visible after ATO grant removal: reads=%d replies=%v", reads, sent)
	}
	webhooktest.SendConversation(t, ingress, "om_revoked_route", "oc_example", "", "", "状态 "+webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	delete(route.taskIDs, webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	if reads != 2 || len(sent) != 2 {
		t.Fatalf("reply was delivered after route grant removal: reads=%d replies=%v", reads, sent)
	}
}
