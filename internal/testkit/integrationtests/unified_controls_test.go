package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

func TestUnifiedControls(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	t.Run("dispatch and authority", testUnifiedDispatch)
	t.Run("local policy after preflight", testUnifiedLocalPreflightPolicy)
	t.Run("parent decisions and recovery", testUnifiedParentControls)
	t.Run("approval fences", testUnifiedApproval)
}

type controlAdmission struct {
	intent  ports.RequestIntent
	receipt ports.AdmissionReceipt
	parent  *ports.ParentSnapshot
}

// The controller fixture substitutes the shared ledger so the same controls
// also run where PostgreSQL cannot start. Node validation uses the real Node.
type controlAuthority struct {
	unifiedAuthority
	mu       sync.Mutex
	node     ports.NodeObservation
	tasks    map[ports.TaskID]ports.ClusterTask
	requests map[ports.RequestKey]controlAdmission
	inputs   map[ports.RequestKey]ports.InputRecord
	position ports.ConsumerPosition
	onLookup atomic.Pointer[func(ports.TaskID)]
	changed  atomic.Bool
	offline  atomic.Bool
	heals    atomic.Int32
}

func (a *controlAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	n := a.node
	n.Current = !a.offline.Load()
	return []ports.NodeObservation{n}, nil
}

func (a *controlAuthority) Health(context.Context, ports.Caller) (ports.HealthView, error) {
	id := a.node.Binding.Cluster
	if a.changed.Load() && a.heals.Add(1) > 1 {
		id = "other"
	}
	return ports.HealthView{Authority: ports.ClusterAuthority, Cluster: &id, Status: "ready"}, nil
}

func (*controlAuthority) ClusterInputs(context.Context, ports.TaskID) ([]ports.InputRecord, error) {
	return nil, nil
}

func (a *controlAuthority) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if hook := a.onLookup.Load(); hook != nil {
		(*hook)(id)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	row, ok := a.tasks[id]
	if !ok {
		return row, contract.Error(ports.ErrNotFound, nil)
	}
	return row, nil
}

func (a *controlAuthority) lookup(intent ports.RequestIntent) (controlAdmission, error) {
	saved := a.requests[intent.Key]
	if saved.intent.Key != "" && (saved.intent.Digest != intent.Digest || saved.intent.Caller.Principal != intent.Caller.Principal ||
		saved.intent.Operation != intent.Operation) {
		return controlAdmission{}, contract.Error(ports.ErrRequestConflict, nil)
	}
	return saved, nil
}

func (a *controlAuthority) FindClusterRequest(_ context.Context, intent ports.RequestIntent) (*ports.AdmissionReceipt, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	saved, err := a.lookup(intent)
	if err != nil || saved.intent.Key == "" {
		return nil, err
	}
	saved.receipt.Replay = true
	return &saved.receipt, nil
}

func (a *controlAuthority) FindParentRequest(_ context.Context, intent ports.RequestIntent) (*ports.ParentSnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	saved, err := a.lookup(intent)
	return saved.parent, err
}

func (a *controlAuthority) Parent(ctx context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if hook := a.onLookup.Load(); hook != nil {
		(*hook)(id)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, saved := range a.requests {
		if saved.parent != nil && saved.parent.Task.ID == id {
			return *saved.parent, nil
		}
	}
	return a.unifiedAuthority.Parent(ctx, id)
}

func (a *controlAuthority) ResolveMember(ctx context.Context, id ports.TaskID) (*ports.TaskBinding, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, saved := range a.requests {
		if saved.parent != nil && saved.parent.Children[0].Task.ID == id {
			return &saved.parent.Children[0].Task, nil
		}
	}
	return a.unifiedAuthority.ResolveMember(ctx, id)
}

func (a *controlAuthority) CreateParent(_ context.Context, req ports.ParentAdmission) (ports.ParentSnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	saved, err := a.lookup(req.Request)
	if err != nil {
		return ports.ParentSnapshot{}, err
	}
	if saved.parent != nil {
		return *saved.parent, nil
	}
	id, err := contract.NewID("task")
	if err != nil {
		return ports.ParentSnapshot{}, err
	}
	row := ports.ParentSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(id), Kind: ports.ParentTask, Owner: req.Request.Caller.Principal},
		Definition: req.Definition}
	child, err := contract.NewID("task")
	if err != nil {
		return ports.ParentSnapshot{}, err
	}
	row.Children = []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: ports.TaskID(child), Kind: ports.ChildTask, ParentID: &row.Task.ID}}}
	a.requests[req.Request.Key] = controlAdmission{intent: req.Request, parent: &row}
	return row, nil
}

func (a *controlAuthority) AdmitCommand(_ context.Context, req ports.ClusterAdmission) (ports.AdmissionReceipt, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	saved, err := a.lookup(req.Request)
	if err != nil {
		return ports.AdmissionReceipt{}, err
	}
	if saved.intent.Key != "" {
		saved.receipt.Replay = true
		return saved.receipt, nil
	}
	id, err := contract.NewID("command")
	if err != nil {
		return ports.AdmissionReceipt{}, err
	}
	if req.Frozen != nil {
		row := *req.Frozen
		row.Status = "queued"
		row.Snapshot = &ports.StatusView{Document: json.RawMessage(`{"status":"queued"}`)}
		a.tasks[row.Task.ID] = row
	} else if req.Kind == ports.CommandStop {
		row := a.tasks[req.Task.ID]
		row.Status, row.Desired = "stop_requested", "stop"
		row.Version++
		a.tasks[req.Task.ID] = row
	}
	receipt := ports.AdmissionReceipt{Task: req.Task, Command: ports.CommandRecord{ID: ports.CommandID(id), Kind: req.Kind}}
	a.requests[req.Request.Key] = controlAdmission{intent: req.Request, receipt: receipt}
	return receipt, nil
}

