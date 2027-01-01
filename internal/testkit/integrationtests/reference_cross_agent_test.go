package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestReferenceCrossAgent(t *testing.T) {
	t.Run("local_readback_and_retained_run", testReferenceLocal)
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("two_nodes_partition_and_human_decision", testReferenceCluster)
	}
}

func referenceQuestion(t *testing.T, page ports.ActionItemsPage, id ports.TaskID) ports.ActionItem {
	t.Helper()
	for _, item := range page.Items {
		if item.TaskID == id && item.Type == ports.ActionQuestion && item.Occurrence != nil {
			return item
		}
	}
	t.Fatalf("missing bound question for %s: %+v", id, page)
	return ports.ActionItem{}
}

func referenceEnvironment(t *testing.T, ctx context.Context, c decisionClient, ref ports.RunEnvironmentRef) ports.RunEnvironmentEvidence {
	t.Helper()
	reply := c.mcp(ctx, "ato_evidence", map[string]any{"task_id": ref.TaskID, "run_id": ref.RunID,
		"section": ref.Section, "source_instance": ref.SourceInstance})
	requireReply(t, reply, "")
	row := decode[struct {
		Environment ports.RunEnvironmentEvidence `json:"execution_environment"`
	}](t, reply.Data).Environment
	if row.RunID != ref.RunID || row.SamplingStatus != "sampled" || len(row.Attempts) != 1 ||
		row.Attempts[0].Witness == nil || row.Attempts[0].Witness.Source != "dsh_session_under_wrapper" ||
		row.Attempts[0].Launch.Platform != "linux" || row.Cleanup != "released" {
		t.Fatalf("wrong run environment for %+v: %+v", ref, row)
	}
	return row
}

func referenceTimeline(t *testing.T, ctx context.Context, c decisionClient, id ports.TaskID, run ports.RunID) ports.TimelinePage {
	t.Helper()
	first := c.rest(ctx, http.MethodGet, taskPath(id)+"/trace?trace_version=1&run_id="+string(run)+"&limit=1", "", nil)
	requireReply(t, first, "")
	page := decode[ports.TimelinePage](t, first.Data)
	if page.RunID == nil || *page.RunID != run || page.TaskID != id || page.Environment == nil ||
		page.Environment.RunID != run || page.Environment.TaskID != id || page.Environment.SourceInstance != page.SourceInstance ||
		page.Environment.Section != ports.EvidenceExecution || page.NextCursor == nil {
		t.Fatalf("trace omitted the exact environment or continuation: %s", first.Data)
	}
	return page
}

func referenceContinue(t *testing.T, ctx context.Context, c decisionClient, first ports.TimelinePage) {
	t.Helper()
	reply := c.mcp(ctx, "ato_trace", map[string]any{"task_id": first.TaskID, "page_cursor": *first.NextCursor})
	requireReply(t, reply, "")
	next := decode[ports.TimelinePage](t, reply.Data)
	if next.Gap != nil || next.Environment == nil || *next.Environment != *first.Environment || len(next.Events) == 0 ||
		next.Events[0].ID <= first.Events[0].ID || next.HighWatermark != first.HighWatermark {
		t.Fatalf("trace did not continue on the same source window: %s", reply.Data)
	}
}

