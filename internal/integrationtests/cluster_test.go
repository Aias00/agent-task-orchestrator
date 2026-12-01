package integrationtests

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	nodev1 "github.com/Aias00/agent-task-orchestrator/internal/transport/node"
)

func TestParentLeasePreventsCompetingSchedulerAdmission(t *testing.T) {
	f := newLocal(t)
	authority, initial := seedParent(t, f)
	lease, err := authority.AcquireParentLease(f.ctx, initial.Task.ID, false)
	must(t, err)
	t.Cleanup(func() { must(t, lease.Release()) })

	other, err := sqlite.OpenParents(f.ctx, f.path, contract.Codec{}, false)
	must(t, err)
	t.Cleanup(func() { must(t, other.Close()) })
	engine := parent.Engine{Authority: other, LocalLeases: other}
	requireCode(t, engine.TickLocal(f.ctx, initial.Task.ID), ports.ErrBusy)
	after, err := other.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	if !slices.Equal(after.Document, initial.Document) || after.Epoch != initial.Epoch {
		t.Fatalf("competing scheduler changed parent checkpoint: %s", after.Document)
	}
	for _, member := range append(initial.Children, initial.Final) {
		_, err := f.store.Task(f.ctx, member.Task.ID)
		requireCode(t, err, ports.ErrNotFound)
	}
}

func TestParentRejectsTamperedFrozenSpecDigest(t *testing.T) {
	f := newLocal(t)
	authority, initial := seedParent(t, f)
	db, err := sql.Open("sqlite", sqlite.ParentPath(f.path))
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	tampered := strings.Repeat("0", 64)
	_, err = db.ExecContext(f.ctx, "UPDATE workflows SET spec_digest=? WHERE id=?", tampered, initial.Task.ID)
	must(t, err)
	_, err = authority.Parent(f.ctx, initial.Task.ID)
	requireCode(t, err, ports.ErrStateCorrupt)
	engine := parent.Engine{Authority: authority, LocalLeases: authority}
	requireCode(t, engine.TickLocal(f.ctx, initial.Task.ID), ports.ErrStateCorrupt)

	var digest string
	must(t, db.QueryRowContext(f.ctx, "SELECT spec_digest FROM workflows WHERE id=?", initial.Task.ID).Scan(&digest))
	if digest != tampered {
		t.Fatalf("read changed frozen digest to %s", digest)
	}
}

func TestParentControlAndHumanScopesAreIndependent(t *testing.T) {
	f := newLocal(t)
	authority, initial := seedParent(t, f)
	trust := host.LocalTrust{Parents: authority, Rows: f.store, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.queries.Auth, f.app.Authorization = trust, trust, trust
	commands := &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: authority, Auth: trust},
		Engine: &parent.Engine{Authority: authority, LocalLeases: authority}}
	f.queries.Parent, f.app.Parent = commands, commands
	controller := f.cfg.Principals["fixture"]
	controller.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}
	f.cfg.Principals["fixture"] = controller
	reviewer := auth.Principal{Name: "human", Token: "human-token",
		Authority: ports.LocalAuthority, Repos: controller.Repos, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}}
	f.cfg.Principals["human"] = reviewer
	path := "/api/v1/tasks/" + string(initial.Task.ID)
	body := fmt.Sprintf(`{"product_id":"product-%s","run_id":%q,"generation":0,"input_sha256":"%s"}`,
		strings.Repeat("0", 64), runOne, strings.Repeat("0", 64))
	h := f.handler()
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path+"/accept", body, "approve")), ports.ErrForbidden)
	human := func(method, path, body, key string) *http.Request {
		req := request(f.ctx, method, path, body, key)
		req.Header.Set("Authorization", "Bearer human-token")
		return req
	}
	requireReply(t, replyFrom(t, h, human("POST", path+"/stop", "{}", "stop")), ports.ErrForbidden)
	requireReply(t, replyFrom(t, h, human("GET", path, "", "")), "")
	requireReply(t, replyFrom(t, h, human("POST", path+"/accept", body, "approve")), ports.ErrRequestUnresolved)
	// The REST journal reports a rejected effect as unresolved. Verify the engine's rejection too.
	err := commands.Engine.ControlLocal(f.ctx, initial.Task.ID, parent.Control{
		Kind: ports.CommandAccept, Actor: reviewer.Name, Note: []byte("synthetic approval"),
		Acceptance: &ports.AcceptanceBinding{ProductID: ports.ProductID("product-" + strings.Repeat("0", 64)),
			RunID: runOne, InputSHA256: ports.SHA256(strings.Repeat("0", 64))},
	})
	requireCode(t, err, ports.ErrInvalidEvidence)
	current, err := authority.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	if current.Stop || current.Final.Approval != nil || !slices.Equal(initial.Document, current.Document) {
		t.Fatalf("denied mutations changed parent state: %s", current.Document)
	}
}

