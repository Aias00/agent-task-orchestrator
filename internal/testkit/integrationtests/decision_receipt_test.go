package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestDecisionReceipt(t *testing.T) {
	t.Run("local_question_and_dsh_pull", testLocalDecisionReceipt)
	t.Run("local_product", testLocalProductDecision)
	t.Run("local_parent_generation", testParentProductDecision)
	t.Run("node_journal", testNodeDecisionReceipt)
	t.Run("cluster_node_and_pg", testClusterDecisionReceipt)
}

const decisionDSHSession ports.DSHSessionID = "session-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

type decisionClient struct {
	t       *testing.T
	handler http.Handler
	token   string
}

func (c decisionClient) rest(ctx context.Context, method, path, key string, args map[string]any) envelope.Result {
	c.t.Helper()
	var body string
	if args != nil {
		body = jsonText(c.t, args)
	}
	req := request(ctx, method, path, body, key)
	req.Header.Set("Authorization", "Bearer "+c.token)
	return replyFrom(c.t, c.handler, req)
}

func (c decisionClient) mcp(ctx context.Context, name string, args map[string]any) envelope.Result {
	c.t.Helper()
	raw := maintenanceMCP(c.t, c.handler, ctx, c.token, "tools/call", map[string]any{"name": name, "arguments": args})
	return decode[struct {
		Result envelope.Result `json:"structuredContent"`
	}](c.t, raw).Result
}

func taskPath(id ports.TaskID) string { return "/api/v1/tasks/" + string(id) }

func decisionFromMutation(t *testing.T, reply envelope.Result) ports.DecisionReceipt {
	t.Helper()
	requireReply(t, reply, "")
	r := decode[ports.ControlReceipt](t, reply.Data)
	if r.State != ports.EffectApplied || len(r.Detail) == 0 {
		t.Fatalf("mutation did not return an applied business receipt: %s", reply.Data)
	}
	d := decode[struct {
		Decision ports.DecisionReceipt `json:"decision"`
	}](t, r.Detail).Decision
	if d.ID == "" || d.RecordedAt <= 0 || d.Version != 1 || d.State != "recorded" {
		t.Fatalf("invalid receipt: %+v", d)
	}
	return d
}

func assertSameDecision(t *testing.T, expected ports.DecisionReceipt, actual ports.DecisionReceipt) {
	t.Helper()
	if jsonText(t, expected) != jsonText(t, actual) {
		t.Fatalf("business receipt changed: got %+v, want %+v", actual, expected)
	}
}

func requireAnswerWriter(t *testing.T, reply envelope.Result, want bool) {
	t.Helper()
	requireReply(t, reply, "")
	detail := decode[ports.ControlReceipt](t, reply.Data).Detail
	proof := decode[struct {
		RecordedByRequest *bool `json:"answer_recorded_by_request"`
	}](t, detail).RecordedByRequest
	if proof == nil || *proof != want || bytes.Contains(detail, []byte("answer_request_sha256")) {
		t.Fatalf("expected answer writer proof %t without private binding: %s", want, detail)
	}
}

func lookupDecision(t *testing.T, c decisionClient, ctx context.Context, id ports.TaskID, occurrence string) ports.DecisionReceipt {
	t.Helper()
	reply := c.mcp(ctx, "ato_decision_receipt", map[string]any{"task_id": id, "occurrence_id": occurrence})
	requireReply(t, reply, "")
	return decode[ports.DecisionReceipt](t, reply.Data)
}

func inboxOccurrence(t *testing.T, reply envelope.Result) ports.DecisionOccurrence {
	t.Helper()
	requireReply(t, reply, "")
	rows := decode[struct {
		Requests []struct {
			Occurrence ports.DecisionOccurrence `json:"occurrence"`
		} `json:"requests"`
	}](t, reply.Data).Requests
	if len(rows) != 1 || rows[0].Occurrence.ID == "" {
		t.Fatalf("expected one actionable occurrence: %s", reply.Data)
	}
	return rows[0].Occurrence
}

func localDecisionClients(t *testing.T, f *localFixture) (decisionClient, decisionClient, decisionClient) {
	t.Helper()
	codex := f.cfg.Principals["fixture"]
	dsh := codex
	dsh.Name, dsh.Token, dsh.DSHSession = "dsh", "registered-dsh-fixture", decisionDSHSession
	f.cfg.Principals[dsh.Name] = dsh
	reader := codex
	reader.Name, reader.Token = "reader", "read-only-fixture"
	reader.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	f.cfg.Principals[reader.Name] = reader
	h := f.handler()
	return decisionClient{t, h, codex.Token}, decisionClient{t, h, dsh.Token}, decisionClient{t, h, reader.Token}
}

