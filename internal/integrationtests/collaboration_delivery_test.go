package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type deliveryTransport func(*http.Request) (*http.Response, error)

func (f deliveryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type rollbackPreviewWrite struct{ ports.ProjectRepository }
type failPreviewSettlement struct{ ports.ProjectWriteTx }

func (failPreviewSettlement) SettleRequest(ports.PrincipalID, ports.RequestKey, ports.SHA256, ports.JSONDocument) error {
	return errors.New("fixture lost the node effect settlement")
}

func (r rollbackPreviewWrite) DispatchWrite(ctx context.Context, fn func(ports.ProjectWriteTx) error) error {
	return r.ProjectRepository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		return fn(failPreviewSettlement{tx})
	})
}

func deliveryReadback(t *testing.T, f *localFixture, app *application.Projects, projectPath string, issue ports.IssueID,
	root ports.TaskID, base ports.GitOID, rest func(string, string, string, any) json.RawMessage,
	call func(string, string, string, any, bool) envelope.Result) {
	t.Helper()
	issuePath := "/api/v1/issues/" + string(issue)
	caller := auth.NetworkCaller(f.cfg.Principals["fixture"], ports.OriginREST, ports.LocalAuthority)
	vcs := ports.VCSReceipt{ID: "retained-delivery", State: "unknown", Subject: ports.VCSSubject{
		Project: decode[ports.Issue](t, rest("GET", issuePath, "", nil)).Project, Issue: issue, Root: root,
		Remote: "github", Head: "delivery", Commit: base, Base: "main",
	}}
	must(t, app.Repository.Write(f.ctx, func(tx ports.ProjectWriteTx) error {
		return tx.InsertVCSIntent(ports.VCSIntent{Receipt: vcs, Caller: caller, Issued: true, Marker: "retained-marker"})
	}))
	vcsPath := "/api/v1/vcs/" + string(vcs.ID)
	if got := decode[ports.VCSReceipt](t, rest("GET", vcsPath, "", nil)); got.State != "unknown" || got.Correlation != "retained-marker" {
		t.Fatalf("unsettled historical delivery: %+v", got)
	}
	const reviewURL = "https://git.delivery.invalid/fixture/demo/pull/4"
	rest("POST", vcsPath+"/settle", "settle-delivery", map[string]string{"url": reviewURL})
	rows := decode[[]ports.VCSReceipt](t, rest("GET", issuePath+"/vcs", "", nil))
	if len(rows) != 1 || rows[0].State != "accepted" || rows[0].External == nil || rows[0].External.URL != reviewURL {
		t.Fatalf("workbench lost the recorded external result: %+v", rows)
	}
	current := decode[ports.Issue](t, rest("GET", issuePath, "", nil))
	recorded := decode[ports.IssueEvent](t, rest("POST", issuePath+"/deliveries", "record-delivery", map[string]any{
		"revision": current.Revision, "task_id": root, "url": reviewURL,
	}))
	if recorded.Delivery == nil || recorded.Delivery.URL != reviewURL || recorded.DeliveryTask != root {
		t.Fatalf("workbench lost the task delivery: %+v", recorded)
	}

	facts := decode[application.TaskDeliveryFacts](t, rest("GET", "/api/v1/tasks/"+string(root)+"/delivery-facts", "", nil))
	if facts.TaskID != root || len(facts.Reports) != 2 || facts.Reports[0].URL != reviewURL ||
		facts.Reports[0].Actor != string(recorded.Actor) || facts.Reports[0].Commit != "" ||
		facts.Reports[1].Source != "historical_settlement" || facts.Reports[1].URL != reviewURL {
		t.Fatalf("task delivery read lost the authorized task-level reports: %+v", facts)
	}

	resources := projectPath + "/resources"
	resource := decode[ports.ProjectResource](t, rest("POST", resources, "capture-delivery", map[string]any{
		"repo": "demo", "paths": []string{"interface.txt"}, "nodes": []string{"local"},
	}))
	envPath := resources + "/" + string(resource.ID) + "/environments/" + string(root)
	requireReply(t, call("POST", envPath, "retired-prepare", map[string]string{"node": "local", "action": "prepare"}, true), ports.ErrUnsupportedCapability)
	if latest := decode[ports.ResourceEnvironment](t, rest("GET", envPath+"?node=local", "", nil)); latest.State != "absent" {
		t.Fatalf("retired prepare changed the environment: %+v", latest)
	}
}

func deliveryCLI(t *testing.T, f *localFixture, op string, args map[string]any) envelope.Result {
	t.Helper()
	body, err := json.Marshal(args)
	must(t, err)
	var out, stderr bytes.Buffer
	status := cli.Run(f.ctx, cli.Options{Gateway: f.gw, Out: &out, Err: &stderr}, []string{"project", "call", op, string(body)})
	if status != 0 {
		t.Fatalf("CLI %s: code %d %s %s", op, status, &out, &stderr)
	}
	return decode[envelope.Result](t, out.Bytes())
}

func deliveryMCP(t *testing.T, f *localFixture, h http.Handler, name string, args map[string]any) envelope.Result {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "ato_" + name, "arguments": args}})
	must(t, err)
	r := request(f.ctx, "POST", "/mcp", string(raw), "")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	got := decode[struct {
		Result struct{ Content []struct{ Text string } }
	}](t, w.Body.Bytes())
	if w.Code != 200 || len(got.Result.Content) != 1 {
		t.Fatalf("MCP %s: %d %s", name, w.Code, w.Body)
	}
	return decode[envelope.Result](t, []byte(got.Result.Content[0].Text))
}
