package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

// Start the actual desktop listener with its host boundary and execution
// proxy. The only synthetic behavior is the isolated worker's offline result.
func productionEntrypoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	peer := newMaintenanceSite(t, "local", "west")
	root := isolated(t)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("ATO_REPO_ROOT", peer.repo.Root)
	t.Setenv("ATO_REPO_ALIAS", string(peer.repo.Alias))
	const nodeSecret = fixtureNodeToken + "-listener"
	const networkSecret = fixturePrincipalToken + "-listener"
	t.Setenv("ATO_CLUSTER_ENTRY_WEST", nodeSecret)
	t.Setenv("ATO_SERVER_TOKEN_ENTRY", networkSecret)
	worker := filepath.Join(root, "offline-worker")
	must(t, os.WriteFile(worker, []byte(syntheticCodex(workerOld)), 0700))
	t.Setenv("ATO_CODEX_BIN", worker)

	peerServer := httptest.NewUnstartedServer(nil)
	rpc := cluster.RPCHandler{Node: peer.node, ControllerToken: nodeSecret, AllowedHosts: map[string]bool{peerServer.Listener.Addr().String(): true}}
	// Lose the first dispatch response only after the execution journal has
	// committed it, then hold the site offline through controller restart.
	var disconnected, lost atomic.Bool
	dropped := make(chan struct{})
	var issued ports.LeaseCommand
	peerServer.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if disconnected.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if bytes.Contains(raw, []byte(`"operation":"apply"`)) && lost.CompareAndSwap(false, true) {
			var packet struct{ Arguments ports.LeaseCommand }
			if json.Unmarshal(raw, &packet) != nil {
				w.WriteHeader(400)
				return
			}
			issued = packet.Arguments
			out := httptest.NewRecorder()
			rpc.ServeHTTP(out, r)
			if out.Code == 200 {
				disconnected.Store(true)
				close(dropped)
				return
			}
			lost.Store(false)
			w.WriteHeader(out.Code)
			_, _ = w.Write(out.Body.Bytes())
			return
		}
		rpc.ServeHTTP(w, r)
	})
	peerServer.StartTLS()
	defer peerServer.Close()
	cert := filepath.Join(root, "peer.pem")
	must(t, os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: peerServer.Certificate().Raw}), 0600))
	original := http.DefaultClient
	http.DefaultClient = peerServer.Client()
	defer func() { http.DefaultClient = original }()
	_, err := host.InitializeDesktop(ctx, host.LayoutFromEnv())
	must(t, err)
	open := func() *host.Services {
		s, e := host.Bootstrap(ctx)
		must(t, e)
		desktopFixture(t, s, cert)
		return s
	}
	spec := map[string]any{"schema_version": 1, "base_ref": peer.spec.Base, "repo": "demo", "worker_contract": map[string]any{
		"objective": "entrypoint execution", "scope": "temporary checkout", "authorization": "isolated fixture", "acceptance": []any{map[string]any{"id": "observe", "kind": "manual", "description": "read worker artifact"}}}}
	write := func(name string, v any) string {
		path := filepath.Join(root, name+".json")
		must(t, os.WriteFile(path, []byte(jsonText(t, v)), 0600))
		return path
	}
	path := write("task", spec)
	prior := open()
	ops := func(s *host.Services) cli.Options { return cli.Options{Host: s, Gateway: s.Gateway} }
	f := entrySurfaces{ctx: ctx, t: t, token: networkSecret, options: ops(prior)}
	first := f.taskID(f.cli("run", "--repo", "@demo", "--spec", path, "--request-id", "before-enrollment", "--foreground"))
	configure := func(s *host.Services, nodes map[string]any) {
		file := write("membership", map[string]any{"nodes": nodes})
		f.ok(cliReply(t, ctx, ops(s), "nodes", "configure", "--file", file))
	}
	configure(prior, map[string]any{"west": map[string]any{"url": peerServer.URL, "token_env": "ATO_CLUSTER_ENTRY_WEST", "capacity": 2, "repositories": []string{"demo"}, "grants": []string{"demo"}}})
	must(t, prior.Close())
	s := open()
	defer s.Close()
	f.options = ops(s)
	// Reserve a loopback endpoint so both the production Host allowlist and
	// the node's return channel use exactly the same origin.
	socket, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	addr := socket.Addr().String()
	_, port, err := net.SplitHostPort(addr)
	must(t, err)
	must(t, socket.Close())
	config := write("listener", map[string]any{"allowed_hosts": []string{addr}, "repositories": map[string]string{"demo": peer.repo.Root},
		"principals": map[string]any{"fixture": map[string]any{"scopes": []string{"read", "control"}, "token_env": "ATO_SERVER_TOKEN_ENTRY", "repositories": []string{"demo"}, "node_grants": map[string][]string{"west": {"demo"}}}}})
	endpoint := "http://" + addr
	start := func() func() {
		lifetime, stop := context.WithCancel(ctx)
		server := open()
		var log bytes.Buffer
		done := make(chan int, 1)
		go func() {
			opt := ops(server)
			opt.Out, opt.Err = &log, &log
			done <- cli.Run(lifetime, opt, []string{"serve", "--host", "127.0.0.1", "--port", port, "--config", config})
		}()
		var stopped bool
		finish := func() {
			if stopped {
				return
			}
			stopped = true
			stop()
			if code := <-done; code != 0 {
				t.Errorf("desktop serve exited %d: %s", code, &log)
			}
			must(t, server.Close())
		}
		t.Cleanup(finish)
		for {
			select {
			case code := <-done:
				stopped = true
				stop()
				must(t, server.Close())
				t.Fatalf("serve startup %d: %s", code, &log)
			case <-lifetime.Done():
				t.Fatal(lifetime.Err())
			case <-time.After(30 * time.Millisecond):
				conn, e := net.DialTimeout("tcp", addr, 100*time.Millisecond)
				if e == nil {
					must(t, conn.Close())
					return finish
				}
			}
		}
	}
	stop := start()
	// Use ordinary HTTP for the ATO REST and MCP clients. Preserve the
	// original authentication and idempotency headers on the wire.
	f.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, e := http.NewRequestWithContext(r.Context(), r.Method, endpoint+r.URL.RequestURI(), r.Body)
		must(t, e)
		req.Header = r.Header.Clone()
		resp, e := http.DefaultClient.Do(req)
		must(t, e)
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, e = io.Copy(w, resp.Body)
		must(t, e)
	})
	if f.taskID(f.cli("run", "--repo", "@demo", "--spec", path, "--request-id", "before-enrollment", "--foreground")) != first {
		t.Fatal("enrollment changed the original task or request ledger")
	}
	f.ok(f.rest("GET", "tasks/"+string(first), nil, ""))
	reverse, e := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{Cluster: "local", Node: "west", ControllerURL: endpoint, AllowHTTP: true, Token: nodeSecret})
	must(t, e)
	defer reverse.Close()
	b := peer.node.Binding
	peer.node.Codec = contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(peer.root, "ato")}
	peer.node.Authority = reverse
	rt := peer.node.Runtime.(cluster.LocalNodeRuntime)
	rt.GitAuthority = reverse
	peer.node.Runtime = rt
	bindProductionWorkflow(t, peer, reverse)
	peer.node.Observation = func(context.Context) (ports.NodeObservation, error) {
		return ports.NodeObservation{Binding: b, Capacity: 2, Repositories: []ports.RepoAlias{peer.repo.Alias}, Ready: true, Current: true, ObservedAt: new(time.Now().UTC()),
			Runtime: &ports.RuntimeInstance{Binding: &b, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}, nil
	}
	bind := func() error {
		o, e := peer.node.Observation(ctx)
		if e != nil {
			return e
		}
		return reverse.BindNodeHeartbeat(ctx, o, []ports.Repository{peer.repo}, contract.SHA256([]byte(nodeSecret)))
	}
	must(t, bind())
	o, err := peer.node.Observation(ctx)
	must(t, err)
	must(t, reverse.RecordNodeHeartbeat(ctx, o))
	placed := map[string]any{"repo": "demo", "node": "west", "spec": spec}
	remote := f.taskID(f.rest("POST", "tasks", placed, "network-lease"))
	select {
	case <-dropped:
	case <-time.After(25 * time.Second):
		ledger, e := s.Controller.CommandHistory(ctx, remote, ports.InputPage{})
		t.Fatalf("no authenticated dispatch: %+v %v", ledger.Items, e)
	}
	stop()
	if reverse.RecordNodeHeartbeat(ctx, o) == nil {
		t.Fatal("closed listener accepted a heartbeat")
	}
	offline, err := s.Controller.ClusterTask(ctx, remote)
	must(t, err)
	if offline.Placement.Node != b || len(peer.launches) != 1 {
		t.Fatalf("disconnected task moved or duplicated: %+v", offline.Placement)
	}
	if f.cli("run", "--repo", "@demo", "--node", "west", "--spec", path, "--request-id", "west-offline").OK {
		t.Fatal("unreachable node fell back to desktop")
	}
	stop = start()
	defer func() { stop() }()
	must(t, bind())
	disconnected.Store(false)
	placed["request_id"] = "network-lease"
	if f.taskID(f.tool("submit", placed)) != remote {
		t.Fatal("reconnection changed remote task")
	}
	for {
		busy, e := s.Controller.HasWork(ctx, remote)
		must(t, e)
		if !busy {
			break
		}
		must(t, ctx.Err())
		time.Sleep(90 * time.Millisecond)
	}
	receipts, e := reverse.CommandHistory(ctx, remote, ports.InputPage{})
	must(t, e)
	if len(receipts.Items) != 1 || receipts.Items[0].State != ports.CommandAcknowledged || len(peer.launches) != 1 || peer.launches[0].Task.ID != remote {
		t.Fatalf("lost journal reconciliation %v %+v", len(peer.launches), receipts.Items)
	}
	if _, e := s.Local.Task(ctx, remote); !ports.Is(e, ports.ErrNotFound) {
		t.Fatalf("remote run appeared on local execution ledger: %v", e)
	}
	f.assertRead(map[ports.TaskID]ports.NodeID{first: "local", remote: "west"})
	for _, data := range []string{string(f.ok(f.rest("GET", "tasks/"+string(remote), nil, ""))), string(f.ok(f.tool("status", map[string]any{"task_id": string(remote)})))} {
		if !strings.Contains(data, string(remote)) {
			t.Fatal("remote status binding lost")
		}
	}
	if issued.Lease.TaskID != remote || issued.Command != receipts.Items[0].ID || issued.Lease.Epoch < 1 || issued.Node != b {
		t.Fatal("receipt missing original placement, command or epoch")
	}
	settlement := ports.ClusterSettlement{Lease: issued.Lease, Command: &receipts.Items[0]}
	if err := reverse.SettleCommand(ctx, settlement); !ports.Is(err, ports.ErrLeaseLost) {
		t.Fatalf("old lease survived release: %v", err)
	}
	var placedGraph ports.ParentSnapshot
	t.Run("mixed-owner", func(t *testing.T) {
		placedGraph = runPlacedParent(t, f, peer, spec, config)
	})
	t.Run("repair-owner", func(t *testing.T) {
		cfg, err := cli.LoadServerConfig(ctx, config)
		must(t, err)
		must(t, bind())
		verifyRepairOwner(t, ctx, s, cfg, reverse, spec, func() {
			stop()
			stop = start()
			must(t, bind())
		})
	})
	if t.Failed() {
		return
	}
	fresh, e := peer.node.Observation(ctx)
	must(t, e)
	must(t, reverse.RecordNodeHeartbeat(ctx, fresh))
	withdraw := func() { configure(s, map[string]any{}) }
	if placedGraph.Task.ID != "" {
		cfg, err := cli.LoadServerConfig(ctx, config)
		must(t, err)
		withdrawAfterGraphRead(t, f, cfg, placedGraph, withdraw)
	} else {
		withdraw()
	}
	sample, e := peer.node.Observation(ctx)
	must(t, e)
	_, readErr := reverse.CommandHistory(ctx, remote, ports.InputPage{})
	if bind() == nil || reverse.RecordNodeHeartbeat(ctx, sample) == nil || reverse.SettleCommand(ctx, settlement) == nil || readErr == nil {
		t.Fatal("withdrawn node retained a write authority")
	}
	stop()
	reopened := open()
	defer reopened.Close()
	current, e := reopened.Controller.ClusterTask(ctx, first)
	must(t, e)
	if current.Task.ID != first || current.Placement.Node.Node != "local" || len(reopened.Controller.EmbeddedPeers()) != 0 {
		t.Fatal("membership replacement affected earlier local history")
	}
}

