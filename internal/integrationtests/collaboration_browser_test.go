package integrationtests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func loginWorkbenchSession(t *testing.T, handler http.Handler, origin, token string) *http.Cookie {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/workbench", strings.NewReader(url.Values{
		"action": {"login"}, "credential": {token},
	}.Encode()))
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	cookies := rec.Result().Cookies()
	if rec.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("workbench sign-in: HTTP %d, got %d cookies", rec.Code, len(cookies))
	}
	return cookies[0]
}

func TestCollaborationDeliveryBrowserReplaysUnconfirmedCreateAndDispatchAfterRefresh(t *testing.T) {
	f := newIssueWorkbench(t, newLocal(t))
	const origin = "https://fixture.invalid"
	principal := f.cfg.Principals["fixture"]
	handler := (&rest.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.ServerOperations(ports.LocalAuthority, false)}).NewHandler()
	cookie := loginWorkbenchSession(t, handler, origin, principal.Token)
	call := func(method, path, key string, body any) json.RawMessage {
		t.Helper()
		var payload string
		if body != nil {
			raw, err := json.Marshal(body)
			must(t, err)
			payload = string(raw)
		}
		req := httptest.NewRequestWithContext(t.Context(), method, origin+"/workbench/api/v1"+path, strings.NewReader(payload))
		req.AddCookie(cookie)
		req.Header.Set("Origin", origin)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s (%s): HTTP %d %s", method, path, key, rec.Code, rec.Body)
		}
		reply := decode[envelope.Result](t, rec.Body.Bytes())
		requireReply(t, reply, "")
		return reply.Data
	}

	projectIssuesPath := "/projects/" + string(f.project.ID) + "/issues"
	issueBody := map[string]string{"title": "One request", "objective": "Fixture output"}
	// Model a refresh after an unconfirmed write by resending the original key and body.
	created := decode[ports.Issue](t, call(http.MethodPost, projectIssuesPath, "first-id", issueBody))
	replayed := decode[ports.Issue](t, call(http.MethodPost, projectIssuesPath, "first-id", issueBody))
	independent := decode[ports.Issue](t, call(http.MethodPost, projectIssuesPath, "independent-id", issueBody))
	if created.ID == "" || replayed.ID != created.ID || replayed.Title != issueBody["title"] ||
		independent.ID == "" || independent.ID == created.ID {
		t.Fatalf("issue create, replay, independent IDs: %q, %q, %q", created.ID, replayed.ID, independent.ID)
	}
	issues := decode[ports.ProjectPage[ports.Issue]](t, call(http.MethodGet, "/issues?project_id="+string(f.project.ID), "", nil))
	if len(issues.Items) != 2 {
		t.Fatalf("expected exactly two stored issues: %+v", issues.Items)
	}

	issuePath := "/issues/" + string(replayed.ID)
	dispatchPath := issuePath + "/dispatches"
	dispatchBody := map[string]any{
		"revision": replayed.Revision,
		"repo":     "demo",
		"purpose":  "Run the fixture",
		"spec":     json.RawMessage(`{"worker_contract":{"scope":"Fixture only"}}`),
		"plan": ports.DispatchPlan{
			Objective: "Fixture output", Outputs: []string{"artifact.txt"}, Acceptance: []string{"Check output"},
		},
	}
	firstDispatch := decode[ports.DispatchReceipt](t, call(http.MethodPost, dispatchPath, "dispatch-one", dispatchBody))
	replayedDispatch := decode[ports.DispatchReceipt](t, call(http.MethodPost, dispatchPath, "dispatch-one", dispatchBody))
	current := decode[ports.Issue](t, call(http.MethodGet, issuePath, "", nil))
	dispatchBody["revision"] = current.Revision
	independentDispatch := decode[ports.DispatchReceipt](t, call(http.MethodPost, dispatchPath, "dispatch-two", dispatchBody))
	if firstDispatch.ID == "" || firstDispatch.State != ports.DispatchPending || replayedDispatch != firstDispatch ||
		independentDispatch.ID == "" || independentDispatch.ID == firstDispatch.ID || independentDispatch.State != ports.DispatchPending {
		t.Fatalf("dispatch create, replay, independent receipts: %+v, %+v, %+v", firstDispatch, replayedDispatch, independentDispatch)
	}

	current = decode[ports.Issue](t, call(http.MethodGet, issuePath, "", nil))
	task := f.seed(t, taskOne, "", f.repo)
	call(http.MethodPost, issuePath+"/task-links", "historical-task", map[string]any{
		"revision": current.Revision, "task_id": taskOne, "purpose": "Historical Git delivery",
	})
	receipt := ports.VCSReceipt{ID: "fixture-pr", State: "unknown", Subject: ports.VCSSubject{
		Project: f.project.ID, Issue: replayed.ID, Root: taskOne,
		Remote: "github", Head: "fixture", Commit: task.Spec.Base, Base: "main",
	}}
	must(t, f.projects.Repository.Write(f.ctx, func(tx ports.ProjectWriteTx) error {
		return tx.InsertVCSIntent(ports.VCSIntent{Receipt: receipt, Issued: true, Marker: "fixture-marker",
			Caller: auth.NetworkCaller(principal, ports.OriginREST, ports.LocalAuthority)})
	}))

	vcsPath := issuePath + "/vcs"
	rows := decode[[]ports.VCSReceipt](t, call(http.MethodGet, vcsPath, "", nil))
	if len(rows) != 1 || rows[0].ID != receipt.ID || rows[0].State != "unknown" {
		t.Fatalf("expected one unsettled historical Git receipt: %+v", rows)
	}
	outcome := ports.ExternalDelivery{URL: "https://fixture.invalid/external/12"}
	settled := decode[ports.VCSReceipt](t, call(http.MethodPost, "/vcs/"+string(receipt.ID)+"/settle", "settle-key", outcome))
	if settled.ID != receipt.ID || settled.Subject != receipt.Subject || settled.State != "accepted" ||
		settled.External == nil || *settled.External != outcome {
		t.Fatalf("unexpected historical Git settlement: %+v", settled)
	}
	rows = decode[[]ports.VCSReceipt](t, call(http.MethodGet, vcsPath, "", nil))
	if len(rows) != 1 || rows[0].ID != receipt.ID || rows[0].State != "accepted" ||
		rows[0].External == nil || *rows[0].External != outcome {
		t.Fatalf("expected the stored historical Git settlement: %+v", rows)
	}
}