func (a *controlAuthority) AppendClusterInput(_ context.Context, b ports.TaskBinding, i ports.RequestIntent, q ports.InputAddRequest) (ports.InputRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if record, ok := a.inputs[i.Key]; ok {
		return record, nil
	}
	revision := ports.Revision(1)
	for _, record := range a.inputs {
		if record.TaskID == b.ID {
			revision++
		}
	}
	id, err := contract.NewID("input")
	if err != nil {
		return ports.InputRecord{}, err
	}
	record := ports.InputRecord{ID: id, Key: i.Key, TaskID: b.ID, Revision: revision, Text: q.Text}
	a.inputs[i.Key] = record
	return record, nil
}

func (a *controlAuthority) AppendParentInput(ctx context.Context, b ports.TaskBinding, i ports.RequestIntent, q ports.InputAddRequest) (ports.InputRecord, error) {
	return a.AppendClusterInput(ctx, b, i, q)
}

func (a *controlAuthority) AcknowledgeReceipt(_ context.Context, actor ports.PrincipalID, q ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.position = ports.ConsumerPosition{ParentID: q.ParentID, Principal: actor, Consumer: q.Consumer, Cursor: q.Cursor, ReceiptID: &q.ReceiptID}
	return a.position, nil
}

func (a *controlAuthority) admitted(key ports.RequestKey) controlAdmission {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests[key]
}