func testLocalDecisionReceipt(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	codex, dsh, reader := localDecisionClients(t, f)
	principal := f.cfg.Principals["dsh"]
	origin, err := parent.SubmissionOrigin(f.ctx, auth.NetworkCaller(principal, ports.OriginMCP, ports.LocalAuthority), nil)
	must(t, err)
	p, initial := seedParentFrom(t, f, []string{"child"}, json.RawMessage(`[
		{"id":"child","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
	]`), auth.NetworkCaller(principal, ports.OriginMCP, ports.LocalAuthority), origin)
	child := initial.Children[0].Task.ID
	f.seed(t, child, runTwo, f.repo)
	trust := host.LocalTrust{Parents: p, Rows: f.store, Repos: f.queries.Repos}
	f.app.Authorization, f.gw.Backend.Authorizer, f.queries.Auth = trust, trust, trust
	f.queries.Layout.StateRoot = f.root
	fallback := *f.app
	cmd := &application.ParentCommands{Local: &fallback, Service: parent.Service{Authority: p, Auth: trust},
		Engine: &parent.Engine{Authority: p, LocalLeases: p}}
	f.queries.Parent, f.app.Parent = cmd, cmd
	cp := parentCheckpoint(t, initial.Document)
	member := cp["nodes"].(map[string]any)["child"].(map[string]any)
	member["state"], member["generation"], member["run_id"] = "waiting_input", 1, runTwo
	after := initial
	after.Document, err = contract.Encode(cp)
	must(t, err)
	must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: initial, After: after}))
	// The registered DSH session pulls the parent notice. Reading it leaves the
	// opened question and the outbox acknowledgement independent of decisions.
	question, err := f.app.OpenTaskQuestion(f.ctx, child, "", ports.AskRequest{Kind: "confirm", Question: "Proceed?"})
	must(t, err)
	status := dsh.mcp(f.ctx, "ato_status", map[string]any{"task_id": initial.Task.ID})
	requireReply(t, status, "")
	if !bytes.Contains(status.Data, []byte(`"parent_exception_inbox"`)) || bytes.Contains(status.Data, []byte(decisionDSHSession)) {
		t.Fatalf("expected a private registration to select the DSH inbox: %s", status.Data)
	}
	unregistered := codex.mcp(f.ctx, "ato_status", map[string]any{"task_id": initial.Task.ID})
	requireReply(t, unregistered, "")
	if bytes.Contains(unregistered.Data, []byte(`"parent_exception_inbox"`)) {
		t.Fatalf("unregistered caller received a DSH notice: %s", unregistered.Data)
	}
	qPath := taskPath(child)
	o := inboxOccurrence(t, dsh.mcp(f.ctx, "ato_inbox", map[string]any{"task_id": child}))
	if o.QuestionID != question.ID || o.RunID == nil || *o.RunID != runTwo || o.InputSHA256 == "" {
		t.Fatalf("question occurrence lacks execution binding: %+v", o)
	}
	decisionPath := qPath + "/decisions/" + o.ID
	requireReply(t, codex.rest(f.ctx, http.MethodGet, decisionPath, "", nil), ports.ErrNotFound)
	receiptPage := dsh.mcp(f.ctx, "ato_receipts", map[string]any{"task_id": initial.Task.ID, "consumer": "dsh"})
	requireReply(t, receiptPage, "")
	notices := decode[struct {
		Receipts []struct {
			ID     string `json:"receipt_id"`
			Cursor int64  `json:"cursor"`
		} `json:"receipts"`
	}](t, receiptPage.Data).Receipts
	if len(notices) != 1 {
		t.Fatalf("fixture has no unique receipt to acknowledge: %s", receiptPage.Data)
	}
	requireReply(t, dsh.rest(f.ctx, http.MethodPost, taskPath(initial.Task.ID)+"/receipts/ack", "transport",
		map[string]any{"consumer": "dsh", "cursor": notices[0].Cursor, "receipt_id": notices[0].ID}), "")
	requireReply(t, codex.rest(f.ctx, http.MethodGet, decisionPath, "", nil), ports.ErrNotFound)
	answerPath := qPath + "/questions/" + string(question.ID) + "/answer"
	requireReply(t, reader.rest(f.ctx, http.MethodPost, answerPath, "unauthorized", map[string]any{"answer": "no", "occurrence_id": o.ID}), ports.ErrForbidden)
	requireReply(t, reader.rest(f.ctx, http.MethodGet, decisionPath, "", nil), ports.ErrForbidden)
	requireReply(t, codex.rest(f.ctx, http.MethodPost, answerPath, "spoof", map[string]any{"answer": "no", "occurrence_id": o.ID, "actor_ref": "other"}), ports.ErrUsage)
	requireReply(t, codex.rest(f.ctx, http.MethodGet, taskPath(taskOne)+"/decisions/"+o.ID, "", nil), ports.ErrNotFound)

	choices := []string{"approve-private-answer", "reject-private-answer"}
	type attempt struct {
		idx   int
		reply envelope.Result
	}
	replies := make(chan attempt, 2)
	go func() {
		replies <- attempt{0, codex.rest(f.ctx, http.MethodPost, answerPath, "codex-first", map[string]any{"answer": choices[0], "occurrence_id": o.ID})}
	}()
	go func() {
		replies <- attempt{1, dsh.mcp(f.ctx, "ato_answer", map[string]any{"task_id": child, "question_id": question.ID,
			"answer": choices[1], "occurrence_id": o.ID, "request_id": "dsh-first"})}
	}()
	first, second := <-replies, <-replies
	if !first.reply.OK {
		first, second = second, first
	}
	d := decisionFromMutation(t, first.reply)
	requireAnswerWriter(t, first.reply, true)
	requireReply(t, second.reply, ports.ErrDecisionConflict)
	wantActor, wantOrigin := ports.PrincipalID("fixture"), ports.OriginREST
	if first.idx == 1 {
		wantActor, wantOrigin = "dsh", ports.OriginMCP
	}
	if d.Actor != wantActor || d.Origin != wantOrigin || d.Occurrence.ID != o.ID {
		t.Fatalf("wrong winner attribution: %+v", d)
	}
	replayed := dsh.mcp(f.ctx, "ato_answer", map[string]any{"task_id": child, "question_id": question.ID,
		"answer": choices[first.idx], "occurrence_id": o.ID, "request_id": "different-request"})
	assertSameDecision(t, d, decisionFromMutation(t, replayed))
	requireAnswerWriter(t, replayed, false)
	assertSameDecision(t, d, lookupDecision(t, dsh, f.ctx, child, o.ID))
	res := codex.rest(f.ctx, http.MethodGet, decisionPath, "", nil)
	requireReply(t, res, "")
	if bytes.Contains(res.Data, []byte("private-answer")) || bytes.Contains(res.Data, []byte(decisionDSHSession)) {
		t.Fatalf("private payload or device in business receipt: %s", res.Data)
	}
	trace := reader.rest(f.ctx, http.MethodGet, qPath+"/trace", "", nil)
	requireReply(t, trace, "")
	if bytes.Contains(trace.Data, []byte("actor_ref")) || bytes.Contains(trace.Data, []byte("private-answer")) || bytes.Contains(trace.Data, []byte("answer_request_sha256")) {
		t.Fatalf("trace bypassed human receipt authorization: %s", trace.Data)
	}

	stale, err := f.app.OpenTaskQuestion(f.ctx, child, "", ports.AskRequest{Kind: "confirm", Question: "Answer before the rebuild?"})
	must(t, err)
	beforeRebuild, err := p.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	cp = parentCheckpoint(t, beforeRebuild.Document)
	member = cp["nodes"].(map[string]any)["child"].(map[string]any)
	member["state"], member["generation"], member["run_id"] = "resetting", 2, nil
	afterRebuild := beforeRebuild
	afterRebuild.Document, err = contract.Encode(cp)
	must(t, err)
	must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: beforeRebuild, After: afterRebuild}))
	requireReply(t, codex.rest(f.ctx, http.MethodPost, qPath+"/questions/"+string(stale.ID)+"/answer", "late-answer",
		map[string]any{"answer": "yes", "occurrence_id": stale.Occurrence.ID}), ports.ErrStaleRequest)
	requireReply(t, codex.rest(f.ctx, http.MethodGet, qPath+"/decisions/"+stale.Occurrence.ID, "", nil), ports.ErrNotFound)
	assertSameDecision(t, d, lookupDecision(t, dsh, f.ctx, child, o.ID))

	legacy, err := f.app.OpenTaskQuestion(f.ctx, taskOne, "", ports.AskRequest{Kind: "confirm", Question: "Legacy?"})
	must(t, err)
	queue, err := f.store.Pending(f.ctx)
	must(t, err)
	var notice *ports.Notification
	for i := range queue {
		if queue[i].TaskID == taskOne && queue[i].Kind == ports.NoticeQuestion {
			notice = &queue[i]
		}
	}
	if notice == nil || notice.Target == nil || *notice.Target != session {
		t.Fatal("the original Codex session did not get a push notice")
	}
	claim, err := f.store.Claim(f.ctx, *notice)
	must(t, err)
	if claim == nil {
		t.Fatal("missing Codex notification claim")
	}
	push, err := f.store.Begin(f.ctx, *claim, nil)
	must(t, err)
	if push == nil {
		t.Fatal("missing Codex notification delivery attempt")
	}
	sent, err := f.store.Finish(f.ctx, *push, ports.QueueReceipt{AttemptID: push.AttemptID, Binding: push.Binding, Target: session,
		MessageID: "31345678-1234-4234-9234-123456789abc"})
	must(t, err)
	if !sent {
		t.Fatal("synthetic Codex delivery acknowledgement did not settle")
	}
	requireReply(t, codex.rest(f.ctx, http.MethodGet, taskPath(taskOne)+"/decisions/"+legacy.Occurrence.ID, "", nil), ports.ErrNotFound)
	fixtureSQL(t, f, `UPDATE events SET detail_json=json_remove(detail_json,'$.occurrence') WHERE task_id=? AND kind='question_opened'`, taskOne)
	legacyReply := codex.rest(f.ctx, http.MethodPost, taskPath(taskOne)+"/questions/"+string(legacy.ID)+"/answer", "legacy", map[string]any{"answer": "compatible"})
	requireReply(t, legacyReply, "")
	if bytes.Contains(legacyReply.Data, []byte("actor_ref")) {
		t.Fatalf("legacy occurrence provenance was fabricated: %s", legacyReply.Data)
	}
}

