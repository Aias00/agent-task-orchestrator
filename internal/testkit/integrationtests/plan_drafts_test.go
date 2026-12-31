package integrationtests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestPrivatePlanBoardRequiresProjectRoleAndCurrentRevision(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	f.cfg.ExecutionBoardEnabled = true
	f.cfg.ExecutionBoardActions = true
	handler := f.localFixture.handler()
	const origin = "https://fixture.invalid"
	const api = "/workbench/api/v1/board/"
	const path = api + "me/drafts"
	login := func(name ports.PrincipalID) *http.Cookie {
		form := url.Values{"action": {"login"}, "credential": {f.cfg.Principals[name].Token}}
		r := httptest.NewRequest(http.MethodPost, origin+"/workbench/board/", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 303 || len(w.Result().Cookies()) != 1 {
			t.Fatalf("login %d %s", w.Code, w.Body)
		}
		return w.Result().Cookies()[0]
	}
	actor, other := login("fixture"), login(f.other.Name)
	call := func(cookie *http.Cookie, method, endpoint, key string, draft ports.Draft, want int) json.RawMessage {
		t.Helper()
		body := ""
		if method == http.MethodPost {
			raw, err := json.Marshal(map[string]any{"draft": draft})
			must(t, err)
			body = string(raw)
		}
		r := httptest.NewRequest(method, origin+endpoint, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s expected %d received %d: %s", method, endpoint, want, w.Code, w.Body)
		}
		var response struct {
			Data json.RawMessage `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &response)
		return response.Data
	}
	draft := ports.Draft{Project: f.project.ID, Title: "Private plan", Repository: "demo", Spec: json.RawMessage(`{"schema_version":1,"repo":"demo"}`)}
	caps := call(actor, "GET", api+"capabilities", "", draft, 200)
	if !strings.Contains(string(caps), `"can_save_drafts":true`) || !strings.Contains(string(caps), `"can_read_drafts":true`) {
		t.Fatalf("capabilities: %s", caps)
	}
	call(nil, "GET", path, "", draft, 401)
	call(actor, "POST", path, "", draft, 400)
	call(other, "POST", path, "plan-foreign", draft, 404)
	wrongRepo := draft
	wrongRepo.Repository = "outside"
	call(actor, "POST", path, "plan-repo", wrongRepo, 403)
	first := call(actor, "POST", path, "plan-create", draft, 200)
	replay := call(actor, "POST", path, "plan-create", draft, 200)
	if string(first) != string(replay) {
		t.Fatal("idempotent create changed")
	}
	saved := decode[ports.Draft](t, first)
	if saved.ID == "" || saved.Revision != 1 || saved.Published != "" {
		t.Fatal("unexpected publication or revision")
	}
	otherPage := call(other, "GET", path, "", draft, 200)
	if strings.Contains(string(otherPage), saved.ID) || strings.Contains(string(otherPage), draft.Title) {
		t.Fatal("private draft leaked")
	}
	saved.Title = "Updated plan"
	call(actor, "POST", path, "plan-change", saved, 200)
	conflict := call(actor, "POST", path, "plan-stale", saved, 409)
	if !strings.Contains(string(conflict), `"revision":2`) || !strings.Contains(string(conflict), `"changed_fields":["title"]`) {
		t.Fatalf("conflict: %s", conflict)
	}
	page := decode[ports.ProjectPage[ports.Draft]](t, call(actor, "GET", path, "", draft, 200))
	if len(page.Items) != 1 || page.Items[0].Revision != 2 || page.Items[0].Published != "" {
		t.Fatal("extra or published draft")
	}
	call(actor, "POST", path+"/"+saved.ID+"/publish", "publish", saved, 404)
	f.cfg.ExecutionBoardActions = false
	handler = f.localFixture.handler()
	call(actor, "POST", path, "plan-disabled", page.Items[0], 403)
	call(actor, "GET", path, "", draft, 403)
	if caps := call(actor, "GET", api+"capabilities", "", draft, 200); strings.Contains(string(caps), "drafts") {
		t.Fatalf("read-only board: %s", caps)
	}
	// Switching off board actions does not modify project workbench policy.
	call(actor, "GET", "/workbench/api/v1/me/drafts", "", draft, 200)
}