func testUnifiedDispatch(t *testing.T) {
	f := newLocal(t)
	local := workflowService(t, f)
	placement := ports.NodeBinding{Cluster: "team", Node: "east", Instance: "fixture-instance"}
	runtime := &ports.RuntimeInstance{Binding: &placement, Declaration: ports.RuntimeDeclaration{
		Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion,
	}}
	a := &controlAuthority{
		node:  ports.NodeObservation{Binding: placement, Current: true, Ready: true, Capacity: 1, Runtime: runtime, Repositories: []ports.RepoAlias{"demo"}},
		tasks: make(map[ports.TaskID]ports.ClusterTask), requests: make(map[ports.RequestKey]controlAdmission), inputs: make(map[ports.RequestKey]ports.InputRecord),
	}
	node := &cluster.Node{Binding: placement, Repositories: map[ports.RepoAlias]ports.Repository{"demo": f.repo},
		Codec: f.app.Codec, Observation: func(context.Context) (ports.NodeObservation, error) { return a.node, nil }}
	operator := f.cfg.Principals["fixture"]
	operator.Personal = true
	remotePrincipal := operator
	remotePrincipal.Authority = ports.ClusterAuthority
	remotePrincipal.Token = "isolated-controller-test-token-" + strings.Repeat("0", 16)
	grants := cluster.Grants{Authority: a, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		operator.Name: {Scopes: operator.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"east": {"demo": true}}},
	}}
	remote := httptest.NewUnstartedServer(nil)
	t.Cleanup(remote.Close)
	cfg := auth.Config{
		AllowedHosts: map[string]bool{remote.Listener.Addr().String(): true}, MaxBodyBytes: 1 << 20,
		Principals:            map[ports.PrincipalID]auth.Principal{operator.Name: remotePrincipal},
		ExecutionBoardEnabled: true, ExecutionBoardActions: true,
	}
	remoteConfig := auth.NewConfigStore(cfg)
	service := cluster.Service{Authority: a, Index: a, Auth: grants, NodesRPC: controlTraceNode{Node: node}, RPCTimeout: time.Second}
	backend := (&rest.Service{ConfigSource: remoteConfig.Current, Gateway: host.NewClusterGateway(service, ports.InsightPricing{}, nil),
		Ops: catalog.ServerOperations(ports.ClusterAuthority, false)}).NewHandler()
	var lost, lostCreate, legacy atomic.Bool
	var inputPosts atomic.Int32
	var afterHealth atomic.Pointer[func()]
	remote.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/inputs") {
			inputPosts.Add(1)
		}
		if legacy.Load() && r.URL.Path == "/health" {
			r.Header.Del(sources.ControlSourceHeader)
		}
		key := r.Header.Get("Idempotency-Key")
		if key == "lost-stop" && lost.CompareAndSwap(false, true) ||
			key == "lost-create" && lostCreate.CompareAndSwap(false, true) {
			backend.ServeHTTP(httptest.NewRecorder(), r)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		if after := afterHealth.Swap(nil); after != nil && r.URL.Path == "/health" {
			recorded := httptest.NewRecorder()
			backend.ServeHTTP(recorded, r)
			(*after)()
			for key, values := range recorded.Header() {
				w.Header()[key] = values
			}
			w.WriteHeader(recorded.Code)
			_, _ = w.Write(recorded.Body.Bytes())
			return
		}
		backend.ServeHTTP(w, r)
	})
	remote.StartTLS()
	ca := filepath.Join(f.root, "controller.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: remote.Certificate().Raw}), 0600))
	t.Setenv("ATO_SERVER_TOKEN_UNIFIED_TEST", remotePrincipal.Token)
	registry := filepath.Join(f.root, "sources.json")
	must(t, os.WriteFile(registry, []byte(jsonText(t, map[string]any{"local": "desk", "clusters": []any{map[string]any{
		"id": "team", "origin": remote.URL, "ca_file": ca, "token_env": "ATO_SERVER_TOKEN_UNIFIED_TEST",
	}}})), 0600))
	t.Setenv("ATO_SOURCES_FILE", registry)
	operator.TaskSources = &auth.TaskSources{Local: "desk", Clusters: []auth.TaskCluster{
		{ID: "team", Origin: remote.URL, Client: remote.Client(), Token: remotePrincipal.Token},
	}}
	f.cfg.Principals[operator.Name] = operator
	f.cfg.ExecutionBoardEnabled, f.cfg.ExecutionBoardActions = true, true
	f.cfg.AllowedOrigins = map[string]bool{"https://fixture.invalid": true}
	localConfig := auth.NewConfigStore(f.cfg)
	h := (&rest.Service{ConfigSource: localConfig.Current, Gateway: f.gw, Ops: catalog.LocalOperations, MCPPath: "/mcp"}).NewHandler()

	run := func(want ports.ErrorCode, hasLocal bool, args ...string) envelope.Result {
		t.Helper()
		var out, stderr bytes.Buffer
		opts := cli.Options{Out: &out, Err: &stderr}
		if hasLocal {
			opts.Gateway, opts.Host = f.gw, &host.Services{App: f.app, Queries: f.queries}
		}
		exit := cli.Run(f.ctx, opts, args)
		reply := decode[envelope.Result](t, out.Bytes())
		requireReply(t, reply, want)
		if (exit == 0) != reply.OK {
			t.Fatalf("cli %v exit %d: %s", args, exit, stderr.String())
		}
		return reply
	}
	post := func(want ports.ErrorCode, path string, key string, args map[string]any) envelope.Result {
		t.Helper()
		result := replyFrom(t, h, request(f.ctx, http.MethodPost, "/api/v1/"+path, jsonText(t, args), key))
		requireReply(t, result, want)
		return result
	}

	specPath := filepath.Join(f.root, "parent.json")
	must(t, os.WriteFile(specPath, []byte(workflowServiceSpec), 0600))
	localReply := run("", true, "run", "--repo", "@demo", "--spec", specPath, "--request-id", "local-submit")
	localID := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, localReply.Data).ID
	_, err := local.Parent(f.ctx, localID)
	must(t, err)
	if a.admitted("local-submit").intent.Key != "" {
		t.Fatal("native submission reached the controller")
	}
	inventory := run("", false, "nodes")
	if !strings.Contains(string(inventory.Data), `"node_ref":"team:east"`) {
		t.Fatalf("missing qualified node: %s", inventory.Data)
	}
	spec := decode[map[string]any](t, []byte(workflowServiceSpec))
	preview := run("", false, "project", "validate", "--repo", "@demo", "--spec", specPath, "--node", "team:east")
	if !strings.Contains(string(preview.Data), `"base_commit":"0000000000000000000000000000000000000001"`) ||
		!strings.Contains(string(preview.Data), `"execution_node_id":"east"`) {
		t.Fatalf("preflight didn't pin base and node: %s", preview.Data)
	}
	run(ports.ErrUsage, false, "run", "--repo", "@demo", "--spec", specPath, "--node", "team:east", "--node", "team:west",
		"--request-id", "mixed-node")
	parentReply := run("", false, "run", "--repo", "@demo", "--spec", specPath, "--node", "team:east", "--request-id", "remote-parent")
	placed := a.admitted("remote-parent").parent
	if placed == nil || !strings.Contains(string(parentReply.Data), "team:"+string(placed.Task.ID)) ||
		*placed.Definition.Integration != "east" || *placed.Definition.FinalExecution != "east" ||
		*placed.Definition.Children[0].Execution != "east" || placed.Definition.Spec.Base != "0000000000000000000000000000000000000001" {
		t.Fatalf("incorrect parent admission: %+v, %s", placed, parentReply.Data)
	}
	delete(spec, "children")
	delete(spec, "max_parallel")
	args := map[string]any{"repo": "demo", "node": "team:east", "spec": spec, "request_id": "remote-submit"}
	submitted := workflowMCP(t, f, h, "ato_submit", args)
	requireReply(t, submitted, "")
	id := a.admitted("remote-submit").receipt.Task.ID
	if id == "" || !strings.Contains(string(submitted.Data), "team:"+string(id)) {
		t.Fatalf("wrong remote submission: %s", submitted.Data)
	}
	replay := workflowMCP(t, f, h, "ato_submit", args)
	requireReply(t, replay, "")
	if id != a.admitted("remote-submit").receipt.Task.ID || !bytes.Equal(submitted.Data, replay.Data) {
		t.Fatalf("submission replay changed outcome: %s", replay.Data)
	}
	run("", false, "status", "team:"+string(id))
	trace := run("", false, "trace", "team:"+string(id))
	if !strings.Contains(string(trace.Data), "team:"+string(id)) || !strings.Contains(string(trace.Data), "fixture_observation") {
		t.Fatalf("trace came from the wrong authority: %s", trace.Data)
	}
	legacy.Store(true)
	run(ports.ErrUnsupportedCapability, false, "run", "--repo", "@demo", "--spec", specPath, "--node", "team:east", "--request-id", "legacy")
	legacy.Store(false)
	a.offline.Store(true)
	post(ports.ErrNodeUnavailable, "tasks", "offline-submit", map[string]any{"repo": "demo", "node": "team:east", "spec": spec})
	a.offline.Store(false)
	a.changed.Store(true)
	post(ports.ErrBindingChanged, "tasks", "wrong-peer", map[string]any{"repo": "demo", "node": "team:east", "spec": spec})
	a.changed.Store(false)
	post(ports.ErrUsage, "tasks/"+string(id)+"/stop", "ambiguous", map[string]any{})
	post(ports.ErrUsage, "tasks/team:"+string(id)+"/stop", "mixed", map[string]any{"source": "desk"})
	run(ports.ErrUsage, false, "stop", "team:"+string(id), "--task-id", "desk:"+string(id), "--request-id", "mixed-target")
	post(ports.ErrNotFound, "tasks/desk:"+string(id)+"/stop", "wrong-source", map[string]any{})
	f.seed(t, taskOne, runOne, f.repo)
	fixtureSQL(t, f, "UPDATE tasks SET origin_kind='cluster' WHERE id=?", taskOne)
	post(ports.ErrNotFound, "tasks/desk:"+string(taskOne)+"/stop", "replica-stop", map[string]any{})

	downgrade := func() {
		next := localConfig.Current()
		p := operator
		p.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
		next.Principals = map[ports.PrincipalID]auth.Principal{p.Name: p}
		localConfig.Swap(next)
	}
	afterHealth.Store(&downgrade)
	post(ports.ErrStaleRequest, "tasks/team:"+string(id)+"/stop", "revoked-during-route", map[string]any{})
	localConfig.Swap(f.cfg)
	denied := remotePrincipal
	denied.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	cfg.Principals = map[ports.PrincipalID]auth.Principal{operator.Name: denied}
	remoteConfig.Swap(cfg)
	post(ports.ErrForbidden, "tasks/team:"+string(id)+"/stop", "revoked", map[string]any{})
	cfg.Principals = map[ports.PrincipalID]auth.Principal{operator.Name: remotePrincipal}
	remoteConfig.Swap(cfg)
	browser := controlBrowser(t, h, operator)
	t.Run("browser creation permissions", func(t *testing.T) {
		checkUnifiedBrowserCreation(t, f, a, local, localConfig, remoteConfig, cfg, browser, spec)
	})
	t.Run("remote material and receipt policy", func(t *testing.T) {
		checkUnifiedRemoteWrites(t, f, a, remoteConfig, cfg, remotePrincipal, &inputPosts, post, id, placed)
	})
	beforeStop, err := a.ClusterTask(f.ctx, id)
	must(t, err)
	lostReply := browser("tasks/"+string(id)+"/stop", "lost-stop", map[string]any{"source": "team"})
	requireReply(t, lostReply, ports.ErrRequestUnresolved)
	if !strings.Contains(string(lostReply.Data), "lost-stop") || a.admitted("lost-stop").receipt.Command.ID == "" {
		t.Fatalf("unknown outcome lacks a reconciliation key or admitted command: %+v", lostReply)
	}
	saved := post("", "tasks/team:"+string(id)+"/stop", "lost-stop", map[string]any{})
	if receipt := decode[ports.ControlReceipt](t, saved.Data); receipt.Command == nil || *receipt.Command != a.admitted("lost-stop").receipt.Command.ID {
		t.Fatalf("stop replay lost the original command: %s", saved.Data)
	}
	afterStop, err := a.ClusterTask(f.ctx, id)
	must(t, err)
	if afterStop.Version != beforeStop.Version+1 {
		t.Fatalf("stop replay changed the control version twice: before=%d after=%d", beforeStop.Version, afterStop.Version)
	}

	t.Run("creation reconciles on its pinned controller", func(t *testing.T) {
		args := map[string]any{"repo": "demo", "node": "team:east", "spec": spec}
		first := browser("board/tasks", "lost-create", args)
		requireReply(t, first, ports.ErrRequestUnresolved)
		expect := map[string]string{"task_source": "team", "node_ref": "team:east", "request_id": "lost-create"}
		if !bytes.Equal(first.Data, []byte(jsonText(t, expect))) {
			t.Fatalf("lost creation did not report its exact binding: %s", first.Data)
		}
		id := a.admitted("lost-create").receipt.Task.ID
		replay := browser("board/tasks", "lost-create", args)
		requireReply(t, replay, "")
		if id == "" || decode[map[string]any](t, replay.Data)["task_id"] != string(id) {
			t.Fatalf("replayed creation lost the original task: %s", replay.Data)
		}
		var wrongRequests atomic.Int32
		replacement := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wrongRequests.Add(1)
			http.Error(w, "unexpected controller", http.StatusTeapot)
		}))
		defer replacement.Close()
		replaced := f.cfg
		other := operator
		other.TaskSources = &auth.TaskSources{Local: "desk", Clusters: []auth.TaskCluster{
			{ID: "other", Origin: replacement.URL, Client: replacement.Client(), Token: remotePrincipal.Token},
		}}
		replaced.Principals = map[ports.PrincipalID]auth.Principal{other.Name: other}
		localConfig.Swap(replaced)
		defer localConfig.Swap(f.cfg)
		requireReply(t, browser("board/tasks", "lost-create", args), ports.ErrNotFound)
		if wrongRequests.Load() != 0 {
			t.Fatal("pinned retry contacted the replacement controller")
		}
	})
	remote.Close()
	post(ports.ErrNodeUnavailable, "tasks", "offline-controller", map[string]any{"repo": "demo", "node": "team:east", "spec": spec})
	if a.admitted("mixed-node").intent.Key != "" || a.admitted("mixed-target").intent.Key != "" || a.admitted("legacy").intent.Key != "" || a.admitted("offline-submit").intent.Key != "" || a.admitted("wrong-peer").intent.Key != "" ||
		a.admitted("revoked").intent.Key != "" || a.admitted("revoked-during-route").intent.Key != "" ||
		a.admitted("offline-controller").intent.Key != "" {
		t.Fatal("rejected controls entered the original ledger")
	}
	row, err := a.ClusterTask(f.ctx, id)
	must(t, err)
	if row.Desired != "stop" {
		t.Fatalf("remote stop was not durable: %+v", row)
	}
}