func finishDecisionProduct(t *testing.T, f *maintenanceFixture, run ports.RunBinding) {
	t.Helper()
	ctx := f.ctx
	row, err := f.store.Task(ctx, run.Task.ID)
	must(t, err)
	worktree := runtime.Worktree(*row.Worktree)
	product, err := f.queries.Git.Snapshot(ctx, worktree)
	must(t, err)
	run.Attempt = 1
	input, err := f.store.FreezeInputs(ctx, run)
	must(t, err)
	dispatch, err := f.store.OpenCheckDispatch(ctx, ports.CheckRequest{Binding: run, Worktree: worktree, Snapshot: &product.ID, Inputs: input})
	must(t, err)
	proof := ports.ProofBinding{TaskID: run.Task.ID, RunID: &run.RunID, Attempt: &run.Attempt, ProductID: &product.ID, Base: &product.Base, Input: &input}
	must(t, f.store.SaveChecks(ctx, ports.CheckSet{Run: run, Binding: proof, Dispatch: &dispatch, Passed: true, ExpectedInputs: input}))
	product.Run, product.InputRevision, product.InputSHA256 = run, &input.Revision, &input.Digest
	product.ChecksSHA256, err = contract.ProductChecksDigest(nil)
	must(t, err)
	product.Document, err = contract.Encode(map[string]any{"product_id": product.ID, "base": product.Base, "run_id": run.RunID,
		"checks_sha256": product.ChecksSHA256, "task_input": map[string]any{"revision": input.Revision, "sha256": input.Digest}})
	must(t, err)
	_, err = f.store.SettleRun(ctx, ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, State: "completed", Product: &product, ExpectedInputs: input})
	must(t, err)
}