func testReferenceLocal(t *testing.T) {
	f := newLocal(t)
	prepared := seedEnvironmentRun(t, f, ports.ProviderDSH, nil)
	executeEnvironmentRun(t, f, prepared, fixtureDSHAdapter(t, f, "bubblewrap-apparmor"))
	codex, dsh, reader := localDecisionClients(t, f)
	question, err := f.app.OpenTaskQuestion(f.ctx, taskOne, "", ports.AskRequest{Kind: "confirm", Question: "Synthetic operator decision"})
	must(t, err)
	page := actionItemsPage(t, actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate"))
	item := referenceQuestion(t, page, taskOne)
	if item.ID != string(question.ID) || item.Occurrence.ID != question.Occurrence.ID {
		t.Fatalf("aggregate changed the authority's occurrence: %+v", item)
	}
	args := map[string]any{"task_id": item.TaskID, "question_id": item.ID, "occurrence_id": item.Occurrence.ID,
		"request_id": "operator-answer", "answer": "proceed"}
	requireReply(t, reader.rest(f.ctx, http.MethodPost, taskPath(item.TaskID)+"/questions/"+item.ID+"/answer",
		"reader-denied", map[string]any{"answer": "proceed", "occurrence_id": item.Occurrence.ID}), ports.ErrForbidden)
	receipt := decisionFromMutation(t, codex.mcp(f.ctx, "ato_answer", args))
	assertSameDecision(t, receipt, lookupDecision(t, dsh, f.ctx, item.TaskID, item.Occurrence.ID))
	if refreshed := actionItemsPage(t, dsh.mcp(f.ctx, "ato_action_items", nil)); refreshed.Count != 0 {
		t.Fatalf("recorded decision still appears in pending items: %+v", refreshed)
	}
	trace := referenceTimeline(t, f.ctx, dsh, taskOne, runOne)
	referenceContinue(t, f.ctx, dsh, trace)
	before := referenceEnvironment(t, f.ctx, dsh, *trace.Environment)
	cli := actionItemsCLI(t, f.ctx, f.gw, "project", "evidence", string(taskOne), "--section", "execution",
		"--run-id", string(runOne), "--source-instance", string(trace.Environment.SourceInstance))
	requireReply(t, cli, "")
	cliEnvironment := decode[struct {
		Environment ports.RunEnvironmentEvidence `json:"execution_environment"`
	}](t, cli.Data).Environment
	if jsonText(t, cliEnvironment) != jsonText(t, before) {
		t.Fatalf("CLI reference resolved a different environment: %s", cli.Data)
	}
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	newRun := prepared
	newRun.RunID, newRun.Kind, newRun.ExpectedRowRevision = runTwo, ports.RunResume, row.Revision
	_, err = f.store.PrepareRun(f.ctx, newRun)
	must(t, err)
	after := referenceEnvironment(t, f.ctx, dsh, *trace.Environment)
	if jsonText(t, before) != jsonText(t, after) {
		t.Fatalf("historical run borrowed evidence from the new active run: %+v", after)
	}
	requireReply(t, dsh.rest(f.ctx, http.MethodGet, taskPath(taskOne)+"/evidence?section=execution&run_id="+string(runOne)+
		"&source_instance="+strings.Repeat("0", 64), "", nil), ports.ErrBindingChanged)
	f.seed(t, taskTwo, "", f.repo)
	requireReply(t, dsh.rest(f.ctx, http.MethodGet, taskPath(taskTwo)+"/evidence?section=execution&run_id="+string(runOne), "", nil),
		ports.ErrNotFound)
}

func testReferenceCluster(t *testing.T) {
	edge, peer := newMaintenanceNodeAt(t, "east"), newMaintenanceNodeAt(t, "west")
	b, other := edge.node.Binding, peer.node.Binding
	tokens := map[ports.NodeID]string{b.Node: fixtureNodeToken, other.Node: fixtureNodeToken + "-west"}
	addresses := map[ports.NodeID]string{b.Node: "https://east.invalid", other.Node: "https://west.invalid"}
	repos := map[ports.NodeBinding][]ports.Repository{b: {edge.repo}, other: {peer.repo}}
	fixture := newActionItemsAuthority(t, b.Cluster, addresses, tokens, repos, "codex")
	ctx := fixture.ctx
	authority := fixture.authority.(*postgres.Store)
	nodes := map[ports.NodeID]http.Handler{}
	for _, f := range []*maintenanceFixture{edge, peer} {
		node := f.node.Binding
		now := time.Now().UTC()
		obs := ports.NodeObservation{Binding: node, Capacity: 4, Repositories: []ports.RepoAlias{f.repo.Alias},
			Ready: true, Current: true, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &node,
				Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
		must(t, authority.BindNodeHeartbeat(ctx, obs, []ports.Repository{f.repo}, contract.SHA256([]byte(tokens[node.Node]))))
		f.node.Authority = authority
		f.node.Observation = func(context.Context) (ports.NodeObservation, error) { return obs, nil }
		f.app.Locks = platform.Locks{}
		nodes[node.Node] = cluster.RPCHandler{Node: f.node, ControllerToken: tokens[node.Node],
			AllowedHosts: map[string]bool{string(node.Node) + ".invalid": true}}
	}
	var disconnected, dropBeforeApply bool
	rpc := cluster.RPCClient{Cluster: b.Cluster, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{
		b.Node: {URL: addresses[b.Node], Token: tokens[b.Node]}, other.Node: {URL: addresses[other.Node], Token: tokens[other.Node]},
	}, HTTP: fixtureNodeTransport(t, nodes, func(node ports.NodeID, op string) error {
		if node != b.Node {
			return nil
		}
		if dropBeforeApply && op == "apply" {
			dropBeforeApply, disconnected = false, true
		}
		if disconnected {
			return errors.New("synthetic partition")
		}
		return nil
	})}
	grants, principals := referencePrincipals(b, other, edge.repo.Alias)
	service, scheduler, err := cluster.NewController(authority, authority, authority, rpc, grants, "reference-controller", time.Minute, 5*time.Second)
	must(t, err)
	gw := &gateway.Gateway{Backend: gateway.Backend{Commands: service, Queries: service, Authorizer: service.Auth, Projector: presentation.New()}}
	handler := (&rest.Service{Gateway: gw, MCPPath: "/mcp", Ops: catalog.ServerOperations(ports.ClusterAuthority, false),
		Config: auth.Config{Principals: principals, AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20}}).NewHandler()
	client := func(name ports.PrincipalID) decisionClient { return decisionClient{t, handler, principals[name].Token} }
	codex, dsh, reader, outside := client("codex"), client("dsh"), client("reader"), client("outside")
	tick := func() {
		t.Helper()
		did, err := scheduler.Tick(ctx)
		must(t, err)
		if !did {
			t.Fatal("scheduler did not claim a fixture task")
		}
	}
	prepareReferenceLinuxWorker(t, edge)
	cl := edge.task()
	_, err = authority.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Task: cl.Task, Frozen: &cl,
		Request: ports.RequestIntent{Operation: ports.OpSubmit, Key: "reference-run", Digest: contract.SHA256([]byte("reference-run")),
			Caller: auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority)}})
	must(t, err)
	tick()
	view := taskPath(cl.Task.ID)
	q := map[string]any{"kind": "confirm", "question": "Continue on the Linux fixture?"}
	requireReply(t, codex.rest(ctx, http.MethodPost, view+"/ask", "reference-question", q), "")
	tick()
	page := func(c decisionClient) ports.ActionItemsPage {
		return actionItemsPage(t, c.rest(ctx, http.MethodGet, "/api/v1/action-items", "", nil))
	}
	item := referenceQuestion(t, page(codex), cl.Task.ID)
	if item.Freshness != "current" || item.Source != string(b.Node) || item.RunID == nil ||
		item.Occurrence.ID != inboxOccurrence(t, dsh.mcp(ctx, "ato_inbox", map[string]any{"task_id": item.TaskID})).ID {
		t.Fatalf("controller did not read the node's current question: %+v", item)
	}
	trace := referenceTimeline(t, ctx, codex, item.TaskID, *item.RunID)
	requireReply(t, outside.rest(ctx, http.MethodGet, view+"/evidence?section=execution&run_id="+string(*item.RunID), "", nil), ports.ErrNotFound)
	if outsidePage := page(outside); outsidePage.Count != 0 || len(outsidePage.MissingSources) != 0 {
		t.Fatalf("node-scoped grants exposed the Linux source: %+v", outsidePage)
	}
	disconnected = true
	last := referenceQuestion(t, page(codex), item.TaskID)
	if last.Freshness != "last_known" || last.Occurrence.ID != item.Occurrence.ID ||
		last.ObservedAt == nil || item.ObservedAt == nil || !last.ObservedAt.Equal(*item.ObservedAt) {
		t.Fatalf("partition changed the retained occurrence: %+v", last)
	}
	offline := codex.mcp(ctx, "ato_trace", map[string]any{"task_id": item.TaskID, "page_cursor": *trace.NextCursor})
	requireReply(t, offline, "")
	if gap := decode[ports.TimelinePage](t, offline.Data).Gap; gap == nil || gap.Reason != "source_unavailable" {
		t.Fatalf("partition fabricated timeline continuity: %s", offline.Data)
	}
	disconnected = false
	if restored := referenceQuestion(t, page(codex), item.TaskID); restored.Freshness != "current" || restored.Occurrence.ID != item.Occurrence.ID {
		t.Fatalf("reconnect did not restore the same current occurrence: %+v", restored)
	}
	referenceContinue(t, ctx, codex, trace)
	ap := view + "/questions/" + item.ID + "/answer"
	dp := view + "/decisions/" + item.Occurrence.ID
	decision := map[string]any{"answer": "proceed", "occurrence_id": item.Occurrence.ID}
	requireReply(t, reader.rest(ctx, http.MethodPost, ap, "reader-denied", decision), ports.ErrForbidden)
	requireReply(t, outside.rest(ctx, http.MethodGet, dp, "", nil), ports.ErrNotFound)
	requireReply(t, codex.rest(ctx, http.MethodPost, ap, "unresolved", decision), "")
	dropBeforeApply = true
	tick()
	unknown := page(codex)
	if !slices.ContainsFunc(unknown.Items, func(row ports.ActionItem) bool {
		return row.TaskID == item.TaskID && row.Type == ports.ActionReconciliation
	}) || referenceQuestion(t, unknown, item.TaskID).Occurrence.ID != item.Occurrence.ID {
		t.Fatalf("ambiguous transport dropped the pending decision or its fence: %+v", unknown)
	}
	requireReply(t, dsh.rest(ctx, http.MethodGet, dp, "", nil), ports.ErrNodeUnavailable)
	disconnected = false
	tick() // A new lease and the node journal prove the first attempt was unissued.
	requireReply(t, dsh.rest(ctx, http.MethodGet, dp, "", nil), ports.ErrNotFound)
	requireReply(t, codex.rest(ctx, http.MethodPost, ap, "codex-decision", decision), "")
	tick()
	receipt := decisionFromMutation(t, codex.rest(ctx, http.MethodPost, ap, "codex-decision", decision))
	assertSameDecision(t, receipt, lookupDecision(t, dsh, ctx, item.TaskID, item.Occurrence.ID))
	if receipt.Actor != "codex" || receipt.Origin != ports.OriginREST || page(dsh).Count != 0 {
		t.Fatalf("reply did not settle through the original authority: %+v", receipt)
	}
	referenceEnvironment(t, ctx, dsh, *trace.Environment)
	testReferenceMemberGeneration(t, ctx, authority, codex, edge.repo, peer.repo)
}