func noUnifiedLocalRequest(t *testing.T, f *localFixture, key ports.RequestKey, op ports.Operation) {
	t.Helper()
	record, err := f.journal.FindRequest(f.ctx, ports.RequestIntent{Key: key, Operation: op,
		Caller: ports.Caller{Principal: "fixture"}, Digest: contract.SHA256([]byte("absent"))})
	if err != nil || record != nil {
		t.Fatalf("request %s left a local journal record: %v", key, err)
	}
}

func checkUnifiedBrowserCreation(t *testing.T, f *localFixture, remote *controlAuthority, local *sqlite.Parents,
	entryCfg, originalCfg *auth.ConfigStore, original auth.Config, browser func(string, string, map[string]any) envelope.Result, spec map[string]any) {
	args := map[string]any{"repo": "demo", "node": "team:east", "spec": spec}
	for label, path := range map[string]string{"board": "board/tasks", "collaboration": "tasks"} {
		t.Run(label, func(t *testing.T) {
			key := "browser-allow-" + label
			requireReply(t, browser(path, key, args), "")
			if remote.admitted(ports.RequestKey(key)).receipt.Task.ID == "" {
				t.Fatal("authorized remote browser creation did not reach team")
			}
			beforeLocal, err := f.store.Tasks(f.ctx, nil)
			must(t, err)
			remote.mu.Lock()
			beforeRemote, beforeRequests := len(remote.tasks), len(remote.requests)
			remote.mu.Unlock()

			entryDisabled := f.cfg
			entryDisabled.ExecutionBoardActions = false
			entryCfg.Swap(entryDisabled)
			requireReply(t, browser(path, "entry-disabled-"+label, args), ports.ErrForbidden)
			entryCfg.Swap(f.cfg)

			originalDisabled := original
			originalDisabled.ExecutionBoardActions = false
			originalCfg.Swap(originalDisabled)
			requireReply(t, browser(path, "original-disabled-"+label, args), ports.ErrForbidden)
			originalCfg.Swap(original)

			noUnifiedLocalRequest(t, f, ports.RequestKey("entry-disabled-"+label), ports.OpSubmit)
			noUnifiedLocalRequest(t, f, ports.RequestKey("original-disabled-"+label), ports.OpSubmit)
			afterLocal, err := f.store.Tasks(f.ctx, nil)
			must(t, err)
			remote.mu.Lock()
			afterRemote, afterRequests := len(remote.tasks), len(remote.requests)
			remote.mu.Unlock()
			if len(afterLocal) != len(beforeLocal) || afterRemote != beforeRemote || afterRequests != beforeRequests {
				t.Fatal("disabled browser submission created a task or business request")
			}
		})
	}
	entryDisabled := f.cfg
	entryDisabled.ExecutionBoardActions = false
	entryCfg.Swap(entryDisabled)
	defer entryCfg.Swap(f.cfg)
	parentSpec := decode[map[string]any](t, []byte(workflowServiceSpec))
	reply := browser("tasks", "legacy-local-create", map[string]any{"repo": "demo", "spec": parentSpec})
	requireReply(t, reply, "")
	saved := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, reply.Data)
	_, err := local.Parent(f.ctx, saved.ID)
	must(t, err)
	if remote.admitted("legacy-local-create").intent.Key != "" {
		t.Fatal("native collaboration creation reached the controller")
	}
}