func localDecisionProductTask(t *testing.T, f *maintenanceFixture) ports.TaskBinding {
	t.Helper()
	b := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	wt, err := f.app.Worktrees.Create(f.ctx, b, f.spec)
	must(t, err)
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: b},
		Spec: f.spec, Worktree: &wt, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: pointer(session)}},
		Run: &ports.RunPreparation{Task: b, RunID: runOne, Kind: ports.RunInitial, Frozen: f.spec}})
	must(t, err)
	f.app.Locks = platform.Locks{}
	finishDecisionProduct(t, f, f.claim(t, b.ID, runOne))
	return b
}

func acceptanceOccurrence(t *testing.T, reply envelope.Result) ports.DecisionOccurrence {
	t.Helper()
	requireReply(t, reply, "")
	o := decode[struct {
		Occurrence ports.DecisionOccurrence `json:"acceptance_occurrence"`
	}](t, reply.Data).Occurrence
	if o.ID == "" || o.ProductID == "" || o.RunID == nil || o.InputSHA256 == "" {
		t.Fatalf("missing acceptance occurrence binding: %s", reply.Data)
	}
	return o
}

func testLocalProductDecision(t *testing.T) {
	f := newMaintenanceNode(t)
	f.spec.Document = json.RawMessage(`{"worker_contract":{"acceptance":[{"id":"inspect","kind":"manual","description":"Inspect the product"}]}}`)
	f.spec.Digest = contract.SHA256(f.spec.Document)
	b := localDecisionProductTask(t, f)
	codex, dsh, reader := localDecisionClients(t, f.localFixture)
	path := taskPath(b.ID)
	o := acceptanceOccurrence(t, codex.rest(f.ctx, http.MethodGet, path, "", nil))
	requireReply(t, reader.rest(f.ctx, http.MethodPost, path+"/accept", "no-human", map[string]any{"occurrence_id": o.ID}), ports.ErrForbidden)
	// Reuse the exact checkout and content on a subsequent run. The old
	// occurrence must become stale even when the product fingerprint matches.
	fixtureSQL(t, f.localFixture, `UPDATE tasks SET status='blocked' WHERE id=?`, b.ID)
	row, err := f.store.Task(f.ctx, b.ID)
	must(t, err)
	_, err = f.store.PrepareRun(f.ctx, ports.RunPreparation{Task: b, RunID: runTwo, Kind: ports.RunResume, Frozen: f.spec, ExpectedRowRevision: row.Revision})
	must(t, err)
	finishDecisionProduct(t, f, f.claim(t, b.ID, runTwo))
	now := acceptanceOccurrence(t, codex.rest(f.ctx, http.MethodGet, path, "", nil))
	if now.ID == o.ID || now.ProductID != o.ProductID || *now.RunID != runTwo {
		t.Fatalf("test did not produce the same tree on a distinct run: %+v %+v", o, now)
	}
	requireReply(t, codex.rest(f.ctx, http.MethodPost, path+"/accept", "stale", map[string]any{"occurrence_id": o.ID}), ports.ErrProductChanged)
	requireReply(t, codex.rest(f.ctx, http.MethodGet, path+"/decisions/"+now.ID, "", nil), ports.ErrNotFound)
	if page := actionItemsPage(t, codex.mcp(f.ctx, "ato_action_items", nil)); page.Count != 1 ||
		page.Items[0].Occurrence == nil || page.Items[0].Occurrence.ID != now.ID {
		t.Fatalf("pending product did not carry its authority's occurrence: %+v", page)
	}
	first := decisionFromMutation(t, dsh.mcp(f.ctx, "ato_accept", map[string]any{"task_id": b.ID, "occurrence_id": now.ID,
		"evidence": "private acceptance attachment", "request_id": "accepted"}))
	if first.Actor != "dsh" || first.Origin != ports.OriginMCP {
		t.Fatalf("acceptance actor or origin came from the wrong request: %+v", first)
	}
	replay := decisionFromMutation(t, codex.rest(f.ctx, http.MethodPost, path+"/accept", "same-note",
		map[string]any{"occurrence_id": now.ID, "evidence": "private acceptance attachment"}))
	assertSameDecision(t, first, replay)
	requireReply(t, codex.rest(f.ctx, http.MethodPost, path+"/accept", "different-note", map[string]any{"occurrence_id": now.ID, "evidence": "different"}), ports.ErrDecisionConflict)
	assertSameDecision(t, first, lookupDecision(t, dsh, f.ctx, b.ID, now.ID))
	if page := actionItemsPage(t, codex.mcp(f.ctx, "ato_action_items", nil)); page.Count != 0 {
		t.Fatalf("accepted product remained pending: %+v", page)
	}
	var output bytes.Buffer
	code := cli.Run(f.ctx, cli.Options{Out: &output, Err: &output, Gateway: f.gw}, []string{"decision-receipt", "--task-id", string(b.ID), "--occurrence-id", now.ID})
	if code != 0 {
		t.Fatalf("decision CLI exited %d: %s", code, output.String())
	}
	assertSameDecision(t, first, decode[ports.DecisionReceipt](t, decode[envelope.Result](t, output.Bytes()).Data))
}

