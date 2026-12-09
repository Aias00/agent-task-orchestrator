package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestActionItems(t *testing.T) {
	t.Run("local_cli_rest_mcp_and_legacy_inbox", testLocalActionItems)
	t.Run("cluster_permissions_paging_and_partition", func(t *testing.T) { testClusterActionItems(t, false) })
}

func TestPostgresActionItems(t *testing.T) {
	testClusterActionItems(t, true)
}

func actionItemsPage(t *testing.T, r envelope.Result) ports.ActionItemsPage {
	t.Helper()
	requireReply(t, r, "")
	for _, secret := range []string{"fixture-private-text", "fixture-private-token", "fixture-private-path"} {
		if bytes.Contains(r.Data, []byte(secret)) {
			t.Fatalf("private payload in action items: %s", r.Data)
		}
	}
	p := decode[ports.ActionItemsPage](t, r.Data)
	if p.Items == nil || p.MissingSources == nil {
		t.Fatalf("missing arrays in action items: %s", r.Data)
	}
	for _, row := range p.Items {
		if !slices.Equal(row.AllowedActions, []string{"inspect"}) {
			t.Fatalf("aggregate exposed write actions: %+v", row)
		}
	}
	return p
}

func actionItemsCLI(t *testing.T, ctx context.Context, gw *gateway.Gateway, args ...string) envelope.Result {
	t.Helper()
	var out, stderr bytes.Buffer
	code := cli.Run(ctx, cli.Options{Gateway: gw, Out: &out, Err: &stderr}, args)
	r := decode[envelope.Result](t, out.Bytes())
	if (code == 0) != r.OK {
		t.Fatalf("CLI exit %d: %s (%s)", code, &out, &stderr)
	}
	return r
}

func actionItemsREST(t *testing.T, ctx context.Context, h http.Handler, token, query string) envelope.Result {
	t.Helper()
	r := request(ctx, "GET", "/api/v1/action-items"+query, "", "")
	r.Header.Set("Authorization", "Bearer "+token)
	return replyFrom(t, h, r)
}

func actionItemsMCP(t *testing.T, ctx context.Context, h http.Handler, token string, args map[string]any) (envelope.Result, bool) {
	t.Helper()
	call := jsonText(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "ato_action_items", "arguments": args}})
	r := request(ctx, "POST", "/mcp", call, "")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2025-06-18")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("MCP returned %d: %s", w.Code, w.Body)
	}
	response := decode[struct {
		Error  json.RawMessage
		Result struct {
			StructuredContent envelope.Result
			IsError           bool
			Content           []struct{ Text string }
		}
	}](t, w.Body.Bytes())
	if len(response.Error) != 0 {
		t.Fatalf("MCP call failed: %s", response.Error)
	}
	if response.Result.IsError && len(response.Result.Content) == 1 {
		return decode[envelope.Result](t, []byte(response.Result.Content[0].Text)), true
	}
	return response.Result.StructuredContent, response.Result.IsError
}