// Run the distributed member using an actual worktree, journal, Git bundles
// and offline executor. The site sees only the client's authenticated API.
func bindProductionWorkflow(t *testing.T, peer *maintenanceFixture, backend *cluster.NodeProxyClient) {
	t.Helper()
	ctx := t.Context()
	b := peer.node.Binding
	env := schedulerRuntime(t, peer.localFixture, peer.node.Codec.(contract.Codec))
	launch := func() ports.RunLauncher {
		binary, err := os.Executable()
		must(t, err)
		exe := filepath.Join(peer.root, "executor")
		must(t, os.WriteFile(exe, []byte("#!/bin/sh\nexec '"+strings.ReplaceAll(binary, "'", "'\\''")+"' -test.run='^TestSchedulerExecutor$' -- \"$@\"\n"), 0700))
		identity, e := (platform.Inspector{}).Identify(ctx, os.Getpid())
		must(t, e)
		peer.process.self, peer.process.children = &identity, platform.Inspector{}
		return &runtime.Launcher{Rows: peer.store, Runs: peer.store, Inspector: platform.Inspector{}, Locks: platform.Locks{}, RuntimeRoot: filepath.Join(peer.root, "runtime"), Executable: exe, Environment: []string{"HOME=" + peer.root, "PATH=/usr/bin:/bin:/opt/homebrew/bin"}}
	}()
	h := &host.RuntimeHost{App: peer.app, Queries: peer.queries, Node: &b}
	rt := peer.node.Runtime.(cluster.LocalNodeRuntime)
	rt.Git = env.repository
	rt.Host = h
	rt.GitAuthority = backend
	peer.app.Worktrees, peer.app.Products, peer.queries.Git = env.repository, env.repository, env.repository
	peer.app.Locks = platform.Locks{}
	jobs := rt
	jobs.Launcher = launch
	peer.node.Parent = &cluster.ParentNode{Authority: backend, Mirror: env.authority,
		Backend:     parent.LocalBackend{Store: peer.store, Git: env.repository, Launcher: launch, Runtime: h, Live: h.SyncMemberLive},
		Integration: parent.GitIntegration{Git: env.repository}, Bundles: cluster.Bundles{Directory: filepath.Join(peer.root, "bundles"), Locks: platform.Locks{}}, Runtime: jobs}
	peer.node.Runtime = rt
}