func testClusterDecisionReceipt(t *testing.T) {
	pool, ctx := privatePostgres(t)
	f := newMaintenanceNode(t)
	f.app.Locks = platform.Locks{}
	b := f.node.Binding
	tokenSHA := contract.SHA256([]byte(fixtureNodeToken))
	grants := map[ports.PrincipalID]cluster.PrincipalGrant{}
	principals := map[ports.PrincipalID]auth.Principal{}
	policyActors := map[ports.PrincipalID]any{}
	for _, actor := range []auth.Principal{
		{Name: "codex", Token: "codex-fixture", Scopes: map[ports.Scope]bool{ports.ScopeHuman: true, ports.ScopeRead: true, ports.ScopeControl: true}},
		{Name: "dsh", Token: "dsh-fixture", DSHSession: decisionDSHSession, Scopes: map[ports.Scope]bool{ports.ScopeHuman: true, ports.ScopeRead: true}},
		{Name: "reader", Token: "reader-fixture", Scopes: map[ports.Scope]bool{ports.ScopeRead: true}},
		{Name: "outside", Token: "outside-fixture", Scopes: map[ports.Scope]bool{ports.ScopeHuman: true}},
	} {
		actor.Authority, actor.Repos = ports.ClusterAuthority, map[ports.RepoAlias]bool{f.repo.Alias: actor.Name != "outside"}
		principals[actor.Name] = actor
		grants[actor.Name] = cluster.PrincipalGrant{Scopes: actor.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{b.Node: actor.Repos}}
		// The authority rechecks the actor at dispatch. Use the listener's
		// grants in the persisted policy, including the outside caller's denial.
		repos := []ports.RepoAlias{}
		if actor.Repos[f.repo.Alias] {
			repos = append(repos, f.repo.Alias)
		}
		var scopes []ports.Scope
		for scope, enabled := range actor.Scopes {
			if enabled {
				scopes = append(scopes, scope)
			}
		}
		slices.Sort(scopes)
		policyActors[actor.Name] = map[string]any{
			"scopes": scopes,
			"grants": map[ports.NodeID][]ports.RepoAlias{b.Node: repos},
		}
	}
	policy, err := contract.Encode(map[string]any{"nodes": map[ports.NodeID]any{b.Node: map[string]any{
		"url": "https://node.invalid", "capacity": 2, "repositories": []ports.RepoAlias{f.repo.Alias}, "token_sha256": tokenSHA,
	}}, "principals": policyActors})
	must(t, err)
	authority := &postgres.Store{Pool: pool, Cluster: b.Cluster, Policy: policy, PolicySHA: contract.SHA256(policy), Codec: contract.Codec{},
		Nodes: map[ports.NodeID]postgres.NodeConfig{b.Node: {Capacity: 2, Repositories: []ports.RepoAlias{f.repo.Alias}, TokenSHA: tokenSHA}}}
	_, err = authority.Initialize(ctx)
	must(t, err)
	now := time.Now().UTC()
	must(t, authority.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: b, Capacity: 2, Repositories: []ports.RepoAlias{f.repo.Alias},
		ObservedAt: &now, Ready: true, Current: true, Runtime: &ports.RuntimeInstance{Binding: &b,
			Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}},
		[]ports.Repository{f.repo}, tokenSHA))
	f.node.Authority = authority
	service, scheduler, err := cluster.NewController(authority, authority, authority, f.rpc, grants, "decision-scheduler", time.Minute, 5*time.Second)
	must(t, err)
	tick := func() {
		t.Helper()
		did, err := scheduler.Tick(ctx)
		must(t, err)
		if !did {
			t.Fatal("scheduler did not claim a command")
		}
	}
	gw := &gateway.Gateway{Backend: gateway.Backend{Commands: service, Queries: service, Authorizer: service.Auth, Projector: presentation.New()}}
	h := (&rest.Service{Gateway: gw, Config: auth.Config{Principals: principals, AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20},
		Ops: catalog.ServerOperations(ports.ClusterAuthority, false), MCPPath: "/mcp"}).NewHandler()
	codex := decisionClient{t, h, principals["codex"].Token}
	dsh := decisionClient{t, h, principals["dsh"].Token}
	reader := decisionClient{t, h, principals["reader"].Token}
	outside := decisionClient{t, h, principals["outside"].Token}
	cl := f.task()
	_, err = authority.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Task: cl.Task, Frozen: &cl,
		Request: ports.RequestIntent{Operation: ports.OpSubmit, Key: "seed", Digest: contract.SHA256([]byte("seed")),
			Caller: auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority)}})
	must(t, err)
	tick()
	path := taskPath(cl.Task.ID)
	question, err := f.app.OpenTaskQuestion(f.ctx, cl.Task.ID, "", ports.AskRequest{Kind: "confirm", Question: "Proceed on node?"})
	must(t, err)
	o := inboxOccurrence(t, dsh.mcp(ctx, "ato_inbox", map[string]any{"task_id": cl.Task.ID}))
	ap := path + "/questions/" + string(question.ID) + "/answer"
	body := map[string]any{"answer": "proceed", "occurrence_id": o.ID}
	pending := codex.rest(ctx, http.MethodPost, ap, "decision", body)
	requireReply(t, pending, "")
	if r := decode[ports.ControlReceipt](t, pending.Data); r.State != ports.EffectPrepared || bytes.Contains(r.Detail, []byte(`"decision"`)) {
		t.Fatalf("PG admission claimed a recorded decision: %+v", r)
	}
	dp := path + "/decisions/" + o.ID
	requireReply(t, codex.rest(ctx, http.MethodGet, dp, "", nil), ports.ErrNotFound)
	requireReply(t, reader.rest(ctx, http.MethodGet, dp, "", nil), ports.ErrForbidden)
	requireReply(t, outside.rest(ctx, http.MethodGet, dp, "", nil), ports.ErrNotFound)
	// The real scheduler calls the node journal and loses the transport reply.
	f.drop = true
	tick()
	clusterTask, err := authority.ClusterTask(ctx, cl.Task.ID)
	must(t, err)
	if clusterTask.Status != "waiting_input" {
		t.Fatalf("lost answer reply overwrote the node's settled status: %+v", clusterTask.Status)
	}
	first := lookupDecision(t, dsh, ctx, cl.Task.ID, o.ID)
	if first.Actor != "codex" || first.Origin != ports.OriginREST {
		t.Fatalf("cluster receipt attribution changed: %+v", first)
	}
	replayArgs := map[string]any{"task_id": cl.Task.ID, "question_id": question.ID, "answer": "proceed", "occurrence_id": o.ID, "request_id": "cross-agent"}
	requireReply(t, dsh.mcp(ctx, "ato_answer", replayArgs), "")
	tick()
	assertSameDecision(t, first, decisionFromMutation(t, dsh.mcp(ctx, "ato_answer", replayArgs)))
	conflict := map[string]any{"answer": "different", "occurrence_id": o.ID}
	requireReply(t, codex.rest(ctx, http.MethodPost, ap, "conflict", conflict), "")
	tick()
	requireReply(t, codex.rest(ctx, http.MethodPost, ap, "conflict", conflict), ports.ErrDecisionConflict)
	assertSameDecision(t, first, lookupDecision(t, dsh, ctx, cl.Task.ID, o.ID))
	// Switch the synthetic worker outcome. The public resume, scheduler, node
	// launch authorization, product witness and acceptance still use production.
	nodeRuntime := f.node.Runtime.(cluster.LocalNodeRuntime)
	nodeRuntime.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		run := f.claim(t, p.Task.ID, p.RunID)
		row, err := f.store.Task(ctx, p.Task.ID)
		must(t, err)
		must(t, os.WriteFile(filepath.Join(row.Worktree.Path, "deliverable"), []byte("synthetic content"), 0600))
		finishDecisionProduct(t, f, run)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	f.node.Runtime = nodeRuntime
	requireReply(t, codex.rest(ctx, http.MethodPost, path+"/resume", "second-run", nil), "")
	tick()
	product := acceptanceOccurrence(t, codex.rest(ctx, http.MethodGet, path, "", nil))
	requireReply(t, codex.rest(ctx, http.MethodPost, path+"/accept", "wrong-occurrence",
		map[string]any{"occurrence_id": o.ID, "evidence": "approved"}), ports.ErrProductChanged)
	args := map[string]any{"task_id": cl.Task.ID, "occurrence_id": product.ID, "request_id": "approve-product", "evidence": "approved"}
	requireReply(t, dsh.mcp(ctx, "ato_accept", args), "")
	tick()
	accepted := decisionFromMutation(t, dsh.mcp(ctx, "ato_accept", args))
	if accepted.Actor != "dsh" || accepted.Origin != ports.OriginMCP || accepted.Occurrence.ProductID != product.ProductID {
		t.Fatalf("cluster acceptance lost its binding or origin: %+v", accepted)
	}
	assertSameDecision(t, accepted, lookupDecision(t, codex, ctx, cl.Task.ID, product.ID))
	repeatApproval := map[string]any{"occurrence_id": product.ID, "evidence": "approved"}
	requireReply(t, codex.rest(ctx, http.MethodPost, path+"/accept", "same-approval", repeatApproval), "")
	tick()
	assertSameDecision(t, accepted, decisionFromMutation(t, codex.rest(ctx, http.MethodPost, path+"/accept", "same-approval", repeatApproval)))
	conflictingApproval := map[string]any{"occurrence_id": product.ID, "evidence": "different"}
	requireReply(t, codex.rest(ctx, http.MethodPost, path+"/accept", "different-approval", conflictingApproval), "")
	tick()
	requireReply(t, codex.rest(ctx, http.MethodPost, path+"/accept", "different-approval", conflictingApproval), ports.ErrDecisionConflict)
	if settled, err := authority.ReadSettledDecision(ctx, cl.Task.ID, nil, product.ID); err != nil || settled == nil || settled.ID != accepted.ID {
		t.Fatalf("PG did not retain the node's business result for disconnected reads: %+v %v", settled, err)
	}
	disconnected := service
	disconnected.NodesRPC = cluster.RPCClient{Cluster: b.Cluster}
	offlineGateway := *gw
	offlineGateway.Backend.Queries = disconnected
	offline := (&rest.Service{Gateway: &offlineGateway, Config: auth.Config{Principals: principals, AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20},
		Ops: catalog.ServerOperations(ports.ClusterAuthority, false), MCPPath: "/mcp"}).NewHandler()
	assertSameDecision(t, first, lookupDecision(t, decisionClient{t, offline, codex.token}, ctx, cl.Task.ID, o.ID))
	assertSameDecision(t, accepted, lookupDecision(t, decisionClient{t, offline, dsh.token}, ctx, cl.Task.ID, product.ID))
}

