package integrationtests

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

// Hold the real TLS response after the execution site has finished its
// work and before the controller receives the validation or evidence.
type policyRPC struct {
	http.RoundTripper
	pending atomic.Pointer[policyCut]
}
type policyCut struct {
	operation string
	revoke    func()
}

func (p *policyRPC) RoundTrip(r *http.Request) (*http.Response, error) {
	cut := p.pending.Load()
	resp, err := p.RoundTripper.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusOK && cut != nil && r.GetBody != nil {
		body, e := r.GetBody()
		if e == nil {
			defer body.Close()
			var msg struct{ Operation string }
			if json.NewDecoder(body).Decode(&msg) == nil && msg.Operation == cut.operation && p.pending.CompareAndSwap(cut, nil) {
				cut.revoke()
			}
		}
	}
	return resp, err
}

// For in-process writes arm a live reload after the gateway authorization.
// The first service check validates the frozen request and the next check
// occurs before the admission transaction commits. All data access and
// validation use the deployed service.
type revokingCommands struct {
	ports.TaskCommands
	revoke func()
}

func (c revokingCommands) policy(ctx context.Context) context.Context {
	checked := false
	return contract.WithWritePolicy(ctx, func(ctx context.Context) bool {
		if checked {
			c.revoke()
		}
		checked = true
		return auth.PolicyCurrent(ctx)
	})
}
func (c revokingCommands) Submit(ctx context.Context, who ports.Caller, q ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	return c.TaskCommands.Submit(c.policy(ctx), who, q)
}
func (c revokingCommands) Stop(ctx context.Context, who ports.Caller, q ports.Mutation) (ports.ControlReceipt, error) {
	return c.TaskCommands.Stop(c.policy(ctx), who, q)
}
func (c revokingCommands) InputAdd(ctx context.Context, who ports.Caller, q ports.InputAddRequest) (ports.InputRecord, error) {
	return c.TaskCommands.InputAdd(c.policy(ctx), who, q)
}
func (c revokingCommands) ReceiptAck(ctx context.Context, who ports.Caller, q ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	return c.TaskCommands.ReceiptAck(c.policy(ctx), who, q)
}