func testLocalActionItems(t *testing.T) {
	f := newLocal(t)
	f.queries.Layout.TasksDB = f.path
	other := ports.Repository{Alias: "hidden", Root: filepath.Join(f.root, "hidden"), Key: ports.RepoKey(filepath.Join(f.root, "hidden", ".git"))}
	f.queries.Repos[other.Alias] = other
	f.seed(t, taskOne, runOne, f.repo)
	f.seed(t, taskTwo, "", other)
	q, err := f.store.OpenQuestion(f.ctx, ports.Question{
		TaskID: taskOne, Kind: "question", Text: "fixture-private-text", Reason: "fixture",
	}, nil)
	must(t, err)
	_, err = f.store.OpenQuestion(f.ctx, ports.Question{TaskID: taskTwo, Kind: "question", Text: "other repo"}, nil)
	must(t, err)

	cliPage := actionItemsPage(t, actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate", "--limit", "1"))
	if cliPage.Count != 2 || len(cliPage.Items) != 1 || !cliPage.HasMore || cliPage.NextCursor == nil {
		t.Fatalf("local operator page: %+v", cliPage)
	}
	last := actionItemsPage(t, actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate", "--cursor", *cliPage.NextCursor))
	if last.Count != 2 || len(last.Items) != 1 || last.Items[0].TaskID != taskTwo || last.NextCursor != nil {
		t.Fatalf("local continuation: %+v", last)
	}
	p := f.cfg.Principals["fixture"]
	p.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	f.cfg.Principals["fixture"] = p
	h := f.handler()
	httpPage := actionItemsPage(t, actionItemsREST(t, f.ctx, h, p.Token, ""))
	if httpPage.Count != 1 || len(httpPage.Items) != 1 {
		t.Fatalf("local repo ACL page: %+v", httpPage)
	}
	got := httpPage.Items[0]
	if got.ID != string(q.ID) || got.TaskID != taskOne || got.RunID == nil || *got.RunID != runOne ||
		got.Source != "local" || got.ObservedAt == nil || got.SourceSeq == nil || got.Freshness != "current" {
		t.Fatalf("unbound local question: %+v", got)
	}
	mcp, isError := actionItemsMCP(t, f.ctx, h, p.Token, map[string]any{"repo": "demo", "limit": 1})
	if isError || actionItemsPage(t, mcp).Count != 1 {
		t.Fatalf("local MCP: %+v", mcp)
	}
	requireReply(t, actionItemsREST(t, f.ctx, h, p.Token, "?cursor="+*cliPage.NextCursor), ports.ErrStaleRequest)
	requireReply(t, actionItemsREST(t, f.ctx, h, p.Token, "?task_id="+string(taskOne)), ports.ErrUsage)
	requireReply(t, actionItemsREST(t, f.ctx, h, p.Token, "?limit=0"), ports.ErrUsage)
	requireReply(t, actionItemsREST(t, f.ctx, h, p.Token, "?node=east"), ports.ErrUsage)
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", "/api/v1/tasks/inbox", "", "")), ports.ErrInvalidID)
	legacy := replyFrom(t, h, request(f.ctx, "GET", "/api/v1/tasks/"+string(taskOne)+"/inbox", "", ""))
	requireReply(t, legacy, "")
	if !bytes.Contains(legacy.Data, []byte("fixture-private-text")) || !bytes.Contains(legacy.Data, []byte(`"requests"`)) {
		t.Fatalf("legacy task inbox changed: %s", legacy.Data)
	}
	p.Repos = map[ports.RepoAlias]bool{}
	f.cfg.Principals[p.Name] = p
	if empty := actionItemsPage(t, actionItemsREST(t, f.ctx, f.handler(), p.Token, "")); empty.Count != 0 || len(empty.MissingSources) != 0 {
		t.Fatalf("local revocation: %+v", empty)
	}
	f.app.NodeStore = true
	requireReply(t, actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate"), ports.ErrForbidden)
	f.app.NodeStore = false
	open := "open"
	qs, err := f.store.Questions(f.ctx, nil, &open)
	must(t, err)
	if len(qs) != 2 || f.process.groupCalls != 0 {
		t.Fatalf("read altered local history: %v", qs)
	}

	// A standalone product can be completed before its manual criteria have
	// been accepted. Seed that historical storage shape and a different run's receipt.
	id := ports.TaskID("task-00000000000000000000000000000003")
	row := f.seed(t, id, runTwo, f.repo)
	db, err := sql.Open("sqlite", f.path)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	product := "product-" + strings.Repeat("a", 64)
	sha := strings.Repeat("b", 64)
	spec := json.RawMessage(`{"schema_version":1,"worker_contract":{"acceptance":[{"id":"operator","kind":"manual","description":"inspect"}]}}`)
	approval := func(run ports.RunID) string {
		return jsonText(t, map[string]any{"disposition": "accepted", "product_id": product, "base_commit": row.Spec.Base, "run_id": run})
	}
	prod := jsonText(t, map[string]any{"product_id": product, "base": row.Spec.Base, "run_id": runTwo,
		"task_input": map[string]any{"revision": 1, "sha256": sha}})
	_, err = db.ExecContext(f.ctx, `UPDATE tasks SET status='completed',product_json=?,spec_json=?,spec_sha256=?,acceptance_json=? WHERE id=?`,
		prod, string(spec), contract.SHA256(spec), approval(runOne), id)
	must(t, err)
	completed := actionItemsPage(t, actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate", "--repo", "demo"))
	if completed.Count != 2 || completed.Items[1].Type != ports.ActionAcceptance || completed.Items[1].ID != product ||
		completed.Items[1].RunID == nil || *completed.Items[1].RunID != runTwo ||
		completed.Items[1].InputSHA == nil || string(*completed.Items[1].InputSHA) != sha {
		t.Fatalf("manual acceptance lost its active binding: %+v", completed)
	}
	_, err = db.ExecContext(f.ctx, `UPDATE tasks SET acceptance_json=? WHERE id=?`, approval(runTwo), id)
	must(t, err)
	if accepted := actionItemsPage(t, actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate", "--repo", "demo")); accepted.Count != 1 {
		t.Fatalf("recorded acceptance reappeared as a to-do: %+v", accepted)
	}
	_, err = db.ExecContext(f.ctx, `UPDATE tasks SET status='blocked',reason='INPUT_DELIVERY_UNKNOWN' WHERE id=?`, id)
	must(t, err)
	reconcile := actionItemsPage(t, actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate", "--repo", "demo"))
	if reconcile.Count != 2 || reconcile.Items[1].Type != ports.ActionReconciliation ||
		reconcile.Items[1].RunID == nil || *reconcile.Items[1].RunID != runTwo {
		t.Fatalf("local reconciliation lost its run: %+v", reconcile)
	}
}

func testClusterActionItems(t *testing.T, postgresFixture bool) {
	nodeLocal := newLocal(t)
	nodeLocal.queries.Layout = host.LayoutFromEnv()
	const clusterID ports.ClusterID = "fixture"
	const east, west ports.NodeID = "east", "west"
	eastBinding := ports.NodeBinding{Cluster: clusterID, Node: east, Instance: "instance-east"}
	westBinding := ports.NodeBinding{Cluster: clusterID, Node: west, Instance: "instance-west"}
	demo := func(n ports.NodeID) ports.Repository {
		path := filepath.Join(nodeLocal.root, "fixture-private-path", string(n))
		return ports.Repository{Alias: "demo", Root: path, Key: ports.RepoKey(filepath.Join(path, ".git"))}
	}
	hidden := demo(east)
	hidden.Alias, hidden.Root, hidden.Key = "hidden", hidden.Root+"-other", hidden.Key+"-other"

	const westToken = "synthetic-west-node-token-0123456789"
	address := map[ports.NodeID]string{east: "https://east.invalid", west: "https://west.invalid"}
	tokens := map[ports.NodeID]string{east: fixtureNodeToken, west: westToken}
	repos := map[ports.NodeBinding][]ports.Repository{eastBinding: {demo(east), hidden}, westBinding: {demo(west)}}
	fixture := newActionItemsAuthority(t, postgresFixture, clusterID, address, tokens, repos)
	ctx := fixture.ctx

	var eastCalls, westCalls atomic.Int32
	var disconnected atomic.Bool
	nodeHandler := func(b ports.NodeBinding, calls *atomic.Int32) cluster.RPCHandler {
		return cluster.RPCHandler{ControllerToken: tokens[b.Node], AllowedHosts: map[string]bool{string(b.Node) + ".invalid": true},
			Node: &cluster.Node{Binding: b, Observation: func(context.Context) (ports.NodeObservation, error) {
				calls.Add(1)
				return ports.NodeObservation{Binding: b, Current: true, Ready: true}, nil
			}}}
	}
	eastHandler := nodeHandler(eastBinding, &eastCalls)
	westHandler := nodeHandler(westBinding, &westCalls)
	rpc := cluster.RPCClient{Cluster: clusterID, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{
		east: {URL: address[east], Token: tokens[east]}, west: {URL: address[west], Token: tokens[west]},
	}, HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		var wire struct{ Operation string }
		if err := json.Unmarshal(body, &wire); err != nil || wire.Operation != "health" {
			t.Errorf("aggregate sent a non-health request: %s", body)
			return nil, errors.New("unexpected RPC")
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		w := httptest.NewRecorder()
		switch r.URL.Host {
		case "east.invalid":
			eastHandler.ServeHTTP(w, r)
		case "west.invalid":
			if disconnected.Load() {
				return nil, errors.New("synthetic disconnected node")
			}
			westHandler.ServeHTTP(w, r)
		default:
			return nil, errors.New("unexpected synthetic node")
		}
		return w.Result(), nil
	})}}
	read := map[ports.Scope]bool{ports.ScopeRead: true}
	human := map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}
	all := map[ports.NodeID]map[ports.RepoAlias]bool{east: {"demo": true, "hidden": true}, west: {"demo": true}}
	grants := map[ports.PrincipalID]cluster.PrincipalGrant{
		"operator":   {Scopes: read, Repositories: all},
		"restricted": {Scopes: read, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{east: {"demo": true}}},
		"observer":   {Scopes: read, Repositories: all},
		"human":      {Scopes: human, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{east: {"demo": true}, west: {"demo": true}}},
		"unscoped":   {Scopes: map[ports.Scope]bool{ports.ScopeControl: true}, Repositories: all},
	}
	service := cluster.Service{Authority: fixture.authority, Index: fixture.index, NodesRPC: rpc, RPCTimeout: time.Second,
		Auth: cluster.Grants{Authority: fixture.authority, Principals: grants}}
	principals := make(map[ports.PrincipalID]auth.Principal)
	for name, grant := range grants {
		principals[name] = auth.Principal{Name: name, Scopes: grant.Scopes, Authority: ports.ClusterAuthority, Token: "synthetic-" + string(name)}
	}
	cfg := auth.Config{Principals: principals, AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20}
	gw := &gateway.Gateway{Backend: gateway.Backend{Queries: service, Health: service, Authorizer: service.Auth, Projector: presentation.New()}}
	h := (&rest.Service{Config: cfg, Gateway: gw, Ops: catalog.NetworkOperations(ports.ClusterAuthority), MCPPath: "/mcp"}).NewHandler()
	requireReply(t, actionItemsCLI(t, ctx, nil, "cluster", "inbox", "--aggregate",
		"--config", filepath.Join(t.TempDir(), "missing.json"), "--node", "west"), ports.ErrInvalidServerConfig)
	list := func(actor ports.PrincipalID, query string) envelope.Result {
		return actionItemsREST(t, ctx, h, principals[actor].Token, query)
	}

	const question = "request-00000000000000000000000000000041"
	const parentQuestion = "request-00000000000000000000000000000042"
	const staleQuestion = "request-00000000000000000000000000000043"
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	inputSHA := ports.SHA256(strings.Repeat("b", 64))
	hiddenID := ports.TaskID("task-00000000000000000000000000000003")
	unknownID := ports.TaskID("task-00000000000000000000000000000004")
	unboundID := ports.TaskID("task-00000000000000000000000000000005")
	insert := fixture.insert
	pending := func(id string, run ports.RunID) map[string]any {
		return map[string]any{"status": "waiting_input", "execution": map[string]any{"state": "idle", "run_id": run},
			"pending": []map[string]any{{"request_id": id, "question": "fixture-private-text"}}}
	}
	insert(taskOne, east, "demo", "waiting_input", actionQuestionCheckpoint(t, nodeLocal, eastBinding, demo(east), question))
	insert(hiddenID, east, "hidden", "waiting_input", pending("request-00000000000000000000000000000044", runOne))
	insert(taskTwo, west, "demo", "completed", map[string]any{"status": "completed",
		"execution": map[string]any{"state": "idle", "run_id": runTwo}, "product": map[string]any{"product_id": product, "run_id": runTwo},
		"action_item_details": map[string]any{"manual_pending": true, "input_sha256": inputSHA}})
	insert(unknownID, west, "demo", "reconciling", map[string]any{"status": "blocked", "reason": ports.ErrExecutionUnknown,
		"execution": map[string]any{"state": "unknown", "run_id": runOne}, "action_item_details": map[string]any{"recovery_event_id": 15},
		"recovery": map[string]any{"recovery_token": "fixture-private-token"}})
	insert(unboundID, west, "demo", "queued", nil)

	p := fixture.parent(demo(east), demo(west), parentQuestion, staleQuestion)
	parentID, childID := p.Task.ID, p.Children[0].Task.ID
	dbSnapshot := fixture.snapshot
	before := dbSnapshot()

	page1 := actionItemsPage(t, list("operator", "?limit=1"))
	if page1.Count != 5 || len(page1.Items) != 1 || page1.Items[0].ID != question ||
		page1.NextCursor == nil || len(page1.MissingSources) != 1 || page1.MissingSources[0].TaskID != unboundID {
		t.Fatalf("operator first page: %+v", page1)
	}
	if eastCalls.Load() != 1 || westCalls.Load() != 1 {
		t.Fatalf("expected one health call per visible source: %d/%d", eastCalls.Load(), westCalls.Load())
	}
	mcp, isError := actionItemsMCP(t, ctx, h, principals["operator"].Token, map[string]any{"limit": 1, "cursor": *page1.NextCursor})
	if isError {
		t.Fatalf("cross-surface continuation failed: %+v", mcp)
	}
	page2 := actionItemsPage(t, mcp)
	if page2.Count != page1.Count || len(page2.Items) != 1 || page2.Items[0].Type != ports.ActionAcceptance ||
		page2.Items[0].ID != string(product) || page2.Items[0].InputSHA == nil || *page2.Items[0].InputSHA != inputSHA ||
		page2.Items[0].RunID == nil || *page2.Items[0].RunID != runTwo {
		t.Fatalf("unbound acceptance: %+v", page2)
	}
	if page2.NextCursor == nil {
		t.Fatalf("missing continuation: %+v", page2)
	}
	tail := actionItemsPage(t, list("operator", "?cursor="+*page2.NextCursor))
	var remaining []ports.TaskID
	for _, item := range tail.Items {
		remaining = append(remaining, item.TaskID)
	}
	if tail.Count != page1.Count || tail.HasMore || tail.NextCursor != nil || !slices.Equal(remaining, []ports.TaskID{hiddenID, unknownID, childID}) {
		t.Fatalf("continuation duplicated or dropped authorized items: %+v", tail)
	}
	filtered := actionItemsPage(t, list("operator", "?repo=hidden"))
	if filtered.Count != 1 || filtered.Items[0].TaskID != hiddenID || len(filtered.MissingSources) != 0 {
		t.Fatalf("repo filter: %+v", filtered)
	}
	parentQuery := "?parent_task_id=" + string(parentID)
	fromParent := actionItemsPage(t, list("operator", parentQuery))
	if fromParent.Count != 1 || fromParent.Items[0].ID != parentQuestion || fromParent.Items[0].TaskID != childID ||
		fromParent.Items[0].ParentID == nil || *fromParent.Items[0].ParentID != parentID ||
		fromParent.Items[0].RunID == nil || *fromParent.Items[0].RunID != runOne ||
		fromParent.Items[0].Generation == nil || *fromParent.Items[0].Generation != 0 {
		t.Fatalf("unbound parent item or a prior generation leaked: %+v", fromParent)
	}
	requireReply(t, list("restricted", parentQuery), ports.ErrNotFound)
	requireReply(t, list("observer", parentQuery), ports.ErrNotFound)
	if p := actionItemsPage(t, list("human", parentQuery)); p.Count != 1 {
		t.Fatalf("human exception lost with all placement grants: %+v", p)
	}
	delete(grants["human"].Repositories, west)
	requireReply(t, list("human", parentQuery+"&node=east"), ports.ErrNotFound)
	controlPage := actionItemsPage(t, list("unscoped", ""))
	readPage := actionItemsPage(t, list("observer", ""))
	if readPage.Count == 0 || !slices.EqualFunc(controlPage.Items, readPage.Items, func(a, b ports.ActionItem) bool {
		return a.ID == b.ID && a.TaskID == b.TaskID && a.Type == b.Type
	}) {
		t.Fatal("equal repository grants returned different action items for read and control scopes")
	}
	requireReply(t, list("restricted", "?node=west"), ports.ErrNotFound)
	requireReply(t, list("restricted", "?repo=hidden"), ports.ErrNotFound)
	requireReply(t, list("restricted", "?cursor="+*page1.NextCursor), ports.ErrStaleRequest)
	requireReply(t, list("operator", "?node=west&cursor="+*page1.NextCursor), ports.ErrStaleRequest)
	restricted := actionItemsPage(t, list("restricted", "?limit=1"))
	if restricted.Count != 1 || restricted.Items[0].TaskID != taskOne || restricted.HasMore || len(restricted.MissingSources) != 0 {
		t.Fatalf("restricted first page counts hidden data: %+v", restricted)
	}
	reconcile := actionItemsPage(t, list("operator", "?node=west"))
	if reconcile.Count != 2 || reconcile.Items[1].Type != ports.ActionReconciliation || reconcile.Items[1].TaskID != unknownID ||
		reconcile.Items[1].RunID == nil || *reconcile.Items[1].RunID != runOne ||
		reconcile.Items[1].RecoveryEvent == nil || *reconcile.Items[1].RecoveryEvent != 15 {
		t.Fatalf("unbound reconciliation: %+v", reconcile)
	}

	disconnected.Store(true)
	part := actionItemsPage(t, list("operator", "?node=west"))
	if part.Count != reconcile.Count || len(part.MissingSources) != 3 {
		t.Fatalf("lost last known values or gaps: %+v", part)
	}
	for i, item := range part.Items {
		if item.Freshness != "last_known" || item.Source != "west" || item.SourceInstance != westBinding.Instance ||
			item.ObservedAt == nil || !item.ObservedAt.Equal(*reconcile.Items[i].ObservedAt) {
			t.Fatalf("partition altered last verified binding: %+v", item)
		}
	}
	requireReply(t, list("operator", "?limit=1&cursor="+*page1.NextCursor), ports.ErrStaleRequest)
	hiddenCalls := westCalls.Load()
	if p := actionItemsPage(t, list("restricted", "")); p.Count != 1 || len(p.MissingSources) != 0 || westCalls.Load() != hiddenCalls {
		t.Fatalf("unauthorized source contacted or reported: %+v", p)
	}
	disconnected.Store(false)
	restored := actionItemsPage(t, list("operator", "?node=west"))
	if restored.Count != 2 || restored.Items[0].Freshness != "current" || len(restored.MissingSources) != 1 {
		t.Fatalf("reconnect did not restore the visible source: %+v", restored)
	}
	if after := dbSnapshot(); before != after {
		t.Fatalf("aggregate modified authority: %s -> %s", before, after)
	}
	const newer = "request-00000000000000000000000000000045"
	insert(taskOne, east, "demo", "waiting_input", pending(newer, runOne))
	fresh := actionItemsPage(t, list("restricted", ""))
	if fresh.Count != 1 || fresh.Items[0].ID != newer {
		t.Fatalf("new authoritative observation did not supersede the old question: %+v", fresh)
	}
	requireReply(t, list("operator", "?cursor="+*page1.NextCursor), ports.ErrStaleRequest)

	fixture.expire(taskTwo)
	expired := actionItemsPage(t, list("operator", "?node=west"))
	if expired.Count != 2 || expired.Items[0].Freshness != "last_known" || !slices.ContainsFunc(expired.MissingSources, func(g ports.ActionItemGap) bool {
		return g.TaskID == taskTwo && g.Code == "checkpoint_stale"
	}) {
		t.Fatalf("expired checkpoint: %+v", expired)
	}
	fixture.offline()
	offline := dbSnapshot()
	if fixture.config != "" {
		cliPage := actionItemsPage(t, actionItemsCLI(t, ctx, nil, "cluster", "inbox", "--aggregate", "--config", fixture.config, "--node", "west"))
		if cliPage.Count != 2 || cliPage.Items[0].Freshness != "last_known" || len(cliPage.MissingSources) != 3 || offline != dbSnapshot() {
			t.Fatalf("cluster CLI offline read: %+v", cliPage)
		}
	}

	grants["operator"] = cluster.PrincipalGrant{Scopes: read, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{east: {"demo": true}}}
	if p := actionItemsPage(t, list("operator", "")); p.Count != 1 || p.Items[0].TaskID != taskOne || len(p.MissingSources) != 1 ||
		p.MissingSources[0].Source != "east" {
		t.Fatalf("revoked source or parent remained visible: %+v", p)
	}
	requireReply(t, list("operator", "?cursor="+*page1.NextCursor), ports.ErrStaleRequest)
	grants["operator"] = cluster.PrincipalGrant{Scopes: read}
	if p := actionItemsPage(t, list("operator", "")); p.Count != 0 || len(p.Items) != 0 || len(p.MissingSources) != 0 || p.HasMore || p.NextCursor != nil {
		t.Fatalf("empty authorized page: %+v", p)
	}
}

func actionQuestionCheckpoint(t *testing.T, f *localFixture, node ports.NodeBinding, repo ports.Repository, question string) map[string]any {
	t.Helper()
	task := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: repo}
	doc := json.RawMessage(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	spec := ports.FrozenSpec{Repo: repo, Base: "0000000000000000000000000000000000000001", Document: doc, Digest: contract.SHA256(doc)}
	worktree := ports.Worktree{Task: task, Path: filepath.Join(f.root, string(task.ID)), Ref: "ato/" + string(task.ID), Base: spec.Base}
	_, err := f.store.CreateTask(f.ctx, ports.TaskCreation{
		Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: task}, Spec: spec, Worktree: &worktree, Origin: ports.SubmissionOrigin{Kind: "cluster"}},
		Run:  &ports.RunPreparation{Task: task, RunID: runOne, Kind: ports.RunInitial, Frozen: spec},
	})
	must(t, err)
	run := f.claim(t, task.ID, runOne)
	row, err := f.store.Task(f.ctx, task.ID)
	must(t, err)
	_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, State: "blocked"})
	must(t, err)
	_, err = f.store.OpenQuestion(f.ctx, ports.Question{ID: ports.RequestID(question), TaskID: task.ID, Kind: "question", Text: "fixture-private-text"}, nil)
	must(t, err)
	runtime := cluster.LocalNodeRuntime{Store: f.store, Host: &host.RuntimeHost{Queries: f.queries}, Git: &gitops.Repository{WorktreesDir: f.root}}
	view, err := runtime.InspectStandalone(f.ctx, ports.ClusterTask{Task: task, Spec: spec,
		Placement: ports.Placement{Node: node, Repo: repo.Alias, LocalTaskID: task.ID}})
	must(t, err)
	return decode[map[string]any](t, view.Document)
}