type decisionParentBackend struct{ ports.ChildBackend }

func (decisionParentBackend) QueryChild(_ context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	b := ports.RunBinding{Task: ex.Child.Task, RunID: *ex.Child.RunID}
	return ports.ChildReport{State: "verified", Run: &ports.RunRecord{Binding: b, State: ports.RunSettled},
		Product: &ports.Product{ID: ex.Child.Artifact.ProductID, Base: ex.Frozen.Base, Run: b}}, nil
}

func (decisionParentBackend) ExportChild(_ context.Context, ex ports.ChildExecution) (ports.DependencyProduct, error) {
	return *ex.Child.Artifact, nil
}

func testParentProductDecision(t *testing.T) {
	f := newLocal(t)
	p, initial := seedParentGraph(t, f, []string{"child"}, json.RawMessage(`[
		{"id":"child","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[{"id":"proof","kind":"manual","description":"Inspect the fixture"}]}}}
	]`))
	trust := host.LocalTrust{Parents: p, Rows: f.store, Repos: f.queries.Repos}
	f.app.Authorization, f.gw.Backend.Authorizer, f.queries.Auth = trust, trust, trust
	fallback := *f.app
	commands := &application.ParentCommands{Local: &fallback, Service: parent.Service{Authority: p, Auth: trust},
		Engine: &parent.Engine{Authority: p, LocalLeases: p, Backend: decisionParentBackend{}}}
	f.app.Parent, f.queries.Parent = commands, commands
	codex, dsh, _ := localDecisionClients(t, f)
	id := initial.Children[0].Task.ID
	statusPath := taskPath(initial.Task.ID)
	statusChildPath := statusPath + "?child_task_id=" + string(id)
	setProduct := func(generation ports.Generation, run ports.RunID, replaceInputs bool) {
		t.Helper()
		before, err := p.Parent(f.ctx, initial.Task.ID)
		must(t, err)
		cp := parentCheckpoint(t, before.Document)
		n := cp["nodes"].(map[string]any)["child"].(map[string]any)
		n["state"], n["generation"], n["run_id"] = "awaiting_acceptance", generation, run
		manifest := map[string]any{"base_commit": strings.Repeat("d", 40)}
		if replaceInputs {
			manifest["input_tree"] = strings.Repeat("a", 40)
		}
		n["manifest"] = manifest
		n["artifact"] = map[string]any{"task_id": id, "run_id": run, "generation": generation, "product_id": "product-" + strings.Repeat("a", 64),
			"commit": strings.Repeat("b", 40), "tree": strings.Repeat("c", 40)}
		next := before
		next.Document, err = contract.Encode(cp)
		must(t, err)
		must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: next}))
	}
	setProduct(1, runOne, false)
	first := acceptanceOccurrence(t, codex.rest(f.ctx, http.MethodGet, statusChildPath, "", nil))
	accept := func(c decisionClient, occurrence, key, note string) envelope.Result {
		return c.mcp(f.ctx, "ato_accept", map[string]any{"task_id": initial.Task.ID, "child_task_id": id,
			"occurrence_id": occurrence, "evidence": note, "request_id": key})
	}
	d := decisionFromMutation(t, accept(codex, first.ID, "first-generation", "reviewed"))
	assertSameDecision(t, d, lookupDecision(t, dsh, f.ctx, id, first.ID))
	requireReply(t, accept(dsh, first.ID, "first-conflict", "other"), ports.ErrDecisionConflict)
	assertSameDecision(t, d, decisionFromMutation(t, accept(dsh, first.ID, "first-same", "reviewed")))
	requireReply(t, codex.rest(f.ctx, http.MethodPost, statusPath+"/resume", "rebuild", map[string]any{"child_task_id": id}), "")
	setProduct(2, runTwo, true)
	second := acceptanceOccurrence(t, codex.rest(f.ctx, http.MethodGet, statusChildPath, "", nil))
	if first.ID == second.ID || first.ProductID != second.ProductID || first.InputSHA256 == second.InputSHA256 ||
		second.Generation == nil || *second.Generation != 2 {
		t.Fatalf("generation or inputs omitted from acceptance binding: %+v %+v", first, second)
	}
	// An accepted old window can only replay its own historical receipt.
	assertSameDecision(t, d, decisionFromMutation(t, accept(dsh, first.ID, "late-old-window", "reviewed")))
	requireReply(t, codex.rest(f.ctx, http.MethodGet, taskPath(id)+"/decisions/"+second.ID, "", nil), ports.ErrNotFound)
	next := decisionFromMutation(t, accept(dsh, second.ID, "second-generation", "reviewed"))
	if next.ID == d.ID || next.Actor != "dsh" || next.Occurrence.RunID == nil || *next.Occurrence.RunID != runTwo {
		t.Fatalf("new generation inherited a previous decision: %+v", next)
	}
}