func testUnifiedLocalPreflightPolicy(t *testing.T) {
	for _, kind := range []string{"standalone", "parent"} {
		t.Run(kind, func(t *testing.T) {
			f := newLocal(t)
			parents := workflowService(t, f)
			p := f.cfg.Principals["fixture"]
			p.TaskSources = &auth.TaskSources{Local: "desk"}
			f.cfg.Principals[p.Name] = p
			cfg := auth.NewConfigStore(f.cfg)
			h := (&rest.Service{ConfigSource: cfg.Current, Gateway: f.gw, Ops: catalog.LocalOperations}).NewHandler()
			spec := decode[map[string]any](t, []byte(workflowServiceSpec))
			if kind == "standalone" {
				delete(spec, "children")
				delete(spec, "max_parallel")
			}
			trees := &fixtureWorktrees{root: f.root}
			f.app.Worktrees = trees
			launches := 0
			f.app.Launcher = launchFunc{launch: func(_ context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
				launches++
				f.claim(t, prep.Task.ID, prep.RunID)
				return ports.LaunchReceipt{State: ports.EffectApplied}, nil
			}}
			var revoke bool
			var checks int
			f.app.Preflight = func(context.Context, ports.FrozenSpec) error {
				checks++
				if revoke {
					next := f.cfg
					reader := p
					reader.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
					next.Principals = map[ports.PrincipalID]auth.Principal{p.Name: reader}
					cfg.Swap(next)
				}
				return nil
			}
			body := jsonText(t, map[string]any{"repo": "demo", "source": "desk", "spec": spec})
			post := func(key string) envelope.Result {
				return replyFrom(t, h, request(f.ctx, http.MethodPost, "/api/v1/tasks", body, key))
			}
			original := post("still-authorized")
			requireReply(t, original, "")
			replay := post("still-authorized")
			requireReply(t, replay, "")
			rows, err := f.store.Tasks(f.ctx, nil)
			must(t, err)
			roots, err := parents.LocalParentIDs(f.ctx)
			must(t, err)
			if checks == 0 || !bytes.Equal(original.Data, replay.Data) || len(rows)+len(roots) != 1 ||
				kind == "standalone" && (trees.creates != 1 || launches != 1) {
				t.Fatalf("authorized replay changed admission: rows=%d roots=%d creates=%d launches=%d", len(rows), len(roots), trees.creates, launches)
			}
			beforeChecks, beforeTrees, beforeLaunches := checks, trees.creates, launches
			revoke = true
			requireReply(t, post("revoked-in-preflight"), ports.ErrStaleRequest)
			noUnifiedLocalRequest(t, f, "revoked-in-preflight", ports.OpSubmit)
			afterRows, err := f.store.Tasks(f.ctx, nil)
			must(t, err)
			afterRoots, err := parents.LocalParentIDs(f.ctx)
			must(t, err)
			if checks <= beforeChecks || len(afterRows) != len(rows) || len(afterRoots) != len(roots) {
				t.Fatal("revoked preflight submitted a task")
			}
			if trees.creates != beforeTrees {
				t.Fatal("revoked preflight created a worktree")
			}
			if launches != beforeLaunches {
				t.Fatal("revoked preflight started a worker")
			}
			pending, err := f.journal.UnresolvedRequests(f.ctx)
			must(t, err)
			if len(pending) != 0 {
				t.Fatal("revoked preflight left a reservation")
			}
		})
	}
}