func runPlacedParent(t *testing.T, f entrySurfaces, peer *maintenanceFixture, body map[string]any, config string) ports.ParentSnapshot {
	f.t = t
	ctx, db := f.ctx, f.options.Host.Controller
	graph := entryGraph(body, "west")
	arg := map[string]any{"repo": "demo", "spec": graph, "request_id": "interactive-graph"}
	id := f.taskID(f.tool("submit", arg))
	limit := time.Now().Add(70 * time.Second)
	for {
		doc, err := db.Parent(ctx, id)
		must(t, err)
		if len(doc.Children) != 2 || doc.Task.Owner != "fixture" || doc.Definition.Placement(doc.Children[1].Task.ChildName, false) != peer.node.Binding.Node {
			t.Fatal("mixed parent did not freeze operator and placement")
		}
		if doc.Final.RunID != nil && doc.Children[1].State == "passed" && doc.Final.State == "awaiting_acceptance" {
			row, e := peer.store.Task(ctx, doc.Children[1].Task.ID)
			must(t, e)
			if row.Summary.Task.ID != doc.Children[1].Task.ID || doc.Children[1].Task.Owner != doc.Task.Owner || doc.Children[1].RunID == nil {
				t.Fatal("remote member or frozen owner mismatch")
			}
			cfg, e := cli.LoadServerConfig(ctx, config)
			must(t, e)
			must(t, f.options.Host.PublishExecutionGrants(ctx, cfg))
			checkMemberPolicy(t, ctx, f.options.Host, cfg, doc, peer.node.Binding)
			f.ok(f.rest("GET", "tasks/"+string(id), nil, ""))
			return doc
		}
		if doc.Status == "blocked" || time.Now().After(limit) {
			t.Logf("remote actor: %s", doc.Children[1].State)
			t.Fatalf("mixed parent %s: %s %s %s", doc.Status, doc.Children[0].State, doc.Children[1].State, doc.Final.State)
		}
		must(t, ctx.Err())
		time.Sleep(100 * time.Millisecond)
	}
}