func testNodeDecisionReceipt(t *testing.T) {
	f := newMaintenanceNode(t)
	f.app.Locks = platform.Locks{}
	a := &maintenanceNodeAuthority{task: f.task()}
	f.node.Authority = a
	b := f.node.Binding
	var epoch ports.Epoch
	apply := func(kind ports.CommandKind, actor ports.PrincipalID, body map[string]any) ports.LeaseCommand {
		t.Helper()
		epoch++
		id, err := contract.NewID("command")
		must(t, err)
		payload, err := contract.Encode(body)
		must(t, err)
		digest, err := contract.ClusterCommandDigest(taskOne, string(kind), a.task.Version, payload)
		must(t, err)
		a.command = ports.CommandRecord{ID: ports.CommandID(id), TaskID: taskOne, Kind: kind, Principal: actor,
			Version: a.task.Version, Payload: payload, Digest: digest, State: ports.CommandUnknown}
		return ports.LeaseCommand{Lease: ports.TaskLease{TaskID: taskOne, Owner: "fixture", Epoch: epoch},
			Command: a.command.ID, Node: b, Version: a.task.Version}
	}
	_, err := f.rpc.Apply(f.ctx, b, apply(ports.CommandSubmit, "codex", map[string]any{}))
	must(t, err)
	q, err := f.app.OpenTaskQuestion(f.ctx, taskOne, "", ports.AskRequest{Kind: "confirm", Question: "Proceed on the pinned node?"})
	must(t, err)
	answer := map[string]any{"question_id": q.ID, "answer": "yes", "occurrence_id": q.Occurrence.ID, "_decision_origin": ports.OriginMCP}
	first := apply(ports.CommandAnswer, "dsh", answer)
	f.app.Journal = interruptedDecisionJournal{Requests: f.journal, operation: ports.OpAnswer}
	_, err = f.rpc.Apply(f.ctx, b, first)
	requireCode(t, err, ports.ErrRequestUnresolved)
	f.app.Journal = f.journal
	recovered, err := f.rpc.Apply(f.ctx, b, first)
	must(t, err)
	d := decisionFromMutation(t, decode[envelope.Result](t, recovered.Result))
	requireAnswerWriter(t, decode[envelope.Result](t, recovered.Result), true)
	if d.Actor != "dsh" || d.Origin != ports.OriginMCP {
		t.Fatalf("reconciliation lost the original business actor: %+v", d)
	}
	answer["_decision_origin"] = ports.OriginREST
	replayed, err := f.rpc.Apply(f.ctx, b, apply(ports.CommandAnswer, "codex", answer))
	must(t, err)
	assertSameDecision(t, d, decisionFromMutation(t, decode[envelope.Result](t, replayed.Result)))
	requireAnswerWriter(t, decode[envelope.Result](t, replayed.Result), false)
	answer["answer"] = "no"
	conflicting, err := f.rpc.Apply(f.ctx, b, apply(ports.CommandAnswer, "codex", answer))
	must(t, err)
	requireReply(t, decode[envelope.Result](t, conflicting.Result), ports.ErrDecisionConflict)

	nodeRuntime := f.node.Runtime.(cluster.LocalNodeRuntime)
	nodeRuntime.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		finishDecisionProduct(t, f, f.claim(t, p.Task.ID, p.RunID))
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	f.node.Runtime = nodeRuntime
	a.task.Version++
	_, err = f.rpc.Apply(f.ctx, b, apply(ports.CommandResume, "codex", map[string]any{}))
	must(t, err)
	status, err := nodeRuntime.InspectStandalone(f.ctx, a.task)
	must(t, err)
	product := acceptanceOccurrence(t, envelope.OKBytes(status.Document))
	ac := map[string]any{"occurrence_id": "occurrence-" + strings.Repeat("f", 64), "product_id": product.ProductID,
		"evidence": "approved", "_decision_origin": ports.OriginREST}
	stale, err := f.rpc.Apply(f.ctx, b, apply(ports.CommandAccept, "codex", ac))
	must(t, err)
	requireReply(t, decode[envelope.Result](t, stale.Result), ports.ErrProductChanged)
	// An ordinary standalone accept has no occurrence ID on the wire. The
	// node must reconcile the committed effect without reapplying the command.
	plain := apply(ports.CommandAccept, "codex", map[string]any{"evidence": "approved", "_decision_origin": ports.OriginREST})
	f.app.Journal = interruptedDecisionJournal{Requests: f.journal, operation: ports.OpAccept}
	_, err = f.rpc.Apply(f.ctx, b, plain)
	requireCode(t, err, ports.ErrRequestUnresolved)
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	if row.Acceptance == nil {
		t.Fatal("acceptance did not commit before request journal interruption")
	}
	f.app.Journal = f.journal
	fixtureSQL(t, f.localFixture, `UPDATE tasks SET acceptance_json=json_set(acceptance_json,'$.attachment_sha256',?) WHERE id=?`,
		contract.SHA256([]byte("different evidence")), taskOne)
	_, err = f.rpc.Apply(f.ctx, b, plain)
	requireCode(t, err, ports.ErrRequestUnresolved)
	fixtureSQL(t, f.localFixture, `UPDATE tasks SET acceptance_json=? WHERE id=?`, string(row.Acceptance.Detail), taskOne)
	recoveredPlain, err := f.rpc.Apply(f.ctx, b, plain)
	must(t, err)
	plainApproval := decisionFromMutation(t, decode[envelope.Result](t, recoveredPlain.Result))
	if plainApproval.Occurrence.ProductID != product.ProductID || plainApproval.Actor != "codex" {
		t.Fatalf("recovered a different standalone acceptance: %+v", plainApproval)
	}

	ac["occurrence_id"] = product.ID
	accept := apply(ports.CommandAccept, "codex", ac)
	f.app.Journal = interruptedDecisionJournal{Requests: f.journal, operation: ports.OpAccept}
	_, err = f.rpc.Apply(f.ctx, b, accept)
	requireCode(t, err, ports.ErrRequestUnresolved)
	f.app.Journal = f.journal
	saved, err := f.rpc.Apply(f.ctx, b, accept)
	must(t, err)
	approval := decisionFromMutation(t, decode[envelope.Result](t, saved.Result))
	if approval.Occurrence.ProductID != product.ProductID || approval.Actor != "codex" {
		t.Fatalf("node applied a different acceptance occurrence: %+v", approval)
	}
}

type interruptedDecisionJournal struct {
	*sqlite.Requests
	operation ports.Operation
}

func (j interruptedDecisionJournal) FinishRequest(ctx context.Context, intent ports.RequestIntent, result ports.JSONDocument) (ports.RequestRecord, error) {
	if intent.Operation == j.operation {
		return ports.RequestRecord{}, contract.Error(ports.ErrRequestUnresolved, intent.TaskID)
	}
	return j.Requests.FinishRequest(ctx, intent, result)
}
