package integrationtests

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestDSHParentInboxSurvivesOutageAndRequiresRegisteredMCPIdentity(t *testing.T) {
	f := newLocal(t)
	const dshID ports.DSHSessionID = "session-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const otherID ports.DSHSessionID = "session-bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	principal := f.cfg.Principals["fixture"]
	principal.DSHSession = dshID
	f.cfg.Principals[principal.Name] = principal
	other := principal
	other.Name, other.DSHSession, other.Token = "other", otherID, "other-fixture-token"
	f.cfg.Principals[other.Name] = other
	c := auth.NetworkCaller(principal, ports.OriginMCP, ports.LocalAuthority)
	origin, err := parent.SubmissionOrigin(f.ctx, c, nil)
	must(t, err)
	p, initial := seedParentFrom(t, f, []string{"child"}, json.RawMessage(`[
		{"id":"child","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
	]`), c, origin)
	transition := func(p *sqlite.Parents, state string, generation int, run ports.RunID) {
		t.Helper()
		before, err := p.Parent(f.ctx, initial.Task.ID)
		must(t, err)
		doc := parentCheckpoint(t, before.Document)
		child := doc["nodes"].(map[string]any)["child"].(map[string]any)
		child["state"], child["run_id"], child["generation"] = state, run, generation
		after := before
		after.Document, err = contract.Encode(doc)
		must(t, err)
		must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
	}
	const run1 ports.RunID = "run-11111111111141118111111111111111"
	const run2 ports.RunID = "run-22222222222242228222222222222222"
	transition(p, "unknown", 1, run1)
	transition(p, "unknown", 1, run1)
	transition(p, "waiting_input", 2, run2)
	// Reopen the authority before constructing the fake DSH client's first connection.
	p, err = sqlite.OpenParents(f.ctx, f.path, contract.Codec{}, false)
	must(t, err)
	t.Cleanup(func() { must(t, p.Close()) })
	trust := host.LocalTrust{Parents: p, Rows: f.store, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.queries.Auth = trust, trust
	f.queries.Layout.StateRoot = f.root
	f.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: p, Auth: trust}}
	box := record.ParentOutbox{Store: p}
	if pending, err := box.Pending(f.ctx); err != nil || len(pending) != 0 {
		t.Fatalf("DSH inbox entered the push queue: %+v, %v", pending, err)
	}
	call := func(token string, args map[string]any, header string) envelope.Result {
		t.Helper()
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{"name": "ato_status", "arguments": args}})
		must(t, err)
		r := request(f.ctx, "POST", "/mcp", string(wire), "")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Mcp-Session-Id", header)
		w := httptest.NewRecorder()
		f.handler().ServeHTTP(w, r)
		out := decode[struct {
			Result struct{ Content []struct{ Text string } }
		}](t, w.Body.Bytes())
		if w.Code != 200 || len(out.Result.Content) != 1 {
			t.Fatalf("fake DSH MCP response: %d %s", w.Code, w.Body.String())
		}
		return decode[envelope.Result](t, []byte(out.Result.Content[0].Text))
	}
	inbox := func(response envelope.Result) []ports.ParentExceptionNotice {
		t.Helper()
		requireReply(t, response, "")
		if strings.Contains(string(response.Data), string(dshID)) || strings.Contains(string(response.Data), principal.Token) ||
			strings.Contains(string(response.Data), "parent_exception_delivery") {
			t.Fatalf("private route or push state in DSH response: %s", response.Data)
		}
		return decode[struct {
			Notices []ports.ParentExceptionNotice `json:"parent_exception_inbox"`
		}](t, response.Data).Notices
	}
	args := map[string]any{"task_id": initial.Task.ID}
	rows := inbox(call(principal.Token, args, ""))
	if len(rows) != 2 || rows[0].Kind != ports.NoticeParentUnknown || rows[0].Current ||
		rows[1].Kind != ports.NoticeParentInput || !rows[1].Current || rows[1].State != ports.NoticeAvailable ||
		rows[1].Generation == nil || *rows[1].Generation != 2 || rows[1].RunID == nil || *rows[1].RunID != run2 ||
		rows[1].MemberID != initial.Children[0].Task.ID || rows[1].Body == "" {
		t.Fatalf("incorrect durable DSH inbox: %+v", rows)
	}
	if retry := inbox(call(principal.Token, args, "")); len(retry) != 2 || retry[1].ID != rows[1].ID {
		t.Fatalf("retry changed notice identity: %+v", retry)
	}
	if wrong := inbox(call(other.Token, args, string(dshID))); len(wrong) != 0 {
		t.Fatalf("a different principal spoofed the DSH session header: %+v", wrong)
	}
	requireReply(t, call(other.Token, map[string]any{"task_id": initial.Task.ID, "dsh_session_id": dshID}, ""), ports.ErrUsage)
	path := "/api/v1/tasks/" + string(initial.Task.ID)
	if wrong := inbox(replyFrom(t, f.handler(), request(f.ctx, "GET", path, "", ""))); len(wrong) != 0 {
		t.Fatalf("REST received DSH notices: %+v", wrong)
	}
	principal.DSHSession = otherID
	f.cfg.Principals[principal.Name] = principal
	if wrong := inbox(call(principal.Token, args, string(dshID))); len(wrong) != 0 {
		t.Fatalf("a re-registered principal received the old session's notices: %+v", wrong)
	}
	principal.DSHSession = dshID
	f.cfg.Principals[principal.Name] = principal
	muted, err := json.Marshal(map[string]any{"muted_repos": []string{f.repo.Root}})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(f.root, "settings.json"), muted, 0600))
	if muted := inbox(call(principal.Token, args, "")); len(muted) != 0 {
		t.Fatalf("muted repository returned DSH notices: %+v", muted)
	}
	must(t, os.Remove(filepath.Join(f.root, "settings.json")))
	must(t, p.RequestParentStop(f.ctx, initial.Task.ID, initial.Epoch))
	if stopped := inbox(call(principal.Token, args, "")); len(stopped) != 2 || stopped[1].Current {
		t.Fatalf("stopped workflow had an actionable notice: %+v", stopped)
	}
}