func checkUnifiedRemoteWrites(t *testing.T, f *localFixture, a *controlAuthority, cfg *auth.ConfigStore, original auth.Config,
	p auth.Principal, posts *atomic.Int32, post func(ports.ErrorCode, string, string, map[string]any) envelope.Result, id ports.TaskID, root *ports.ParentSnapshot) {
	standalonePath := "tasks/team:" + string(id) + "/inputs"
	parentPath := "tasks/team:" + string(root.Task.ID)
	member := root.Children[0].Task.ID
	receipt := "receipt-" + strings.Repeat("1", 64)
	legal := map[string]any{"text": "A synthetic input."}
	ack := func(cursor int) map[string]any {
		return map[string]any{"cursor": cursor, "consumer": "fixture-consumer", "receipt_id": receipt}
	}
	for _, tc := range []struct {
		name, path string
		id         ports.TaskID
		lookups    int
		old, next  map[string]any
	}{
		{"standalone", standalonePath, id, 4, legal, legal},
		{"parent", parentPath + "/inputs", root.Task.ID, 3, legal, legal},
		{"member", parentPath + "/inputs", root.Task.ID, 3,
			map[string]any{"child_task_id": member, "text": "A synthetic input."},
			map[string]any{"child_task_id": member, "text": "A synthetic input."}},
		{"receipt", parentPath + "/receipts/ack", root.Task.ID, 3, ack(1), ack(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeKey, revokedKey := "valid-"+tc.name, "revoked-"+tc.name
			post("", tc.path, beforeKey, tc.old)
			var calls atomic.Int32
			rotate := func(taskID ports.TaskID) {
				if taskID == tc.id && calls.Add(1) == int32(tc.lookups) {
					next, rotated := original, p
					rotated.Token += "-rotated"
					next.Principals = map[ports.PrincipalID]auth.Principal{p.Name: rotated}
					cfg.Swap(next)
				}
			}
			a.onLookup.Store(&rotate)
			post(ports.ErrStaleRequest, tc.path, revokedKey, tc.next)
			a.onLookup.Store(nil)
			cfg.Swap(original)
			a.mu.Lock()
			stored, rejected, position := a.inputs[ports.RequestKey(beforeKey)], a.inputs[ports.RequestKey(revokedKey)], a.position
			a.mu.Unlock()
			if calls.Load() != int32(tc.lookups) {
				t.Fatal("token rotation did not occur during the expected target query")
			}
			if tc.name == "receipt" {
				if position.ParentID != root.Task.ID || position.Cursor != 1 {
					t.Fatalf("revocation changed the receipt position: %+v", position)
				}
			} else {
				expected := tc.id
				if tc.name == "member" {
					expected = member
				}
				if stored.TaskID != expected || stored.Revision != 1 || rejected.Revision != 0 || a.admitted(ports.RequestKey(revokedKey)).intent.Key != "" {
					t.Fatalf("revocation changed the input ledger: stored=%+v rejected=%+v", stored, rejected)
				}
			}
		})
	}

	t.Run("entry credential is filtered before forwarding", func(t *testing.T) {
		protected := []byte("synthetic entry material protection value")
		f.app.RejectMaterial = func(raw []byte) bool { return bytes.Contains(raw, protected) }
		defer func() { f.app.RejectMaterial = func([]byte) bool { return false } }()
		sent := posts.Load()
		post(ports.ErrInvalidEvidence, standalonePath, "protected-entry", map[string]any{"text": string(protected)})
		if posts.Load() != sent {
			t.Fatal("entry credential was transmitted to the original authority")
		}
		noUnifiedLocalRequest(t, f, "protected-entry", ports.OpInputAdd)
		localInputs, err := f.store.StoredInputs(f.ctx, taskOne)
		must(t, err)
		a.mu.Lock()
		protectedRecord, before := a.inputs["protected-entry"], len(a.inputs)
		a.mu.Unlock()
		if len(localInputs) != 0 || protectedRecord.Revision != 0 {
			t.Fatal("protected material advanced an input ledger")
		}
		first := post("", standalonePath, "plain-entry", legal)
		replay := post("", standalonePath, "plain-entry", legal)
		a.mu.Lock()
		plainRecord, after := a.inputs["plain-entry"], len(a.inputs)
		a.mu.Unlock()
		if !bytes.Equal(first.Data, replay.Data) || plainRecord.Revision != 2 || plainRecord.TaskID != id || after != before+1 {
			t.Fatal("legal material replay changed the original revision")
		}
	})
}