func entryPolicyRaces(t *testing.T, f entrySurfaces, store *auth.ConfigStore, cfg auth.Config, local, network, remote, workspace ports.TaskID, placed, base map[string]any, peer *policyRPC) ports.TaskID {
	t.Helper()
	f.t = t
	s := f.options.Host
	user := cfg.Principals["fixture"]
	restore := func() { store.Swap(cfg) }
	defer restore()
	// All effects and responses are still provided by the real service.
	// Only the point at which the operator reloads policy is controlled.
	race := func(label string, point string, edit func(*auth.Principal), call func(entrySurfaces) envelope.Result) {
		t.Helper()
		restore()
		next := cfg
		p := user
		if edit != nil {
			edit(&p)
			next.Principals = map[ports.PrincipalID]auth.Principal{p.Name: p}
		} else {
			next.Principals = map[ports.PrincipalID]auth.Principal{}
		}
		fired := false
		swap := func() {
			if !fired {
				fired = true
				store.Swap(next)
			}
		}
		g := *s.Gateway
		open := g.Backend.OpenTasks
		g.Backend.OpenTasks = func(ctx context.Context, c ports.Caller, op ports.Operation, args map[string]any) (gateway.Backend, func() error, error) {
			b, closeNode, e := open(ctx, c, op, args)
			if e != nil || closeNode == nil {
				return b, closeNode, e
			}
			switch point {
			case "commit":
				b.Commands = revokingCommands{b.Commands, swap}
			case "release":
				return b, func() error {
					e := closeNode()
					swap()
					return e
				}, nil
			default:
				peer.pending.Store(&policyCut{point, swap})
			}
			return b, closeNode, nil
		}
		surface := f
		surface.handler = (&rest.Service{ConfigSource: store.Current, Gateway: &g, Ops: catalog.ServerOperations(ports.LocalAuthority, false), MCPPath: "/mcp"}).NewHandler()
		defer peer.pending.Store(nil)
		got := call(surface)
		if !fired || got.OK || got.Error == nil || got.Error.Code != ports.ErrStaleRequest || len(got.Data) != 0 && string(got.Data) != "null" || got.Error.TaskID != nil {
			t.Fatalf("%s crossed live authorization boundary: swapped=%t result=%+v", label, fired, got)
		}
		restore()
	}
	dropRepo := func(p *auth.Principal) { p.Repos = nil }
	dropSite := func(p *auth.Principal) { p.NodeGrants = nil }
	dropWorkspace := func(p *auth.Principal) { p.TaskWorkspaces = false }
	rotate := func(p *auth.Principal) { p.Token = fixturePrincipalToken + "-replacement" }
	path := func(id ports.TaskID) string { return "tasks/" + string(id) }
	read := func(route string) func(entrySurfaces) envelope.Result {
		return func(v entrySurfaces) envelope.Result { return v.rest("GET", route, nil, "") }
	}
	tool := func(name string, args map[string]any) func(entrySurfaces) envelope.Result {
		return func(v entrySurfaces) envelope.Result { return v.tool(name, args) }
	}
	check := func(name string, deny func(*auth.Principal), do func(entrySurfaces) envelope.Result) {
		t.Helper()
		if res := do(f); !res.OK {
			t.Fatalf("%s missing authorized baseline: %v", name, res.Error)
		}
		race(name, "release", deny, do)
	}
	page := decode[struct {
		Next string `json:"next_cursor"`
	}](t, f.ok(f.rest("GET", "tasks?limit=1", nil, "")))
	if page.Next == "" {
		t.Fatal("missing continuation")
	}
	check("REST list", dropRepo, read("tasks?limit=1"))
	check("MCP page", dropSite, tool("list", map[string]any{"cursor": page.Next, "limit": 1}))
	race("REST remote RPC", "evidence", dropSite, read(path(remote)))
	race("MCP remote RPC", "evidence", dropSite, tool("status", map[string]any{"task_id": string(remote)}))
	check("REST remote detail", dropSite, read(path(remote)))
	check("MCP remote detail", dropSite, tool("status", map[string]any{"task_id": string(remote)}))
	check("workspace", dropWorkspace, read(path(workspace)))
	for _, suffix := range []string{"/trace", "/diff?stat=true", "/reviews", "/evidence?section=trace&limit=1"} {
		check(suffix, dropRepo, read(path(network)+suffix))
	}
	var manifest struct{ ID ports.SHA256 }
	raw := f.ok(read(path(workspace) + "/artifact")(f))
	must(t, json.Unmarshal(raw, &manifest))
	if manifest.ID == "" {
		t.Fatalf("missing workspace artifact %s", raw)
	}
	check("artifact", dropWorkspace, read(path(workspace)+"/artifact"))
	check("chunk", dropWorkspace, read(path(workspace)+"/artifacts/"+string(manifest.ID)))
	for _, actor := range []func(*auth.Principal){nil, rotate} {
		check("REST identity", actor, read(path(network)))
		check("MCP identity", actor, tool("status", map[string]any{"task_id": string(network)}))
	}

	count := func() int {
		rows, e := s.Controller.ClusterTasks(f.ctx, ports.ListRequest{})
		must(t, e)
		return len(rows)
	}
	before := count()
	submit := func(key string, doc map[string]any) func(entrySurfaces) envelope.Result {
		return func(v entrySurfaces) envelope.Result { return v.rest("POST", "tasks", doc, key) }
	}
	race("REST remote admission", "validate", dropSite, submit("stale-peer", placed))
	race("MCP local admission", "commit", dropRepo, tool("submit", map[string]any{"request_id": "stale-local", "repo": base["repo"], "spec": base["spec"]}))
	race("MCP remote admission", "validate", dropSite, tool("submit", map[string]any{"request_id": "stale-site", "repo": base["repo"], "spec": base["spec"], "node": "west"}))
	spec := map[string]any{"schema_version": 1, "worker_contract": base["spec"].(map[string]any)["worker_contract"], "materials": []any{"ephemeral request"}}
	race("workspace admission", "commit", dropWorkspace, submit("stale-workspace", map[string]any{"spec": spec}))
	race("submit replay", "release", dropSite, submit("entry-interactive-west", placed))
	graphs, e := s.Controller.ParentIDs(f.ctx, nil, 100)
	must(t, e)
	graph := entryGraph(base["spec"].(map[string]any), "west")
	race("parent placement", "workflow_validate", dropSite, submit("revoked-placement", map[string]any{"repo": base["repo"], "spec": graph}))
	later, e := s.Controller.ParentIDs(f.ctx, nil, 100)
	must(t, e)
	if len(later) != len(graphs) {
		t.Fatal("revoked graph acquired durable members")
	}
	if count() != before {
		t.Fatal("rejected admissions changed command authority")
	}
	cmdHistory := func(id ports.TaskID) int {
		p, e := s.Controller.CommandHistory(f.ctx, id, ports.InputPage{})
		must(t, e)
		return len(p.Items)
	}
	prior := cmdHistory(local)
	race("standalone stop", "commit", dropRepo, func(v entrySurfaces) envelope.Result {
		return v.rest("POST", path(local)+"/stop", map[string]any{}, "revoked-stop")
	})
	replay := func(v entrySurfaces) envelope.Result {
		return v.rest("POST", path(network)+"/stop", map[string]any{}, "stop-entry")
	}
	f.ok(replay(f))
	race("control replay", "release", dropRepo, replay)
	if cmdHistory(network) != 2 {
		t.Fatal("stale replay changed command history")
	}
	if cmdHistory(local) != prior {
		t.Fatal("revoked control appended a command")
	}
	alias := ports.RepoAlias(base["repo"].(string))
	service, actor := queuedOwnerService(t, f.ctx, s, cfg, alias)
	west := ports.NodeID("west")
	source := ports.SpecSource{RepoAlias: alias, Node: &west, RawSpec: []byte(jsonText(t, base["spec"]))}
	resp, e := service.Submit(f.ctx, actor, ports.SubmitRequest{SpecSource: source, Key: new(ports.RequestKey("queued-input"))})
	must(t, e)
	queued := resp.Task.ID
	fields := map[string]any{"text": "fixture input"}
	add := func(key string) func(entrySurfaces) envelope.Result {
		return func(v entrySurfaces) envelope.Result { return v.rest("POST", path(queued)+"/inputs", fields, key) }
	}
	race("input admission", "commit", dropSite, add("revoked-input"))
	// Withdrawal requires an unclaimed task. Do not wake its driver until
	// both edits have passed normal validation and reached the write fence.
	item, e := service.InputAdd(f.ctx, actor, ports.InputAddRequest{Target: ports.TaskTarget{TaskID: queued}, Text: "editor input", Key: new(ports.RequestKey("current-input"))})
	must(t, e)
	id := item.ID
	if id == "" {
		t.Fatal("missing input")
	}
	for _, field := range []string{"withdraw_input_id", "supersedes_input_id"} {
		fields = map[string]any{field: id}
		if strings.HasPrefix(field, "supersedes") {
			fields["text"] = "replacement material"
		}
		race(field, "commit", dropSite, add("revoked-"+field))
	}
	inputs, err := s.Controller.ClusterInputs(f.ctx, queued)
	must(t, err)
	if len(inputs) != 1 || inputs[0].Revision != 1 || inputs[0].ID != item.ID {
		t.Fatalf("stale input revision %+v", inputs)
	}
	fields = map[string]any{"withdraw_input_id": item.ID}
	f.ok(add("current-withdrawal")(f))
	return queued
}