func TestC14ParentSlotAndMemberStatus(t *testing.T) {
	f := newLocal(t)
	p, initial := seedParentGraph(t, f, []string{"left", "right"}, json.RawMessage(`[
		{"id":"left","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}},
		{"id":"right","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
	]`))
	var names []string
	e := parent.Engine{Authority: p, LocalLeases: p, Integration: fixtureIntegration{integrate: func(_ context.Context, child ports.ChildExecution) (ports.IntegrationManifest, error) {
		names = append(names, child.Child.Task.ChildName)
		return ports.IntegrationManifest{}, contract.Error(ports.ErrNodeUnavailable, nil)
	}}}
	must(t, e.TickLocal(f.ctx, initial.Task.ID))
	current, err := p.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	if len(names) != 1 || names[0] != "left" || current.Children[0].State != "preparing" || current.Children[1].State != "pending" || current.Final.State != "pending" {
		t.Fatalf("lost integration freed slot or admitted final: %+v calls=%v", current, names)
	}
	trust := host.LocalTrust{Parents: p, Rows: f.store, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.queries.Auth = trust, trust
	f.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: p, Auth: trust}}
	path := "/api/v1/tasks/" + string(initial.Task.ID) + "?child_task_id="
	h := f.handler()
	got := replyFrom(t, h, request(f.ctx, "GET", path+string(current.Children[0].Task.ID), "", ""))
	requireReply(t, got, "")
	selected := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, got.Data)
	if selected.ID != current.Children[0].Task.ID {
		t.Fatalf("parent selector returned %s", selected.ID)
	}
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", path+string(taskTwo), "", "")), ports.ErrNotFound)
}

func TestC03HistoricalParentMemberPages(t *testing.T) {
	f := newLocal(t)
	final, p := noticeFixture(t, f, ports.NoticeParent)
	member, err := p.ResolveMember(f.ctx, final)
	must(t, err)
	if member == nil || member.ParentID == nil {
		t.Fatal("missing historical parent member")
	}
	parentRow, err := p.Parent(f.ctx, *member.ParentID)
	must(t, err)
	trust := host.LocalTrust{Parents: p, Rows: f.store, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.queries.Auth = trust, trust
	f.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: p, Auth: trust}}
	path := "/api/v1/tasks?limit=1&parent_task_id=" + string(parentRow.Task.ID)
	type page struct {
		Tasks []struct {
			ID ports.TaskID `json:"task_id"`
		}
		Cursor  ports.TaskID `json:"next_cursor"`
		HasMore bool         `json:"has_more"`
	}
	h := f.handler()
	first := replyFrom(t, h, request(f.ctx, "GET", path, "", ""))
	requireReply(t, first, "")
	a := decode[page](t, first.Data)
	if len(a.Tasks) != 1 || !a.HasMore || a.Cursor != a.Tasks[0].ID {
		t.Fatalf("invalid first page: %+v", a)
	}
	withCursor := path + "&cursor=" + string(a.Cursor)
	policy := f.cfg.Principals["fixture"]
	delete(policy.Repos, "demo")
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", withCursor, "", "")), ports.ErrNotFound)
	policy.Repos["demo"] = true
	last := replyFrom(t, h, request(f.ctx, "GET", withCursor, "", ""))
	requireReply(t, last, "")
	b := decode[page](t, last.Data)
	want := []ports.TaskID{final, parentRow.Children[0].Task.ID}
	slices.Sort(want)
	if len(b.Tasks) != 1 || b.HasMore || b.Cursor != "" || a.Tasks[0].ID != want[0] || b.Tasks[0].ID != want[1] {
		t.Fatalf("wrong historical members: %+v %+v, want %v", a, b, want)
	}
}