type controlTraceNode struct{ *cluster.Node }

func (n controlTraceNode) Evidence(ctx context.Context, b ports.NodeBinding, q ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	if q.Operation == ports.OpTrace && b == n.Binding {
		return ports.NodeEvidence{Trace: &ports.TraceView{TaskID: q.TaskID,
			Events: []ports.Event{{Kind: "fixture_observation"}}}}, nil
	}
	return ports.NodeEvidence{}, contract.Error(ports.ErrNodeUnavailable, nil)
}

func controlBrowser(t *testing.T, h http.Handler, p auth.Principal) func(string, string, map[string]any) envelope.Result {
	t.Helper()
	const origin = "https://fixture.invalid"
	login := httptest.NewRequest(http.MethodPost, origin+"/workbench/board/",
		strings.NewReader(url.Values{"credential": {p.Token}, "action": {"login"}}.Encode()))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	login.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, login)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("workbench sign-in failed: %d", w.Code)
	}
	return func(path, key string, args map[string]any) envelope.Result {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, origin+"/workbench/api/v1/"+path, strings.NewReader(jsonText(t, args)))
		r.AddCookie(cookies[0])
		r.Header.Set("Origin", origin)
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("Content-Type", "application/json")
		return replyFrom(t, h, r)
	}
}

func configureUnifiedLocalParent(g *gitWorkflowFixture) auth.Principal {
	trust := host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	g.gw.Backend.Authorizer, g.app.Authorization, g.queries.Auth = trust, trust, trust
	commands := &application.ParentCommands{Local: g.app, Engine: g.engine, Service: parent.Service{Authority: g.authority, Auth: trust}}
	g.app.Parent, g.queries.Parent = commands, commands
	p := g.cfg.Principals["fixture"]
	p.Personal, p.TaskSources = true, &auth.TaskSources{Local: "desk"}
	g.cfg.Principals[p.Name] = p
	g.cfg.ExecutionBoardEnabled, g.cfg.ExecutionBoardActions = true, true
	g.cfg.AllowedOrigins = map[string]bool{"https://fixture.invalid": true}
	return p
}

func testUnifiedParentControls(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "reviewed"}, {name: "dependent", deps: []string{"reviewed"}}}, false)
	p := configureUnifiedLocalParent(g)
	h := g.handler()
	browser := controlBrowser(t, h, p)
	g.tick(t)
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(context.Context, ports.WorkerRequest) (ports.WorkerResult, error) {
		return ports.WorkerResult{Status: ports.WorkerNeedsInput, Reported: true, Summary: "Review budget required", Blocker: "review budget"}, nil
	})
	g.finish(t, "reviewed")
	waiting := g.tick(t)
	child := waiting.Children[0]
	if child.RunID == nil || child.State != "waiting_input" {
		t.Fatalf("fixture child did not enter waiting_input: %s", waiting.Document)
	}
	fixtureSQL(t, g.localFixture, "UPDATE questions SET state='superseded' WHERE task_id=? AND state='open'", child.Task.ID)
	q, err := g.store.OpenQuestion(g.ctx, ports.Question{TaskID: child.Task.ID, RunID: child.RunID, Kind: ports.ReviewBudgetQuestion,
		Text: "Grant more review rounds?", Reason: "REVIEW_CHANGES_REQUESTED"}, nil)
	must(t, err)
	if q.Occurrence == nil {
		t.Fatal("missing stored review budget occurrence")
	}
	parentPath := "tasks/" + string(waiting.Task.ID)
	answerPath := parentPath + "/questions/" + string(q.ID) + "/answer"
	args := map[string]any{"source": "desk", "child_task_id": child.Task.ID, "occurrence_id": q.Occurrence.ID, "answer": "2"}
	wrong := *q.Occurrence
	wrong.RunID = pointer(runTwo)
	args["occurrence_id"] = task.BindDecision(wrong).ID
	requireReply(t, browser(answerPath, "old-answer", args), ports.ErrStaleRequest)
	args["occurrence_id"], args["child_task_id"] = q.Occurrence.ID, "team:"+string(child.Task.ID)
	requireReply(t, browser(answerPath, "mixed-answer", args), ports.ErrUsage)
	args["child_task_id"] = waiting.Final.Task.ID
	requireReply(t, browser(answerPath, "wrong-member", args), ports.ErrNotFound)
	args["child_task_id"] = child.Task.ID

	resumePath := parentPath + "/resume"
	resume := map[string]any{"source": "desk", "expected_binding": map[string]any{"run_id": nil, "generation": nil, "control_epoch": waiting.Epoch}}
	requireReply(t, browser(resumePath, "premature-resume", resume), ports.ErrNotResumable)
	answered := browser(answerPath, "budget-answer", args)
	requireReply(t, answered, "")
	replay := browser(answerPath, "budget-answer", args)
	requireReply(t, replay, "")
	if !bytes.Equal(answered.Data, replay.Data) {
		t.Fatalf("answer changed on replay: %s", replay.Data)
	}
	current, err := g.store.Question(g.ctx, q.ID)
	must(t, err)
	if current.State != "answered" || current.Answer == nil || *current.Answer != "2" || current.Decision == nil {
		t.Fatalf("review decision was not committed: %+v", current)
	}
	read := replyFrom(t, h, request(g.ctx, http.MethodGet, "/api/v1/tasks/desk:"+string(waiting.Task.ID)+"/decisions/"+q.Occurrence.ID+
		"?child_task_id="+string(child.Task.ID), "", ""))
	requireReply(t, read, "")
	if receipt := decode[ports.DecisionReceipt](t, read.Data); receipt.ID != current.Decision.ID || receipt.Occurrence.TaskID != child.Task.ID {
		t.Fatalf("decision reconciliation crossed targets: %s", read.Data)
	}
	stale := map[string]any{"source": "desk", "child_task_id": child.Task.ID, "expected_binding": map[string]any{
		"run_id": child.RunID, "generation": child.Generation + 1, "control_epoch": waiting.Epoch,
	}}
	requireReply(t, browser(resumePath, "old-resume", stale), ports.ErrStaleRequest)
	requireReply(t, browser(resumePath, "budget-resume", resume), "")
	requireReply(t, browser(resumePath, "budget-resume", resume), "")
	next, err := g.authority.Parent(g.ctx, waiting.Task.ID)
	must(t, err)
	if next.Children[0].State != "retry_pending" || next.Children[1].RunID != nil {
		t.Fatalf("parent did not preserve the selected dependency boundary: %s", next.Document)
	}
	requireReply(t, browser(parentPath+"/stop", "member-stop", map[string]any{"source": "desk", "child_task_id": child.Task.ID}), ports.ErrParentTaskControl)
	requireReply(t, browser(parentPath+"/stop", "parent-stop", map[string]any{"source": "desk"}), "")
	requireReply(t, browser(parentPath+"/stop", "parent-stop", map[string]any{"source": "desk"}), "")
	next, err = g.authority.Parent(g.ctx, waiting.Task.ID)
	must(t, err)
	if !next.Stop || next.Epoch != waiting.Epoch+1 {
		t.Fatalf("STOP replay changed the parent fence: stop=%v, epoch=%d", next.Stop, next.Epoch)
	}
}