// Unenroll the node that owns the second member after the mixed graph has
// been projected. The controller release runs before the Gateway returns.
func withdrawAfterGraphRead(t *testing.T, f entrySurfaces, cfg auth.Config, graph ports.ParentSnapshot, withdraw func()) {
	user := cfg.Principals["fixture"]
	ctx := auth.WithPrincipal(auth.WithConfig(f.ctx, cfg), user)
	actor := auth.NetworkCaller(user, ports.OriginREST, ports.LocalAuthority)
	query := func(g *gateway.Gateway) envelope.Result {
		return g.Call(ctx, actor, ports.OpStatus, map[string]any{"task_id": string(graph.Task.ID)})
	}
	g := *f.options.Gateway
	visible := f.ok(query(&g))
	if !strings.Contains(string(visible), string(graph.Children[1].Task.ID)) {
		t.Fatal("graph baseline missing the remote member")
	}
	open := g.Backend.OpenTasks
	changed := false
	g.Backend.OpenTasks = func(c context.Context, caller ports.Caller, op ports.Operation, args map[string]any) (gateway.Backend, func() error, error) {
		b, closeNode, e := open(c, caller, op, args)
		if e != nil || closeNode == nil {
			return b, closeNode, e
		}
		return b, func() error {
			err := closeNode()
			withdraw()
			changed = true
			return err
		}, nil
	}
	got := query(&g)
	if !changed || got.OK || got.Error == nil || got.Error.Code != ports.ErrStaleRequest || got.Error.TaskID != nil || string(got.Data) != "null" {
		t.Fatalf("remote member disclosed after removal: %+v", got)
	}
}