type fixtureIntegration struct {
	ports.ParentIntegration
	integrate func(context.Context, ports.ChildExecution) (ports.IntegrationManifest, error)
}

func (f fixtureIntegration) Integrate(ctx context.Context, child ports.ChildExecution) (ports.IntegrationManifest, error) {
	return f.integrate(ctx, child)
}

func TestC14ParentStopFencesStaleGenerationAndFinal(t *testing.T) {
	f := newLocal(t)
	p, before := seedParent(t, f)
	if len(before.Children) != 1 {
		t.Fatalf("invalid topology: %+v", before)
	}
	child := before.Children[0]
	e := parent.Engine{Authority: p, LocalLeases: p}
	must(t, e.RequestStop(f.ctx, before.Task.ID))
	after, err := p.Parent(f.ctx, before.Task.ID)
	must(t, err)
	if !after.Stop || after.Epoch != before.Epoch+1 {
		t.Fatalf("STOP did not advance control epoch: %+v", after)
	}
	requireCode(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: before}), ports.ErrBusy)
	err = e.ControlLeased(f.ctx, ports.TaskLease{TaskID: after.Task.ID}, parent.Control{Command: "stale-rebuild", Kind: ports.CommandResume,
		Fence: ports.ParentFence{ChildName: child.Task.ChildName, Generation: child.Generation, ControlEpoch: before.Epoch}})
	requireCode(t, err, ports.ErrStaleRequest)
	current, err := p.Parent(f.ctx, before.Task.ID)
	must(t, err)
	if !current.Stop || current.Epoch != after.Epoch || !slices.Equal(current.Document, after.Document) {
		t.Fatalf("stale resume changed the committed STOP: %s", current.Document)
	}
	member, err := p.ResolveMember(f.ctx, child.Task.ID)
	must(t, err)
	if member == nil || member.ParentID == nil || *member.ParentID != before.Task.ID || after.Final.Task.ID != before.Final.Task.ID || after.Final.State == "passed" {
		t.Fatalf("stale transition changed membership or final: member=%+v final=%+v", member, after.Final)
	}
}

func TestC14RebuildRetainsMemberAndRunHistory(t *testing.T) {
	f := newLocal(t)
	p, initial := seedParentGraph(t, f, []string{"up", "down"}, json.RawMessage(`[
		{"id":"up","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}},
		{"id":"down","depends_on":["up"],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
	]`))
	doc := decode[map[string]json.RawMessage](t, initial.Document)
	nodes := decode[map[string]map[string]any](t, doc["nodes"])
	nodes["up"]["state"], nodes["up"]["generation"], nodes["up"]["run_id"] = "passed", 1, runOne
	nodes["down"]["state"], nodes["down"]["generation"], nodes["down"]["run_id"] = "running", 2, runTwo
	nodesRaw, err := contract.Encode(nodes)
	must(t, err)
	doc["nodes"] = nodesRaw
	seeded := initial
	seeded.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: initial, After: seeded}))
	e := parent.Engine{Authority: p, LocalLeases: p}
	must(t, e.ControlLocal(f.ctx, initial.Task.ID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "up"}}))
	current, err := p.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	down := current.Children[1]
	type historyEntry struct {
		Generation ports.Generation
		Run        ports.RunID `json:"run_id"`
	}
	history := decode[struct{ History []historyEntry }](t, down.Document).History
	if down.Task.ID != initial.Children[1].Task.ID || down.Generation != 3 || down.State != "resetting" || len(history) != 1 ||
		history[0].Generation != 2 || history[0].Run != runTwo || current.Final.State == "passed" {
		t.Fatalf("rebuild lost the old run or final fence: child=%+v history=%+v final=%+v", down, history, current.Final)
	}
	err = e.ControlLeased(f.ctx, ports.TaskLease{TaskID: initial.Task.ID}, parent.Control{Command: "old-generation", Kind: ports.CommandResume,
		Fence: ports.ParentFence{ChildName: "down", Generation: 2, RunID: pointer(runTwo), ControlEpoch: current.Epoch}})
	requireCode(t, err, ports.ErrStaleRequest)
}