func fixtureNodeTransport(t *testing.T, nodes map[ports.NodeID]http.Handler, before func(ports.NodeID, string) error) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		node := ports.NodeID(strings.TrimSuffix(r.URL.Hostname(), ".invalid"))
		h := nodes[node]
		if h == nil {
			return nil, errors.New("unknown fixture node")
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		var wire struct{ Operation string }
		if err := json.Unmarshal(raw, &wire); err != nil {
			return nil, err
		}
		if err := before(node, wire.Operation); err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Result(), nil
	})}
}

func referencePrincipals(edge, peer ports.NodeBinding, repo ports.RepoAlias) (map[ports.PrincipalID]cluster.PrincipalGrant, map[ports.PrincipalID]auth.Principal) {
	grants := map[ports.PrincipalID]cluster.PrincipalGrant{}
	principals := map[ports.PrincipalID]auth.Principal{}
	for _, name := range []ports.PrincipalID{"codex", "dsh", "reader", "outside"} {
		scopes := map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: name != "reader",
			ports.ScopeControl: name == "codex"}
		repos := map[ports.NodeID]map[ports.RepoAlias]bool{peer.Node: {repo: true}}
		if name != "outside" {
			repos[edge.Node] = map[ports.RepoAlias]bool{repo: true}
		}
		p := auth.Principal{Name: name, Token: "synthetic-" + string(name), Scopes: scopes, Authority: ports.ClusterAuthority}
		if name == "dsh" {
			p.DSHSession = decisionDSHSession
		}
		grants[name], principals[name] = cluster.PrincipalGrant{Scopes: scopes, Repositories: repos}, p
	}
	return grants, principals
}