func actionParentAdmission(t *testing.T, east, west ports.Repository) ports.ParentAdmission {
	t.Helper()
	base := "0000000000000000000000000000000000000001"
	frozen := map[string]any{"base_ref": base, "worker_contract": map[string]any{"acceptance": []string{}}}
	doc, err := contract.Encode(map[string]any{
		"base_commit": base, "repo_alias": "demo", "repo_root": "demo", "repo_key": "demo", "max_parallel": 1,
		"order": []string{"child"}, "integration_node_id": "west", "final_node_id": "west",
		"bindings": map[string]any{"east": map[string]any{"root": east.Root, "key": east.Key}, "west": map[string]any{"root": west.Root, "key": west.Key}},
		"parent":   frozen, "nodes": []map[string]any{{"id": "child", "node_id": "east", "depends_on": []string{}, "spec": frozen}},
	})
	must(t, err)
	return ports.ParentAdmission{Definition: ports.ParentDefinition{Document: doc},
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "operator"}, Operation: ports.OpSubmit, Key: "action-items-parent", Digest: contract.SHA256(doc)}}
}

func actionParentState(t *testing.T, p ports.ParentSnapshot, question, stale string) ports.ParentSnapshot {
	t.Helper()
	fields, err := record.Decode[record.Object](string(p.Document))
	must(t, err)
	nodes := record.Get[map[string]record.Object](fields, "nodes")
	for name, node := range nodes {
		generation := ports.Generation(0)
		run, id, state := runOne, question, "waiting_input"
		if name != "child" {
			run, id, state = runTwo, stale, "blocked"
			must(t, node.Set("generation", 1))
		}
		now := time.Now().UTC()
		must(t, node.Set("state", state))
		must(t, node.Set("run_id", run))
		must(t, node.Set("action_items", ports.ActionObservation{RunID: &run, Generation: &generation,
			ObservedAt: &now, Questions: []ports.RequestID{ports.RequestID(id)}}))
	}
	must(t, fields.Set("nodes", nodes))
	must(t, fields.Set("status", "waiting_input"))
	next := p
	next.Document, err = contract.Encode(fields)
	must(t, err)
	return next
}