type fixtureAuthority struct {
	ports.ClusterAuthorityTx
	task    ports.ClusterTask
	command ports.CommandRecord
	lease   *ports.TaskLease
	epoch   ports.Epoch
	fault   ports.ErrorCode
}

func (a *fixtureAuthority) ClaimTask(_ context.Context, owner ports.OwnerID, _ time.Duration) (*ports.TaskLease, error) {
	if a.lease != nil {
		return nil, nil
	}
	a.epoch++
	l := ports.TaskLease{TaskID: a.task.Task.ID, Owner: owner, Epoch: a.epoch}
	a.lease = &l
	return &l, nil
}
func (a *fixtureAuthority) FenceTask(_ context.Context, l ports.TaskLease, _ *ports.NodeBinding) (ports.ClusterTask, error) {
	if a.lease == nil || a.lease.Epoch != l.Epoch || a.lease.Owner != l.Owner {
		return ports.ClusterTask{}, contract.Error(ports.ErrStaleRequest, nil)
	}
	return a.task, nil
}
func (a *fixtureAuthority) PendingCommand(context.Context, ports.TaskID) (*ports.CommandRecord, error) {
	return pointer(a.command), nil
}
func (a *fixtureAuthority) SettleCommand(ctx context.Context, s ports.ClusterSettlement) error {
	if _, err := a.FenceTask(ctx, s.Lease, nil); err != nil {
		return err
	}
	if s.Command != nil {
		a.command = *s.Command
	}
	if s.Fault != nil {
		a.fault = *s.Fault
	}
	return nil
}
func (a *fixtureAuthority) ReleaseLease(ctx context.Context, l ports.TaskLease) error {
	if _, err := a.FenceTask(ctx, l, nil); err != nil {
		return err
	}
	a.lease = nil
	return nil
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestC15ControllerHandoffAfterLostNodeResponse(t *testing.T) {
	isolated(t)
	ctx := t.Context()
	node := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "incarnation"}
	authz := &fixtureAuthority{task: ports.ClusterTask{Task: ports.TaskBinding{ID: taskOne}, Placement: ports.Placement{Node: node, LocalTaskID: taskOne, Reserved: true}},
		command: ports.CommandRecord{TaskID: taskOne, Kind: ports.CommandStop, State: ports.CommandPending}}
	var applies, reconciles int
	var previous ports.TaskLease
	var other *cluster.Scheduler
	client := cluster.RPCClient{Cluster: node.Cluster, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{node.Node: {URL: "https://fixture.invalid", Token: "node-token"}},
		HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != cluster.NodeRPCPath || r.Header.Get("Authorization") != "Bearer node-token" {
				t.Fatalf("bad node request: %v", r)
			}
			var wire struct {
				Operation string
				Instance  ports.InstanceID `json:"instance_id"`
			}
			must(t, json.NewDecoder(r.Body).Decode(&wire))
			if wire.Instance != node.Instance {
				t.Fatalf("wrong incarnation: %+v", wire)
			}
			switch wire.Operation {
			case "apply":
				applies++
				previous = *authz.lease
				if authz.command.State != ports.CommandUnknown {
					t.Fatal("RPC issued before durable unknown")
				}
				did, err := other.Tick(ctx)
				must(t, err)
				if did {
					t.Fatal("competing controller obtained active lease")
				}
			case "reconcile":
				reconciles++
				_, err := authz.FenceTask(ctx, previous, nil)
				requireCode(t, err, ports.ErrStaleRequest)
			default:
				t.Fatalf("unexpected RPC %s", wire.Operation)
			}
			return nil, errors.New("synthetic lost node response")
		})}}
	scheduler := func(owner ports.OwnerID) *cluster.Scheduler {
		return &cluster.Scheduler{Authority: authz, Nodes: client, Owner: owner, LeaseDuration: time.Minute, RPCTimeout: time.Second}
	}
	other = scheduler("controller-b")
	for _, s := range []*cluster.Scheduler{scheduler("controller-a"), other} {
		did, err := s.Tick(ctx)
		must(t, err)
		if !did {
			t.Fatal("controller did not process task")
		}
	}
	if applies != 1 || reconciles != 1 || authz.fault != ports.ErrNodeUnavailable || authz.command.State != ports.CommandUnknown || !authz.task.Placement.Reserved || authz.lease != nil {
		t.Fatalf("unsafe retry or handoff: apply=%d reconcile=%d state=%+v", applies, reconciles, authz)
	}
}

