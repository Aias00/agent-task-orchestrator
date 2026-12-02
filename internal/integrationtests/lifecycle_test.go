package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestLifecycleIngressAcrossRESTAndMCP(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	f.gw.Backend.Ingress = f.journal
	trees := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = trees
	var launched int
	f.app.Launcher = launchFunc{launch: func(_ context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		launched++
		f.claim(t, prep.Task.ID, prep.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	h := f.handler()
	body := submitBody(t, raw)
	anonymous := request(f.ctx, "POST", "/api/v1/tasks", body, "untrusted-key")
	anonymous.Header.Set("Authorization", "Bearer fake-private-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, anonymous)
	denied := decode[envelope.Result](t, w.Body.Bytes())
	requireReply(t, denied, ports.ErrAuthRequired)
	if !contract.ValidID(denied.IngressID, "ingress") || w.Header().Get("X-ATO-Ingress-ID") != denied.IngressID {
		t.Fatalf("missing denied ingress reference: %+v", denied)
	}
	rejected, err := f.journal.ReadIngress(f.ctx, denied.IngressID)
	must(t, err)
	if rejected.Principal != "" || rejected.TaskID != "" || rejected.LogicalID != "" || rejected.Outcome != "rejected" {
		t.Fatalf("pre-auth attribution: %+v", rejected)
	}

	invalid := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", `{"spec": [invalid]`, "invalid-key"))
	requireReply(t, invalid, ports.ErrInvalidJSON)
	bad, err := f.journal.ReadIngress(f.ctx, invalid.IngressID)
	must(t, err)
	if bad.Outcome != "invalid" || bad.TaskID != "" || bad.Principal != "fixture" || bad.Transport != "rest" {
		t.Fatalf("bad parse outcome: %+v", bad)
	}

	// A claimed ingress ID must never join another request to an operation.
	original := request(f.ctx, "POST", "/api/v1/tasks", body, "submit-lifecycle")
	original.Header.Set("X-ATO-Ingress-ID", denied.IngressID)
	first := replyFrom(t, h, original)
	requireReply(t, first, "")
	args := fmt.Sprintf(`{"repo":"demo","spec":%s,"request_id":"submit-lifecycle"}`, raw)
	mcp := request(f.ctx, "POST", "/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ato_submit","arguments":%s}}`, args), "")
	mcp.Header.Set("Accept", "application/json, text/event-stream")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, mcp)
	result := decode[struct {
		Result struct{ Content []struct{ Text string } }
	}](t, w.Body.Bytes())
	if len(result.Result.Content) != 1 {
		t.Fatalf("MCP result: %s", w.Body)
	}
	replay := decode[envelope.Result](t, []byte(result.Result.Content[0].Text))
	requireReply(t, replay, "")
	a, err := f.journal.ReadIngress(f.ctx, first.IngressID)
	must(t, err)
	b, err := f.journal.ReadIngress(f.ctx, replay.IngressID)
	must(t, err)
	if launched != 1 || trees.creates != 1 || a.ID == b.ID || a.ID == denied.IngressID || !b.Duplicate || a.Duplicate ||
		b.Transport != "mcp_http" || a.LogicalID == "" || a.LogicalID != b.LogicalID || a.TaskID != b.TaskID || a.RunID != b.RunID {
		t.Fatalf("wrong correlation: initial=%+v replay=%+v creates=%d launches=%d", a, b, trees.creates, launched)
	}

	var out bytes.Buffer
	opts := cli.Options{Gateway: f.gw, Host: &host.Services{App: f.app}, Out: &out, Err: &out}
	if exit := cli.Run(f.ctx, opts, []string{"trace", "--ingress", invalid.IngressID}); exit != 0 {
		t.Fatalf("unbound ingress query: %s", out.String())
	}
	out.Reset()
	if exit := cli.Run(f.ctx, opts, []string{"project", "trace", string(a.TaskID), "--full", "--limit", "1"}); exit != 0 {
		t.Fatalf("task trace: %s", out.String())
	}
	view := decode[ports.LifecycleView](t, decode[envelope.Result](t, out.Bytes()).Data)
	if view.RunID == nil || *view.RunID != a.RunID || view.IngressNext == nil || view.Sources["runtime"].Next == nil {
		t.Fatalf("missing run or page cursors: %+v", view)
	}
}

type failIngressFinish struct{ ports.IngressStore }

func (failIngressFinish) FinishIngress(context.Context, ports.IngressAttempt) error {
	return contract.Error(ports.ErrBusy, nil)
}

func TestLifecycleAuditFailureDoesNotReopenSubmission(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	trees := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = trees
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	f.gw.Backend.Ingress = failIngressFinish{IngressStore: f.journal}
	h := f.handler()
	first := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, raw), "audit-write-failure"))
	requireReply(t, first, "")
	retry := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, raw), "audit-write-failure"))
	requireReply(t, retry, "")
	pending, err := f.journal.ReadIngress(f.ctx, first.IngressID)
	must(t, err)
	receipt := decode[ports.SubmissionReceipt](t, first.Data)
	if first.IngressState != "unconfirmed" || retry.IngressState != "unconfirmed" || pending.LogicalID == "" || receipt.Task.ID == "" ||
		trees.creates != 1 || pending.TaskID != receipt.Task.ID || pending.Outcome != "pending" || pending.Finished != nil {
		t.Fatalf("lost owner link or reopened effect: creates=%d pending=%+v", trees.creates, pending)
	}
	if first.IngressID == retry.IngressID {
		t.Fatal("attempt ID reused")
	}
}

func TestLifecycleCLIRunRecordsFailureBeforeTaskCreation(t *testing.T) {
	f := newLocal(t)
	f.gw.Backend.Ingress = f.journal
	var out, stderr bytes.Buffer
	opts := cli.Options{Gateway: f.gw, Host: &host.Services{App: f.app}, Out: &out, Err: &stderr}
	if cli.Run(f.ctx, opts, []string{"run", "--repo", "@demo", "--spec", f.root + "/absent.json"}) == 0 {
		t.Fatal("missing spec accepted")
	}
	res := decode[envelope.Result](t, out.Bytes())
	requireReply(t, res, ports.ErrInvalidSpec)
	a, err := f.journal.ReadIngress(f.ctx, res.IngressID)
	must(t, err)
	if a.Outcome != "invalid" || a.Principal != "@local" || a.Transport != "cli" || a.TaskID != "" {
		t.Fatalf("early CLI attempt: %+v", a)
	}
}

type failIngressStart struct{ ports.IngressStore }

func (failIngressStart) StartIngress(context.Context, ports.IngressAttempt) error {
	return contract.Error(ports.ErrBusy, nil)
}

type ingressStartHook struct {
	ports.IngressStore
	onStart func()
}

func (h ingressStartHook) StartIngress(ctx context.Context, attempt ports.IngressAttempt) error {
	h.onStart()
	return h.IngressStore.StartIngress(ctx, attempt)
}

func TestLifecycleIssueCreationWaitsForIngressWriter(t *testing.T) {
	local := newLocal(t)
	f := newIssueWorkbench(t, local)
	must(t, f.journal.EnsureIngress(f.ctx))
	db, err := sql.Open("sqlite", sqlite.RequestPath(f.path))
	must(t, err)
	defer db.Close()
	conn, err := db.Conn(f.ctx)
	must(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(f.ctx, "BEGIN IMMEDIATE")
	must(t, err)
	released := make(chan error, 1)
	f.gw.Backend.Ingress = ingressStartHook{f.journal, func() {
		time.AfterFunc(200*time.Millisecond, func() {
			_, err := conn.ExecContext(f.ctx, "ROLLBACK")
			released <- err
		})
	}}
	result := f.call(t, "POST", "/api/v1/issues", "issue-during-audit-write",
		map[string]any{"project_id": f.project.ID, "title": "Fixture", "objective": "Prove the audit reservation survives brief write contention"})
	select {
	case err := <-released:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the ingress writer fixture was not released")
	}
	requireReply(t, result, "")
	a, err := f.journal.ReadIngress(f.ctx, result.IngressID)
	must(t, err)
	if a.Principal != "fixture" || a.Outcome != "accepted" || a.Finished == nil {
		t.Fatalf("issue ingress was not durably settled: %+v", a)
	}
}

func TestLifecycleUnavailableReservationBlocksSubmission(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	trees := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = trees
	var launches int
	f.app.Launcher = launchFunc{launch: func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		return ports.LaunchReceipt{}, nil
	}}
	f.gw.Backend.Ingress = failIngressStart{f.journal}
	result := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, raw), "no-ingress"))
	requireReply(t, result, ports.ErrBusy)
	if result.IngressID != "" || trees.creates != 0 || launches != 0 {
		t.Fatalf("effect without ingress reservation: %+v creates=%d launches=%d", result, trees.creates, launches)
	}
}