func testUnifiedApproval(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "product", manual: true}}, false)
	p := configureUnifiedLocalParent(g)
	g.tick(t)
	g.finish(t, "product")
	ready := g.tick(t)
	ch := ready.Children[0]
	if ch.Artifact == nil || ch.RunID == nil || ch.Manifest == nil {
		t.Fatalf("fixture is missing the current product: %s", ready.Document)
	}
	bot := p
	bot.Name, bot.Token = "bot", "synthetic-control-token"
	bot.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}
	g.cfg.Principals[bot.Name] = bot
	h := g.handler()
	args := map[string]any{"task_id": "desk:" + string(ready.Task.ID), "child_task_id": "desk:" + string(ch.Task.ID),
		"run_id": *ch.RunID, "generation": ch.Generation, "input_sha256": ch.Manifest.Digest,
		"product_id": ch.Artifact.ProductID, "evidence": "Inspected the current product", "request_id": "approve-current"}
	send := func(p auth.Principal, want ports.ErrorCode) envelope.Result {
		t.Helper()
		payload := jsonText(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "ato_accept", "arguments": args}})
		r := request(g.ctx, http.MethodPost, "/mcp", payload, "")
		r.Header.Set("Authorization", "Bearer "+p.Token)
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		// A tool outside the principal's profile is absent in MCP.
		if want == ports.ErrForbidden && strings.Contains(w.Body.String(), `"error"`) &&
			!strings.Contains(w.Body.String(), `"content"`) && !strings.Contains(w.Body.String(), `"result"`) {
			return envelope.Fail(want, "", nil)
		}
		mcp := decode[struct {
			Result struct{ Content []struct{ Text string } }
		}](t, w.Body.Bytes())
		if len(mcp.Result.Content) != 1 {
			t.Fatalf("bad MCP approval response: %s", w.Body)
		}
		rp := decode[envelope.Result](t, []byte(mcp.Result.Content[0].Text))
		requireReply(t, rp, want)
		return rp
	}
	send(bot, ports.ErrForbidden)
	args["product_id"] = "product-" + strings.Repeat("0", 64)
	send(p, ports.ErrProductChanged)
	args["product_id"] = ch.Artifact.ProductID
	args["generation"] = ch.Generation + 1
	send(p, ports.ErrProductChanged)
	args["generation"] = ch.Generation
	first := send(p, "")
	second := send(p, "")
	if !bytes.Equal(first.Data, second.Data) {
		t.Fatalf("approval changed on replay: %s", second.Data)
	}
	current, err := g.authority.Parent(g.ctx, ready.Task.ID)
	must(t, err)
	occurrence := task.MemberDecision(ch.Task.ID, ports.AcceptanceBinding{ProductID: ch.Artifact.ProductID,
		RunID: *ch.RunID, Generation: ch.Generation, InputSHA256: ch.Manifest.Digest})
	decision, ok := parent.ReadMemberDecision(current.Children[0], occurrence.ID)
	if !ok || decision.Actor != p.Name {
		t.Fatalf("approval was not committed to the original parent: %s", current.Document)
	}
}