func TestC16RESTMCPCredentialsAndNodeIncarnation(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, "", f.repo)
	p := f.cfg.Principals["fixture"]
	f.cfg.Principals["restricted"] = auth.Principal{Name: "restricted", Token: "restricted-token", Authority: ports.LocalAuthority, Scopes: p.Scopes}
	h := f.handler()
	status := "/api/v1/tasks/" + string(taskOne)
	for _, test := range []struct {
		host, origin, token string
		code                ports.ErrorCode
	}{
		{"other.invalid", "", "fixture-token", ports.ErrForbidden},
		{"fixture.invalid", "https://other.invalid", "fixture-token", ports.ErrForbidden},
		{"fixture.invalid", "", "", ports.ErrAuthRequired},
		{"fixture.invalid", "", "restricted-token", ports.ErrNotFound},
		{"fixture.invalid", "", "fixture-token", ""},
	} {
		r := request(f.ctx, "GET", status, "", "")
		r.Host = test.host
		if test.origin != "" {
			r.Header.Set("Origin", test.origin)
		}
		if test.token == "" {
			r.Header.Del("Authorization")
		} else {
			r.Header.Set("Authorization", "Bearer "+test.token)
		}
		requireReply(t, replyFrom(t, h, r), test.code)
	}
	mcp := func(token, claimedSession string) (envelope.Result, http.Header) {
		t.Helper()
		wire := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ato_status","arguments":{"task_id":%q}}}`, taskOne)
		r := request(f.ctx, "POST", "/mcp", wire, "")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Accept", "application/json, text/event-stream")
		if claimedSession != "" {
			r.Header.Set("Mcp-Session-Id", claimedSession)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		data := decode[struct {
			Result struct{ Content []struct{ Text string } }
			Error  *json.RawMessage
		}](t, w.Body.Bytes())
		if w.Code != 200 || data.Error != nil || len(data.Result.Content) != 1 {
			t.Fatalf("MCP reply: %d %s", w.Code, w.Body.String())
		}
		return decode[envelope.Result](t, []byte(data.Result.Content[0].Text)), w.Header()
	}
	allowed, headers := mcp("fixture-token", "")
	requireReply(t, allowed, "")
	if headers.Get("Mcp-Session-Id") != "" {
		t.Fatalf("stateless binding issued session %q", headers.Get("Mcp-Session-Id"))
	}
	denied, _ := mcp("restricted-token", "claimed-privileged-session")
	requireReply(t, denied, ports.ErrNotFound)
	binding := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "live"}
	observed := 0
	n := &cluster.Node{Binding: binding, Observation: func(context.Context) (ports.NodeObservation, error) {
		observed++
		return ports.NodeObservation{Binding: binding, Ready: true}, nil
	}}
	node := cluster.RPCHandler{Node: n, ControllerToken: "node-token", AllowedHosts: f.cfg.AllowedHosts}
	for _, test := range []struct {
		version         int
		token, instance string
		code            ports.ErrorCode
	}{
		{2, "fixture-token", "live", ports.ErrNodeAuthRequired},
		{1, "node-token", "live", ports.ErrUnsupportedVersion},
		{2, "node-token", "retired", ports.ErrNodeIdentityMismatch},
		{2, "node-token", "live", ""},
	} {
		wire := fmt.Sprintf(`{"protocol":%d,"cluster_id":"fixture","node_id":"edge","instance_id":%q,"operation":"health","arguments":{}}`, test.version, test.instance)
		r := request(f.ctx, "POST", cluster.NodeRPCPath, wire, "")
		r.Header.Set("Authorization", "Bearer "+test.token)
		requireReply(t, replyFrom(t, node, r), test.code)
	}
	if observed != 1 {
		t.Fatalf("rejected wire reached observation: %d", observed)
	}
}

