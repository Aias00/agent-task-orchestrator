package webhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestTaskSurfaceFeishuExistingParentAndRevocation(t *testing.T) {
	cfg := conversationSettings(t)
	const webOrigin = "https://tasks.example.invalid"
	cfg.taskWebURL = webOrigin
	route := cfg.routes["oc_example"]
	route.taskIDs = map[string]bool{fixtureTaskID: true}
	cfg.routes["oc_example"] = route
	endpoint := "http://127.0.0.1:8765" + submitPath
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	now := time.Now().Add(time.Minute)
	var reads int
	controllerRevoked := false
	var sent []string
	w := conversationWorker{store: db, cfg: cfg, ato: newSubmitter(endpoint, fixtureBearer), now: func() time.Time { return now },
		send: func(_ context.Context, r replyIntent) (string, string) {
			sent = append(sent, r.text)
			return r.id + "_reply", "sent"
		}}
	parent := ports.TaskID(fixtureTaskID)
	child := ports.TaskID(otherTaskID)
	generation := ports.Generation(2)
	question := ports.RequestID("request-11223344556677889900aabbccddeeff")
	w.ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != submitPath+"/"+fixtureTaskID+"/surface" ||
			r.Header.Get("Authorization") != "Bearer "+fixtureBearer || r.URL.RawQuery != "" {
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
	sendConversation(t, ingress, "om_surface", "oc_example", "", "", "状态 "+fixtureTaskID)
	stepFixture(t, w.step)
	stepFixture(t, w.step)
	if reads != 1 || len(sent) != 1 ||
		!strings.Contains(sent[0], webOrigin+presentation.TaskQuestionWebPath(child, question)) ||
		!strings.Contains(sent[0], "代次 2") || !strings.Contains(sent[0], "授权人员回答") ||
		strings.Contains(sent[0], "private question") || strings.Contains(sent[0], fixtureBearer) {
		t.Fatalf("wrong Feishu projection: reads=%d replies=%v", reads, sent)
	}
	sendConversation(t, ingress, "om_revoked_controller", "oc_example", "", "", "状态 "+fixtureTaskID)
	stepFixture(t, w.step)
	controllerRevoked = true
	stepFixture(t, w.step)
	if reads != 2 || len(sent) != 2 || sent[1] != taskUnavailable {
		t.Fatalf("projection visible after ATO grant removal: reads=%d replies=%v", reads, sent)
	}
	sendConversation(t, ingress, "om_revoked_route", "oc_example", "", "", "状态 "+fixtureTaskID)
	stepFixture(t, w.step)
	delete(route.taskIDs, fixtureTaskID)
	stepFixture(t, w.step)
	if reads != 2 || len(sent) != 2 {
		t.Fatalf("reply was delivered after route grant removal: reads=%d replies=%v", reads, sent)
	}
}

func TestCollaborationDeliveryFeishuExistingParentAndRevocation(t *testing.T) {
	cfg := conversationSettings(t)
	const webOrigin = "https://tasks.example.invalid"
	cfg.taskWebURL = webOrigin
	route := cfg.routes["oc_example"]
	route.taskIDs = map[string]bool{fixtureTaskID: true}
	cfg.routes["oc_example"] = route
	endpoint := "http://127.0.0.1:8765" + submitPath
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
	ingress := newIngress(db, cfg)
	now := time.Now().Add(time.Minute)
	var reads int
	controllerRevoked := false
	var sent []string
	w := conversationWorker{store: db, cfg: cfg, ato: newSubmitter(endpoint, fixtureBearer), now: func() time.Time { return now },
		send: func(_ context.Context, r replyIntent) (string, string) {
			sent = append(sent, r.text)
			return r.id + "_reply", "sent"
		}}
	parent := ports.TaskID(fixtureTaskID)
	child := ports.TaskID(otherTaskID)
	generation := ports.Generation(2)
	question := ports.RequestID("request-11223344556677889900aabbccddeeff")
	w.ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != submitPath+"/"+fixtureTaskID+"/surface" ||
			r.Header.Get("Authorization") != "Bearer "+fixtureBearer || r.URL.RawQuery != "" {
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
	sendConversation(t, ingress, "om_surface", "oc_example", "", "", "状态 "+fixtureTaskID)
	stepFixture(t, w.step)
	stepFixture(t, w.step)
	if reads != 1 || len(sent) != 1 ||
		!strings.Contains(sent[0], webOrigin+presentation.TaskQuestionWebPath(child, question)) ||
		!strings.Contains(sent[0], "代次 2") || !strings.Contains(sent[0], "授权人员回答") ||
		strings.Contains(sent[0], "private question") || strings.Contains(sent[0], fixtureBearer) {
		t.Fatalf("wrong Feishu projection: reads=%d replies=%v", reads, sent)
	}
	sendConversation(t, ingress, "om_revoked_controller", "oc_example", "", "", "状态 "+fixtureTaskID)
	stepFixture(t, w.step)
	controllerRevoked = true
	stepFixture(t, w.step)
	if reads != 2 || len(sent) != 2 || sent[1] != taskUnavailable {
		t.Fatalf("projection visible after ATO grant removal: reads=%d replies=%v", reads, sent)
	}
	sendConversation(t, ingress, "om_revoked_route", "oc_example", "", "", "状态 "+fixtureTaskID)
	stepFixture(t, w.step)
	delete(route.taskIDs, fixtureTaskID)
	stepFixture(t, w.step)
	if reads != 2 || len(sent) != 2 {
		t.Fatalf("reply was delivered after route grant removal: reads=%d replies=%v", reads, sent)
	}
}