func prepareReferenceLinuxWorker(t *testing.T, f *maintenanceFixture) {
	t.Helper()
	raw := json.RawMessage(jsonText(t, map[string]any{
		"schema_version": 1, "repo": f.repo.Alias, "base_ref": f.spec.Base,
		"worker_contract": map[string]any{"objective": "Fixture", "scope": "temporary fixture", "authorization": "synthetic",
			"agent": map[string]any{"kind": "dsh"}, "sandbox": "workspace-write", "acceptance": []any{
				map[string]any{"id": "inspect", "kind": "manual", "description": "Inspect synthetic evidence", "checks": nil},
			}},
	}))
	codec := contract.Codec{Exec: platform.Executor{}}
	frozen, err := codec.NormalizeTask(f.ctx, ports.SpecNormalization{
		Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw}, Repository: f.repo,
	})
	must(t, err)
	f.spec = frozen
	adapter := fixtureDSHAdapter(t, f.localFixture, "bubblewrap-apparmor")
	nodeRuntime := f.node.Runtime.(cluster.LocalNodeRuntime)
	nodeRuntime.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		executeEnvironmentRun(t, f.localFixture, p, adapter)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	f.node.Runtime = nodeRuntime
}

func testReferenceMemberGeneration(t *testing.T, ctx context.Context, authority *postgres.Store,
	codex decisionClient, east, west ports.Repository) {
	t.Helper()
	initial, err := authority.CreateParent(ctx, actionParentAdmission(t, east, west))
	must(t, err)
	id := initial.Children[0].Task.ID
	lease, err := authority.ClaimParent(ctx, "reference-parent", nil, time.Minute)
	must(t, err)
	if lease == nil || lease.TaskID != initial.Task.ID {
		t.Fatal("fixture parent lease unavailable")
	}
	defer func() { must(t, authority.ReleaseParent(ctx, *lease)) }()
	setProduct := func(generation ports.Generation, run ports.RunID) {
		t.Helper()
		before, err := authority.Parent(ctx, initial.Task.ID)
		must(t, err)
		cp := parentCheckpoint(t, before.Document)
		member := cp["nodes"].(map[string]any)["child"].(map[string]any)
		member["state"], member["generation"], member["run_id"] = "awaiting_acceptance", generation, run
		member["manifest"] = map[string]any{"base_commit": strings.Repeat("d", 40)}
		member["artifact"] = map[string]any{"task_id": id, "run_id": run, "generation": generation,
			"product_id": "product-" + strings.Repeat("a", 64), "commit": strings.Repeat("b", 40), "tree": strings.Repeat("c", 40)}
		next := before
		next.Document, err = contract.Encode(cp)
		must(t, err)
		must(t, authority.SaveTransition(ctx, ports.ParentTransition{Before: before, After: next, Lease: lease}))
	}
	read := func() ports.DecisionOccurrence {
		t.Helper()
		p := actionItemsPage(t, codex.rest(ctx, http.MethodGet, "/api/v1/action-items?parent_task_id="+string(initial.Task.ID), "", nil))
		if p.Count != 1 || p.Items[0].TaskID != id || p.Items[0].Occurrence == nil {
			t.Fatalf("pending member acceptance has no bound occurrence: %+v", p)
		}
		return *p.Items[0].Occurrence
	}
	setProduct(1, runOne)
	old := read()
	setProduct(2, runTwo)
	current := read()
	if old.ID == current.ID || current.Generation == nil || *current.Generation != 2 {
		t.Fatalf("acceptance occurrence survived a generation replacement: %+v %+v", old, current)
	}
	requireReply(t, codex.rest(ctx, http.MethodPost, taskPath(initial.Task.ID)+"/accept", "old-operator-card",
		map[string]any{"child_task_id": id, "occurrence_id": old.ID, "evidence": "stale card"}), ports.ErrProductChanged)
	if after := read(); after.ID != current.ID {
		t.Fatalf("stale acceptance changed the current card: %+v", after)
	}
}