func TestC02LegacyNodeWireStandalone(t *testing.T) {
	f := newLocal(t)
	codec, spec := configureAdmission(t, f)
	binding := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "live"}
	n := &cluster.Node{Binding: binding, Codec: codec, Repositories: map[ports.RepoAlias]ports.Repository{"demo": f.repo}}
	v1 := &nodev1.Handler{Identity: nodev1.Identity{ClusterID: binding.Cluster, NodeID: binding.Node}, Node: n}
	for _, test := range []struct {
		file string
		code ports.ErrorCode
	}{
		{"node-v1-hidden-repo.json", ports.ErrInvalidRepo},
		{"node-v1-wrong-node.json", ports.ErrNodeIdentityMismatch},
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "compat", "integration", test.file))
		must(t, err)
		requireReply(t, replyFrom(t, v1, request(f.ctx, "POST", "/node/v1/rpc", string(raw), "")), test.code)
	}
	wire, err := json.Marshal(nodev1.RPCRequest{Protocol: nodev1.ProtocolVersion, ClusterID: binding.Cluster, NodeID: binding.Node, Operation: "validate",
		Arguments: map[string]any{"repo": "demo", "spec": spec}})
	must(t, err)
	v1Reply := replyFrom(t, v1, request(f.ctx, "POST", "/node/v1/rpc", string(wire), ""))
	restReply := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/validate", submitBody(t, spec), ""))
	requireReply(t, v1Reply, "")
	requireReply(t, restReply, "")
	type validation struct {
		Digest ports.SHA256 `json:"spec_sha256"`
	}
	v1Digest, restDigest := decode[validation](t, v1Reply.Data), decode[validation](t, restReply.Data)
	if v1Digest.Digest == "" || v1Digest != restDigest {
		t.Fatalf("node and REST froze different contracts: %+v %+v", v1Digest, restDigest)
	}
	unpinned := decode[map[string]json.RawMessage](t, spec)
	unpinned["base_ref"] = json.RawMessage(`"HEAD"`)
	wire, err = json.Marshal(nodev1.RPCRequest{Protocol: nodev1.ProtocolVersion, ClusterID: binding.Cluster, NodeID: binding.Node, Operation: "validate",
		Arguments: map[string]any{"repo": "demo", "spec": unpinned}})
	must(t, err)
	requireReply(t, replyFrom(t, v1, request(f.ctx, "POST", "/node/v1/rpc", string(wire), "")), ports.ErrInvalidSpec)
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "compat", "integration", "node-v1-workflow-query.json"))
	must(t, err)
	workflow := decode[nodev1.RPCRequest](t, raw)
	v1.Binding = binding
	v1.LegacyParent = func(_ context.Context, actual ports.NodeBinding, parentID ports.TaskID, name string, fence *ports.ParentFence, op string, payload map[string]any) (any, error) {
		if actual != binding || parentID != taskOne || op != "workflow_query" || fence != nil || len(payload) != 0 {
			t.Fatalf("unexpected v1 query binding: %v, %s, %s, %v", actual, parentID, op, fence)
		}
		if name != "child" {
			return nil, contract.Error(ports.ErrNotFound, nil)
		}
		return map[string]any{"state": "running", "run_id": "run-00000000000000000000000000000001"}, nil
	}
	query := replyFrom(t, v1, request(f.ctx, "POST", "/node/v1/rpc", string(raw), ""))
	requireReply(t, query, "")
	body := decode[map[string]string](t, query.Data)
	if body["run_id"] != "run-00000000000000000000000000000001" || body["state"] != "running" {
		t.Fatalf("unexpected v1 response: %+v", body)
	}
	workflow.Arguments["name"] = "other-member"
	wire, err = json.Marshal(workflow)
	must(t, err)
	requireReply(t, replyFrom(t, v1, request(f.ctx, "POST", "/node/v1/rpc", string(wire), "")), ports.ErrNotFound)
	workflow.NodeID = "other"
	wire, err = json.Marshal(workflow)
	must(t, err)
	requireReply(t, replyFrom(t, v1, request(f.ctx, "POST", "/node/v1/rpc", string(wire), "")), ports.ErrNodeIdentityMismatch)
}