// Keep the listener generation fixed. Withdraw the site's repository in
// the operator transaction, then reopen the controller for the next request.
func enrollmentRaces(t *testing.T, f entrySurfaces, cfg auth.Config, site *maintenanceFixture, rpc *policyRPC, remote, graph ports.TaskID, placed map[string]any) {
	ctx := f.ctx
	f.t = t
	prior := f.options.Host.Controller.EmbeddedPeers()
	peer := prior[site.node.Binding.Node]
	frozen := auth.NewConfigStore(cfg)
	baseGeneration := frozen.Current().Generation()
	api := func(g *gateway.Gateway) http.Handler {
		return (&rest.Service{ConfigSource: frozen.Current, Gateway: g, Ops: catalog.ServerOperations(ports.LocalAuthority, false), MCPPath: "/mcp"}).NewHandler()
	}
	f.handler = api(f.options.Gateway)
	open := func(t *testing.T) *host.Services {
		t.Helper()
		s, err := host.Bootstrap(ctx)
		must(t, err)
		must(t, s.ConfigureLocal(cfg))
		site.node.Authority = s.Controller
		return s
	}
	id := string(remote)
	path := "tasks/" + id
	get := func(route string) func(entrySurfaces) envelope.Result {
		return func(v entrySurfaces) envelope.Result { return v.rest("GET", route, nil, "") }
	}
	status := func(v entrySurfaces) envelope.Result {
		return v.tool("status", map[string]any{"task_id": id})
	}
	repeat := func(v entrySurfaces) envelope.Result {
		return v.rest("POST", "tasks", placed, "entry-interactive-west")
	}
	control := func(v entrySurfaces) envelope.Result {
		return v.rest("POST", path+"/stop", map[string]any{}, "enrollment-stop")
	}
	if f.taskID(repeat(f)) != remote {
		t.Fatal("authorized replay changed task")
	}
	receipt := decode[ports.ControlReceipt](t, f.ok(control(f)))
	initial := f.options.Host.Controller
	for {
		active, e := initial.HasWork(ctx, remote)
		must(t, e)
		if !active {
			break
		}
		must(t, ctx.Err())
		time.Sleep(50 * time.Millisecond)
	}
	page := decode[struct {
		Next string `json:"next_cursor"`
	}](t, f.ok(get("tasks?limit=1")(f)))
	if page.Next == "" {
		t.Fatal("missing enrollment continuation")
	}
	view, err := initial.Parent(ctx, graph)
	must(t, err)
	baseline, err := initial.CommandHistory(ctx, remote, ports.InputPage{})
	must(t, err)
	if len(baseline.Items) != 2 || receipt.Command == nil || baseline.Items[1].ID != *receipt.Command || baseline.Items[1].Kind != ports.CommandStop {
		t.Fatalf("settled control journal length %d, receipt %v", len(baseline.Items), receipt.Command)
	}
	type route struct {
		label string
		rpc   bool
		call  func(entrySurfaces) envelope.Result
	}
	cases := []route{
		{"rest-list", false, get("tasks?limit=1")},
		{"mcp-page", false, func(v entrySurfaces) envelope.Result {
			return v.tool("list", map[string]any{"limit": 1, "cursor": page.Next})
		}},
		{"rest-evidence", true, get(path)},
		{"mcp-evidence", true, status},
		{"graph", false, get("tasks/" + string(graph))},
		{"member", false, func(v entrySurfaces) envelope.Result {
			return v.tool("status", map[string]any{"task_id": string(graph), "child_task_id": string(view.Children[0].Task.ID)})
		}},
		{"trace", true, get(path + "/trace")},
		{"diff", true, get(path + "/diff?stat=true")},
		{"reviews", true, get(path + "/reviews")},
		{"evidence", true, get(path + "/evidence?section=trace&limit=1")},
		{"submission-replay", false, repeat},
		{"control-replay", false, control},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			s := open(t)
			defer s.Close()
			v := f
			v.t = t
			g := *s.Gateway
			v.handler = api(&g)
			v.ok(tc.call(v))
			binding := s.Controller.EmbeddedPolicyDigest()
			var policyErr error
			fired := false
			withdraw := func() {
				fired = true
				enrolled := s.Controller.EmbeddedPeers()
				updated := enrolled["west"]
				updated.Grants = nil
				enrolled["west"] = updated
				policyErr = s.ConfigureExecutionNodes(ctx, binding, enrolled)
			}
			if tc.rpc {
				rpc.pending.Store(&policyCut{"evidence", withdraw})
				defer rpc.pending.Store(nil)
			} else {
				start := g.Backend.OpenTasks
				g.Backend.OpenTasks = func(ctx context.Context, c ports.Caller, op ports.Operation, args map[string]any) (gateway.Backend, func() error, error) {
					b, release, e := start(ctx, c, op, args)
					if e != nil || release == nil {
						return b, release, e
					}
					return b, func() error {
						err := release()
						withdraw()
						return err
					}, nil
				}
			}
			got := tc.call(v)
			must(t, policyErr)
			if !fired || frozen.Current().Generation() != baseGeneration || got.OK || got.Error == nil || got.Error.Code != ports.ErrStaleRequest ||
				got.Error.TaskID != nil || len(got.Data) > 0 && string(got.Data) != "null" {
				t.Fatalf("enrollment withdrawal leaked a response: fired=%t result=%+v", fired, got)
			}
			requireCode(t, s.Controller.CheckSession(ctx), ports.ErrBindingChanged)
			withdrawn := open(t)
			defer withdrawn.Close()
			history, err := withdrawn.Controller.CommandHistory(ctx, remote, ports.InputPage{})
			must(t, err)
			if len(history.Items) != len(baseline.Items) || history.Items[1].ID != baseline.Items[1].ID {
				t.Fatal("replay changed a settled remote journal")
			}
			must(t, withdrawn.ConfigureExecutionNodes(ctx, withdrawn.Controller.EmbeddedPolicyDigest(), prior))
			enabled := open(t)
			defer enabled.Close()
			observation, err := site.node.Observation(ctx)
			must(t, err)
			must(t, enabled.Controller.BindNodeHeartbeat(ctx, observation, []ports.Repository{site.repo}, peer.TokenSHA))
		})
		if t.Failed() {
			return
		}
	}
}
