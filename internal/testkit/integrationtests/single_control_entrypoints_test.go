package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestSingleControlEntrypoints(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	for _, name := range []string{"ATO_SOURCES_FILE", "ATO_TASK_SOURCES_FILE", "ATO_REPO_ROOT", "ATO_REPO_ALIAS"} {
		t.Setenv(name, "")
		must(t, os.Unsetenv(name))
	}
	t.Run("production-listener", productionEntrypoints)
	t.Run("desktop", desktopEntrypoints)
	t.Run("controller", func(t *testing.T) { sharedEntrypoints(t, false) })
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("shared", func(t *testing.T) { sharedEntrypoints(t, true) })
	}
}

type entrySurfaces struct {
	t       *testing.T
	ctx     context.Context
	options cli.Options
	handler http.Handler
	token   string
	config  string
}

func (f entrySurfaces) cli(args ...string) envelope.Result {
	f.t.Helper()
	if f.config != "" {
		args = append(args, "--config", f.config)
	}
	reply := cliReply(f.t, f.ctx, f.options, args...)
	if !reply.OK {
		f.t.Logf("CLI %v: %v", args, reply.Error)
	}
	return reply
}

func (f entrySurfaces) rest(method, path string, body any, key string) envelope.Result {
	f.t.Helper()
	raw := ""
	if body != nil {
		raw = jsonText(f.t, body)
	}
	r := request(f.ctx, method, "/api/v1/"+path, raw, key)
	r.Header.Set("Authorization", "Bearer "+f.token)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	reply := decode[envelope.Result](f.t, w.Body.Bytes())
	if !reply.OK {
		f.t.Logf("REST %s: %v", path, reply.Error)
	}
	return reply
}

func (f entrySurfaces) tool(name string, args map[string]any) envelope.Result {
	f.t.Helper()
	v, _ := callMCP(f.t, f.ctx, f.handler, f.token, "2025-11-25", "ato_"+name, args)
	if !v.OK {
		f.t.Logf("MCP %s: %v", name, v.Error)
	}
	return v
}

func (f entrySurfaces) ok(v envelope.Result) json.RawMessage {
	f.t.Helper()
	if !v.OK {
		f.t.Fatalf("unexpected operation failure: %+v", v.Error)
	}
	return v.Data
}

func (f entrySurfaces) taskID(v envelope.Result) ports.TaskID {
	f.t.Helper()
	data := f.ok(v)
	var row struct {
		ID ports.TaskID `json:"task_id"`
	}
	must(f.t, json.Unmarshal(data, &row))
	if !contract.ValidID(string(row.ID), "task") {
		f.t.Fatalf("invalid public binding %s", data)
	}
	return row.ID
}

func (f entrySurfaces) assertRead(ids map[ports.TaskID]ports.NodeID) {
	f.t.Helper()
	t := f.t
	type page struct {
		Tasks []struct {
			ID   ports.TaskID `json:"task_id"`
			Site ports.NodeID `json:"execution_node_id"`
		} `json:"tasks"`
		Next string `json:"next_cursor"`
	}
	for _, args := range [][]string{{"list"}, {"cluster", "list"}} {
		v := f.cli(args...)
		seen := map[ports.TaskID]ports.NodeID{}
		for _, row := range decode[page](t, f.ok(v)).Tasks {
			seen[row.ID] = row.Site
		}
		if !reflect.DeepEqual(seen, ids) {
			t.Fatalf("%v: got %s want %v", args, v.Data, ids)
		}
	}
	seen := map[ports.TaskID]ports.NodeID{}
	cursor := ""
	for i := 0; i <= len(ids); i++ {
		var v envelope.Result
		if i%2 == 0 {
			path := "tasks?limit=1"
			if cursor != "" {
				path += "&cursor=" + cursor
			}
			v = f.rest("GET", path, nil, "")
		} else {
			v = f.tool("list", map[string]any{"limit": 1, "cursor": cursor})
		}
		p := decode[page](t, f.ok(v))
		if len(p.Tasks) != 1 || seen[p.Tasks[0].ID] != "" || !contract.ValidID(string(p.Tasks[0].ID), "task") {
			t.Fatalf("invalid controller page %s", v.Data)
		}
		seen[p.Tasks[0].ID] = p.Tasks[0].Site
		cursor = p.Next
		if cursor == "" {
			break
		}
	}
	if !reflect.DeepEqual(seen, ids) {
		t.Fatalf("pages: %v, want %v", seen, ids)
	}
	for id, site := range ids {
		plain := string(id)
		for _, reply := range []envelope.Result{
			f.cli("status", plain), f.rest("GET", "tasks/"+plain, nil, ""), f.tool("status", map[string]any{"task_id": plain}),
		} {
			status := string(f.ok(reply))
			if !strings.Contains(status, plain) || !strings.Contains(status, `"execution_node_id":"`+string(site)+`"`) {
				t.Fatalf("status lost placement: %s", status)
			}
		}
	}
}

func desktopEntrypoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	peer := newMaintenanceSite(t, "local", "west")
	root := isolated(t)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, role := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+role+"_NAME", "Fixture")
		t.Setenv("GIT_"+role+"_EMAIL", "fixture@example.invalid")
	}
	tool := filepath.Join(root, "offline-worker")
	must(t, os.WriteFile(tool, []byte(syntheticCodex(workerOld)), 0700))
	t.Setenv("ATO_CODEX_BIN", tool)
	t.Setenv("ATO_REPO_ROOT", peer.repo.Root)
	t.Setenv("ATO_REPO_ALIAS", string(peer.repo.Alias))
	const peerKey = fixtureNodeToken + "-peer"
	const variable = "ATO_CLUSTER_TEST_PEER"
	t.Setenv(variable, peerKey)
	listener := httptest.NewUnstartedServer(nil)
	listener.Config.Handler = cluster.RPCHandler{Node: peer.node, ControllerToken: peerKey, AllowedHosts: map[string]bool{listener.Listener.Addr().String(): true}}
	listener.StartTLS()
	defer listener.Close()
	ca := filepath.Join(root, "ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: listener.Certificate().Raw}), 0600))
	prior := http.DefaultClient
	rpcPolicy := &policyRPC{RoundTripper: listener.Client().Transport}
	http.DefaultClient = &http.Client{Transport: rpcPolicy}
	defer func() { http.DefaultClient = prior }()
	_, err := host.InitializeDesktop(ctx, host.LayoutFromEnv())
	must(t, err)
	s, err := host.Bootstrap(ctx)
	must(t, err)
	desktopFixture(t, s, ca)
	alias := peer.repo.Alias
	peerCfg := sqlite.EmbeddedPeer{ClusterNodeConfig: record.ClusterNodeConfig{Capacity: 2, Repositories: []ports.RepoAlias{alias}, TokenSHA: contract.SHA256([]byte(peerKey))}, URL: listener.URL, TokenEnv: variable, Grants: []ports.RepoAlias{alias}}
	must(t, s.ConfigureExecutionNodes(ctx, s.Controller.EmbeddedPolicyDigest(), map[ports.NodeID]sqlite.EmbeddedPeer{"west": peerCfg}))
	must(t, s.Close())
	s, err = host.Bootstrap(ctx)
	must(t, err)
	defer s.Close()
	desktopFixture(t, s, ca)
	peer.node.Authority = s.Controller
	peer.node.Codec = contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(peer.root, "ato")}
	b := peer.node.Binding
	now := time.Now().UTC()
	obs := ports.NodeObservation{Binding: b, Capacity: 2, Repositories: []ports.RepoAlias{alias}, Ready: true, Current: true, ObservedAt: &now,
		Runtime: &ports.RuntimeInstance{Binding: &b, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
	peer.node.Observation = func(context.Context) (ports.NodeObservation, error) {
		view := obs
		view.ObservedAt = new(time.Now().UTC())
		return view, nil
	}
	must(t, s.Controller.BindNodeHeartbeat(ctx, obs, []ports.Repository{peer.repo}, peerCfg.TokenSHA))
	// Keep the original in-process node online through slower CLI builds and
	// policy reloads. Stop renewing before the deliberate disconnection.
	pulse, finish := context.WithCancel(ctx)
	heartbeat := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-pulse.Done():
				heartbeat <- nil
				return
			case <-ticker.C:
				current, err := peer.node.Observation(pulse)
				if err == nil {
					err = s.Controller.RecordNodeHeartbeat(pulse, current)
				}
				if err != nil && pulse.Err() == nil {
					heartbeat <- err
					return
				}
			}
		}
	}()
	defer finish()
	cfg := peer.cfg
	cfg.Repositories = map[ports.RepoAlias]ports.Repository{alias: peer.repo}
	p := cfg.Principals["fixture"]
	p.Personal = true
	p.NodeGrants = map[ports.NodeID][]ports.RepoAlias{"west": {alias}}
	p.TaskWorkspaces = true
	p.DSHSession = "session-12345678-abcd-4321-abcd-000000000000"
	cfg.Principals[p.Name] = p
	must(t, s.ConfigureLocal(cfg))
	must(t, s.PublishExecutionGrants(ctx, cfg))
	store := auth.NewConfigStore(cfg)
	api := &rest.Service{ConfigSource: store.Current, Gateway: s.Gateway, Ops: catalog.ServerOperations(ports.LocalAuthority, false), MCPPath: "/mcp"}
	f := entrySurfaces{t: t, ctx: ctx, token: p.Token, handler: api.NewHandler(), options: cli.Options{Gateway: s.Gateway, Host: s}}
	t.Run("embedded-placement-grants", func(t *testing.T) {
		reader := p
		reader.Repos = nil
		peerOnly := cfg
		peerOnly.Principals = map[ports.PrincipalID]auth.Principal{p.Name: reader}
		store.Swap(peerOnly)
		defer store.Swap(cfg)
		boardCtx := auth.WithPrincipal(auth.WithConfig(ctx, store.Current()), reader)
		caller := auth.NetworkCaller(reader, ports.OriginREST, reader.Authority)
		board := func(op ports.Operation) json.RawMessage {
			return f.ok(s.Gateway.CallBoard(boardCtx, caller, op, nil))
		}
		if rows := decode[struct{ Repositories []struct{ Alias string } }](t, board(ports.OpRepositories)); len(rows.Repositories) != 0 {
			t.Fatalf("peer aliases escaped into host registration: %+v", rows.Repositories)
		}
		if !strings.Contains(string(f.ok(f.rest("GET", "repositories", nil, ""))), string(alias)) {
			t.Fatal("deployment discovery lost the authorized peer alias")
		}
		reader.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
		boardCtx = auth.WithPrincipal(boardCtx, reader)
		nodes := decode[struct {
			Nodes []struct {
				Node  ports.NodeID      `json:"node_id"`
				Repos []ports.RepoAlias `json:"repositories"`
			}
		}](t, board(ports.OpNodes))
		if len(nodes.Nodes) != 1 || nodes.Nodes[0].Node != "west" || !slices.Equal(nodes.Nodes[0].Repos, []ports.RepoAlias{alias}) {
			t.Fatalf("read-only placement visibility: %+v", nodes.Nodes)
		}
	})
	body := map[string]any{"schema_version": 1, "repo": alias, "base_ref": peer.spec.Base,
		"worker_contract": map[string]any{"objective": "surface fixture", "scope": "temporary checkout", "authorization": "isolated fixture only",
			"acceptance": []any{map[string]any{"id": "inspect", "kind": "manual", "description": "inspect offline artifact"}}}}
	spec := filepath.Join(root, "spec.json")
	must(t, os.WriteFile(spec, []byte(jsonText(t, body)), 0600))
	base := map[string]any{"repo": string(alias), "spec": body}
	arg := "@" + string(alias)
	f.ok(f.cli("project", "validate", "--repo", arg, "--spec", spec))
	if f.cli("project", "validate", "--repo", arg, "--repo", "@other", "--spec", spec).OK {
		t.Fatal("conflicting repository selectors")
	}
	f.ok(f.cli("project", "validate", "--node", "local", "--repo", peer.repo.Root, "--spec", spec))
	if f.cli("run", "--node", "west", "--repo", peer.repo.Root, "--spec", spec).OK {
		t.Fatal("host checkout forwarded to peer")
	}
	if f.cli("run", "--node", "west", "--node", "local", "--spec", spec, "--repo", arg).OK {
		t.Fatal("ambiguous placement")
	}
	if f.cli("run", "--node", "west", "--spec", spec, "--repo", arg, "--foreground").OK {
		t.Fatal("foreground changed remote placement")
	}
	if f.rest("POST", "validate", map[string]any{"repo": peer.repo.Root, "spec": body}, "").OK {
		t.Fatal("network validation accepted a host path")
	}
	if f.rest("POST", "tasks", base, "").OK {
		t.Fatal("unkeyed network write")
	}
	f.ok(f.tool("validate", map[string]any{"spec": map[string]any{"schema_version": 1, "worker_contract": body["worker_contract"]}}))

	f.ok(f.rest("POST", "validate", base, ""))
	f.ok(f.tool("validate", map[string]any{"repo": string(alias), "spec": body, "node": "west"}))
	local := f.taskID(f.cli("run", "--spec", spec, "--repo", arg, "--foreground", "--request-id", "entry-local"))
	if f.taskID(f.cli("run", "--spec", spec, "--repo", arg, "--foreground", "--request-id", "entry-local")) != local {
		t.Fatal("lost foreground replay")
	}
	remote := f.taskID(f.cli("run", "--node", "west", "--repo", arg, "--spec", spec))
	network := f.taskID(f.rest("POST", "tasks", base, "entry-interactive"))
	if f.taskID(f.tool("submit", map[string]any{"request_id": "entry-interactive", "repo": string(alias), "spec": body})) != network {
		t.Fatal("cross-transport replay created a task")
	}
	waitIdle := func(id ports.TaskID) {
		t.Helper()
		for {
			active, e := s.Controller.HasWork(ctx, id)
			must(t, e)
			if !active {
				return
			}
			must(t, ctx.Err())
			time.Sleep(80 * time.Millisecond)
		}
	}
	defer func() {
		for until := time.Now().Add(10 * time.Second); ; {
			active, e := filepath.Glob(filepath.Join(root, "driver-*"))
			must(t, e)
			if len(active) == 0 {
				break
			}
			if time.Now().After(until) {
				t.Errorf("active schedulers: %d", len(active))
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	waitIdle(local)
	waitIdle(network)
	waitIdle(remote)
	for id, owner := range map[ports.TaskID]ports.PrincipalID{local: auth.LocalCaller().Principal, network: p.Name} {
		row, err := s.Controller.ClusterTask(ctx, id)
		must(t, err)
		if row.Task.Owner != owner || row.Placement.Node.Node != "local" {
			t.Fatalf("submit %s executed for %s on %s", id, row.Task.Owner, row.Placement.Node.Node)
		}
		runs, err := s.Local.Runs(ctx, row.Placement.LocalTaskID)
		must(t, err)
		if len(runs) != 1 || runs[0].StartedAt == nil || runs[0].State != ports.RunSettled {
			t.Fatalf("owner %s expected one settled local execution for %s", owner, id)
		}
	}
	if f.taskID(f.tool("submit", map[string]any{"request_id": "entry-interactive", "repo": string(alias), "spec": body, "node": "local"})) != network {
		t.Fatal("explicit local retry changed the implicit enrollment")
	}
	history, err := s.Controller.CommandHistory(ctx, local, ports.InputPage{})
	must(t, err)
	if len(history.Items) != 1 {
		t.Fatal("duplicate local command")
	}
	var command struct {
		Data struct {
			Run ports.RunID `json:"run_id"`
		} `json:"data"`
	}
	must(t, json.Unmarshal(history.Items[0].Result, &command))
	if !contract.ValidID(string(command.Data.Run), "run") ||
		!strings.Contains(string(f.ok(f.cli("trace", "--run-id", string(command.Data.Run)))), string(local)) {
		t.Fatal("controller could not resolve the admitted run")
	}
	// Unlike a host path, the same alias on another site must be bound by
	// an explicit grant and placement.
	placed := map[string]any{"node": "west", "repo": string(alias), "spec": body, "request_id": "entry-interactive-west"}
	peerTask := f.taskID(f.tool("submit", placed))
	delete(placed, "request_id")
	if f.taskID(f.rest("POST", "tasks", placed, "entry-interactive-west")) != peerTask {
		t.Fatal("lost remote replay")
	}
	waitIdle(peerTask)
	t.Run("enrolled-submission-routes", func(t *testing.T) {
		for _, placement := range []struct {
			key  string
			args map[string]any
			task ports.TaskID
		}{{"entry-interactive", base, network}, {"entry-interactive-west", placed, peerTask}} {
			replay := func() unifiedNoticeDestination {
				return decode[unifiedNoticeDestination](t, f.ok(f.rest("POST", "tasks", placement.args, placement.key)))
			}
			if initial := replay(); initial.Task != placement.task || initial.Dest.RouteID != "" {
				t.Fatalf("unexpected original destination: %+v", initial)
			}
			route := decode[ports.NotificationRoute](t, f.ok(f.rest("POST", "notification-routes", map[string]any{
				"task_id": placement.task, "channel": ports.ChannelWorkbenchInbox, "target": p.Name,
				"events": []string{string(ports.BoardNoticeBlocked)},
			}, "subscribe-"+placement.key)))
			if receipt := replay(); receipt.Task != placement.task || receipt.Dest.Destination != string(route.Channel) ||
				receipt.Dest.State != ports.NoticeAvailable || receipt.Dest.RouteID != route.ID || route.ID == "" {
				t.Fatalf("replay lost the enrolled listener's subscription: %+v", receipt)
			}
			f.ok(f.rest("POST", "notification-routes/"+route.ID+"/revoke", map[string]any{}, ""))
			if receipt := replay(); receipt.Task != placement.task || receipt.Dest.RouteID != "" || receipt.Dest.Reason != "NO_ORIGIN_DESTINATION" {
				t.Fatalf("replay retained a revoked subscription: %+v", receipt)
			}
		}
	})
	ids := map[ports.TaskID]ports.NodeID{local: "local", network: "local", remote: "west", peerTask: "west"}
	// The CLI subprocess exercises the real read-only/standalone fast paths
	// before Bootstrap. Every argument is an ordinary unqualified verb.
	bin := filepath.Join(root, "desktop-cli")
	runner, err := os.Executable()
	must(t, err)
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\nexec '"+strings.ReplaceAll(runner, "'", "'\\''")+"' -test.run='^TestEmbeddedCLIProcess$' -- \"$@\"\n"), 0700))
	t.Setenv("ATO_FIXTURE_EXECUTABLE", bin)
	for _, cmd := range [][]string{{"status", string(remote)}, {"trace", string(network)}, {"nodes"}, {"list"}} {
		v := decode[envelope.Result](t, embeddedCLI(t, ctx, cmd...))
		data := string(f.ok(v))
		if cmd[0] == "list" && (!strings.Contains(data, string(remote)) || !strings.Contains(data, string(local))) ||
			cmd[0] == "nodes" && (!strings.Contains(data, "west") || !strings.Contains(data, "local")) ||
			len(cmd) > 1 && !strings.Contains(data, cmd[1]) {
			t.Fatalf("dispatch %v lost binding", cmd)
		}
	}
	f.assertRead(ids)
	t.Run("linked-project", func(t *testing.T) {
		project, err := s.MigrateProjects(ctx, cfg)
		must(t, err)
		actor := auth.LocalCaller()
		issue, err := s.Projects.CreateIssue(ctx, actor, ports.CreateIssue{Project: project.ID, Key: "issue-entry", Title: "Inspect checkout", Objective: "Inspect test data"})
		must(t, err)
		job := ports.QueueIssueDispatch{IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: "queue-entry", Expected: 1}, Repository: alias, Spec: []byte(jsonText(t, body)), Purpose: "inspect checkout"}
		queued, err := s.Projects.QueueIssueDispatch(ctx, actor, job)
		must(t, err)
		sent, err := s.Projects.DispatchProjectIntent(ctx, queued.ID)
		must(t, err)
		if sent.State != ports.DispatchAccepted || sent.Root == "" {
			t.Fatalf("issue dispatch refused: %+v", sent)
		}
		waitIdle(sent.Root)
		ids[sent.Root] = "local"
		link, err := s.Projects.IssueTaskLinks(ctx, actor, issue.ID)
		must(t, err)
		if len(link) != 1 || link[0].Root != sent.Root {
			t.Fatalf("project binding %+v", link)
		}
		f.ok(f.cli("status", string(sent.Root)))
		f.ok(f.rest("GET", "tasks/"+string(sent.Root), nil, ""))
		f.ok(f.tool("status", map[string]any{"task_id": string(sent.Root)}))
		key := []string{"archive", string(sent.Root), "--reason", "reviewed fixture", "--request-id", "entry-archive"}
		if !bytes.Equal(f.ok(f.cli(key...)), f.ok(f.cli(key...))) {
			t.Fatal("archive replay changed receipt")
		}
		if !strings.Contains(string(f.ok(f.cli("history", string(sent.Root)))), "reviewed fixture") ||
			strings.Contains(string(f.ok(f.cli("list"))), string(sent.Root)) ||
			!strings.Contains(string(f.ok(f.cli("list", "--archived"))), string(sent.Root)) {
			t.Fatal("controller archive lost visibility")
		}
		if strings.Contains(string(f.ok(f.tool("status", map[string]any{"task_id": string(sent.Root)}))), "reviewed fixture") {
			t.Fatal("MCP disclosed local history reason")
		}
		f.ok(f.cli("restore", string(sent.Root), "--reason", "show again"))
	})
	t.Run("qualified-links", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "legacy.json")
		must(t, os.WriteFile(path, []byte(`{"local":"desk"}`), 0600))
		t.Setenv("ATO_SOURCES_FILE", path)
		if !strings.Contains(string(f.ok(f.cli("status", "desk:"+string(remote)))), string(remote)) {
			t.Fatal("lost qualified task link")
		}
		if f.cli("status", "desk:"+string(local), "--source", "other").OK || f.cli("stop", "desk:"+string(remote), "--source", "other").OK {
			t.Fatal("resolved a conflicting reference")
		}
		t.Setenv("ATO_SOURCES_FILE", filepath.Join(t.TempDir(), "gone"))
		f.assertRead(ids)
		if f.cli("status", "desk:"+string(remote)).OK {
			t.Fatal("unresolved link fell back to bare ID")
		}
	})
	var workspace ports.TaskID
	t.Run("workspace-evidence", func(t *testing.T) {
		spec := map[string]any{"schema_version": 1, "worker_contract": body["worker_contract"]}
		id := f.taskID(f.rest("POST", "tasks", map[string]any{"spec": spec}, "entry-workspace"))
		waitIdle(id)
		if f.taskID(f.tool("submit", map[string]any{"spec": spec, "request_id": "entry-workspace"})) != id {
			t.Fatal("workspace replay changed identity")
		}
		ids[id] = "local"
		workspace = id
		f.ok(f.tool("status", map[string]any{"task_id": string(id)}))
		viewer := p
		viewer.TaskWorkspaces = false
		restricted := cfg
		restricted.Principals = map[ports.PrincipalID]auth.Principal{viewer.Name: viewer}
		store.Swap(restricted)
		defer store.Swap(cfg)
		if f.rest("GET", "tasks/"+string(id), nil, "").OK {
			t.Fatal("workspace access survived revocation")
		}
		actor := auth.NetworkCaller(viewer, ports.OriginREST, ports.LocalAuthority)
		view := auth.WithPrincipal(auth.WithConfig(ctx, restricted), viewer)
		target := ports.TaskTarget{TaskID: id}
		link := ports.IssueTaskLink{Control: s.ProjectStore.Control(), Root: id, Owner: p.Name, Shared: true, Primary: true}
		shared := ports.WithProjectEvidence(view, actor, link)
		binding, err := s.Projects.Tasks.AuthorizeTask(shared, actor, target, ports.OpStatus)
		must(t, err)
		if binding.ID != id || binding.Owner != p.Name {
			t.Fatal("controller failed to bind the linked workspace")
		}
		if _, err := s.Projects.Tasks.AuthorizeTask(shared, actor, target, ports.OpStop); err == nil {
			t.Fatal("project evidence conferred control")
		}
	})
	filtered := string(f.ok(f.cli("list", "--repo", peer.repo.Root)))
	if !strings.Contains(filtered, string(local)) || strings.Contains(filtered, string(remote)) {
		t.Fatalf("canonical checkout filter %s", filtered)
	}
	f.ok(f.cli("status", string(local), "--command-limit", "1"))
	f.ok(f.cli("cluster", "status", "--task-id", string(local), "--command-limit", "1"))
	if f.cli("status", string(local), "--task-id", string(remote)).OK {
		t.Fatal("conflicting status targets were resolved")
	}
	f.ok(f.rest("GET", "tasks/"+string(network)+"?command_limit=1", nil, ""))
	f.ok(f.tool("status", map[string]any{"task_id": string(network), "command_limit": 1}))
	if !strings.Contains(string(f.ok(f.cli("brief"))), string(remote)) {
		t.Fatal("brief omitted remote task")
	}
	events := decode[ports.TaskChanges](t, f.ok(f.cli("status", string(remote), "--since", "0")))
	if len(events.Events) == 0 {
		t.Fatal("empty authoritative history")
	}
	detail := decode[ports.LifecycleEntry](t, f.ok(f.cli("evidence", events.Events[0].EventID)))
	if detail.TaskID != remote || detail.CommandID == "" || detail.EventID != events.Events[0].EventID {
		t.Fatalf("event owner changed: %+v", detail)
	}
	if f.cli("evidence", detail.EventID, "--task-id", string(local)).OK {
		t.Fatal("cross-task evidence lookup")
	}
	if f.cli("status", "local:"+string(local)).OK || f.cli("stop", "west:"+string(network), "--source", "local").OK {
		t.Fatal("accepted unbound or ambiguous legacy reference")
	}
	if f.cli("cluster", "stop", "--config=", "--task-id", string(network)).OK {
		t.Fatal("empty explicit controller became a local control")
	}
	for id, site := range ids {
		row, e := s.Controller.ClusterTask(ctx, id)
		must(t, e)
		if row.Placement.Node.Node != site || row.Snapshot == nil {
			t.Fatalf("missing dispatch evidence %s %s", id, row.Status)
		}
		if !strings.Contains(string(f.ok(f.cli("trace", string(id)))), string(id)) {
			t.Fatal("missing trace binding")
		}
	}
	t.Run("in-flight-policy", func(t *testing.T) {
		queued := entryPolicyRaces(t, f, store, cfg, local, network, remote, workspace, placed, base, rpcPolicy)
		waitIdle(queued)
		ids[queued] = "west"
	})
	var graphID ports.TaskID
	t.Run("execution-owner", func(t *testing.T) {
		graphID = entryOwnerGraphs(t, f, store, cfg, body, waitIdle)
	})
	t.Run("preparation-grants", func(t *testing.T) {
		revokeDuringPreparation(t, f, cfg, body)
	})
	t.Run("standalone-preparation-grants", func(t *testing.T) {
		ids[revokeBeforeStandalone(t, f, cfg, body)] = "local"
	})
	view := string(f.ok(f.cli("list", "--node", "west")))
	if strings.Contains(view, string(local)) || !strings.Contains(view, string(remote)) {
		t.Fatalf("site filter %s", view)
	}
	inventory := string(f.ok(f.cli("nodes")))
	if !strings.Contains(inventory, "local") || !strings.Contains(inventory, "west") {
		t.Fatalf("inventory %s", inventory)
	}
	f.ok(f.cli("cluster", "nodes"))
	if f.cli("cluster", "list", "--config", filepath.Join(root, "missing.json")).OK || f.cli("list", "--config", filepath.Join(root, "missing.json")).OK {
		t.Fatal("unavailable authority used the desktop ledger")
	}
	if f.cli("list", "--config", filepath.Join(root, "missing.json"), "--config", filepath.Join(root, "different.json")).OK {
		t.Fatal("multiple authorities selected")
	}

	observed, e := s.Controller.ClusterTask(ctx, local)
	must(t, e)
	f.ok(f.cli("wait", string(local), "--timeout", "2s", "--until", string(observed.Status)))
	{
		grant := p
		grant.NodeGrants = nil
		revoked := cfg
		revoked.Principals = map[ports.PrincipalID]auth.Principal{grant.Name: grant}
		store.Swap(revoked)
		if f.tool("status", map[string]any{"task_id": string(remote)}).OK || f.rest("POST", "tasks", placed, "entry-interactive-west").OK {
			t.Fatal("same alias restored revoked site access")
		}
		f.ok(f.rest("GET", "tasks/"+string(local), nil, ""))
		store.Swap(cfg)
	}
	change := map[string]any{"repo": string(alias), "node": "west", "spec": body}
	if reply := f.rest("POST", "tasks", change, "entry-interactive"); reply.OK || reply.Error.Code != ports.ErrRequestConflict {
		t.Fatalf("placement conflict: %+v", reply)
	}
	path := "tasks/" + string(network) + "/stop"
	receipt := f.rest("POST", path, map[string]any{}, "stop-entry")
	f.ok(receipt)
	again := f.tool("stop", map[string]any{"task_id": string(network), "request_id": "stop-entry"})
	f.ok(again)
	control := decode[ports.ControlReceipt](t, receipt.Data)
	replayed := decode[ports.ControlReceipt](t, again.Data)
	if control.Command == nil || replayed.Command == nil || *control.Command != *replayed.Command {
		t.Fatal("control command changed")
	}
	waitIdle(network)
	history, e = s.Controller.CommandHistory(ctx, network, ports.InputPage{})
	must(t, e)
	if len(history.Items) != 2 || history.Items[1].Kind != ports.CommandStop || history.Items[1].ID != *control.Command {
		t.Fatalf("control journal %v", history.Items)
	}
	cliStop := f.ok(f.cli("stop", string(local), "--request-id", "entry-cli-stop"))
	legacyStop := f.ok(f.cli("cluster", "stop", "--task-id", string(local), "--request-id", "entry-cli-stop"))
	currentStop := decode[ports.ControlReceipt](t, cliStop)
	compatStop := decode[ports.ControlReceipt](t, legacyStop)
	if currentStop.Command == nil || compatStop.Command == nil || *currentStop.Command != *compatStop.Command {
		t.Fatal("compatibility replay changed the CLI command")
	}
	waitIdle(local)
	history, err = s.Controller.CommandHistory(ctx, local, ports.InputPage{})
	must(t, err)
	if len(history.Items) != 2 || history.Items[1].Kind != ports.CommandStop || history.Items[1].ID != *currentStop.Command {
		t.Fatalf("compatibility replay duplicated the command: %v", history.Items)
	}
	bad := f.cli("stop", string(local), "--request-id", "")
	if bad.OK {
		t.Fatal("treated an explicitly empty key as an automatic one")
	}
	valid := store.Current()
	p.Repos = map[ports.RepoAlias]bool{}
	p.NodeGrants = nil
	cfg.Principals[p.Name] = p
	store.Swap(cfg)
	for _, reply := range []envelope.Result{f.rest("GET", "tasks/"+string(local), nil, ""), f.tool("status", map[string]any{"task_id": string(remote)}), f.rest("POST", path, map[string]any{}, "stop-entry")} {
		if reply.OK || reply.Error.Code != ports.ErrNotFound || strings.Contains(string(reply.Data), string(local)) {
			t.Fatalf("revoked: %+v", reply)
		}
	}
	visible := string(f.ok(f.rest("GET", "tasks", nil, "")))
	if !strings.Contains(visible, string(workspace)) || strings.Contains(visible, string(local)) || strings.Contains(visible, string(remote)) {
		t.Fatal("repository revocation affected an independent workspace grant")
	}
	p.TaskWorkspaces = false
	cfg.Principals[p.Name] = p
	store.Swap(cfg)
	if strings.Contains(string(f.ok(f.rest("GET", "tasks", nil, ""))), "task-") {
		t.Fatal("revoked page")
	}
	finish()
	must(t, <-heartbeat)
	t.Run("enrollment-policy", func(t *testing.T) {
		enrollmentRaces(t, f, valid, peer, rpcPolicy, peerTask, graphID, placed)
	})
	listener.Close()
	current, e := host.Bootstrap(ctx)
	must(t, e)
	defer current.Close()
	f.options = cli.Options{Host: current, Gateway: current.Gateway}
	if reply := f.cli("run", "--node", "west", "--repo", arg, "--spec", spec); reply.OK {
		t.Fatal("an offline site was replaced")
	}
	f.ok(f.cli("cluster", "status", "--task-id", string(local)))
	rows, e := current.Controller.ClusterTasks(ctx, ports.ListRequest{})
	must(t, e)
	if len(rows) != len(ids) {
		t.Fatalf("got %d admissions", len(rows))
	}
}

func checkControllerStdioBoard(t *testing.T, config string, args []string, ids map[ports.TaskID]ports.NodeID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	exe, err := os.Executable()
	must(t, err)
	t.Setenv("ATO_FIXTURE_EXECUTABLE", exe)
	argv := append([]string{"-test.run=^TestEmbeddedCLIProcess$", "--"}, args...)
	cmd := exec.CommandContext(ctx, exe, append(argv, "--stdio", "--config", config)...)
	cmd.Stderr = os.Stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "board-fixture", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	must(t, err)
	defer session.Close()
	list, err := session.ListTools(ctx, nil)
	must(t, err)
	const tool = "ato_execution_board"
	if !slices.ContainsFunc(list.Tools, func(row *mcp.Tool) bool { return row.Name == tool }) {
		t.Fatal("configured stdio listener did not expose the board")
	}
	for _, node := range []ports.NodeID{"", "west"} {
		filters := map[string]any{}
		if node != "" {
			filters["node"] = node
		}
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: filters})
		must(t, err)
		if result.IsError || len(result.Content) != 1 {
			t.Fatalf("stdio execution board failed for node %q: %+v", node, result.Content)
		}
		reply := decode[envelope.Result](t, []byte(result.Content[0].(*mcp.TextContent).Text))
		requireReply(t, reply, "")
		board := decode[ports.ExecutionBoardPage](t, reply.Data)
		seen := map[ports.TaskID]bool{}
		for _, group := range board.Groups {
			id := group.Root.TaskID
			if ids[id] == "" || node != "" && ids[id] != node || seen[id] {
				t.Fatalf("unexpected task %s for stdio board node %q", id, node)
			}
			seen[id] = true
		}
		for id, site := range ids {
			if (node == "" || site == node) && !seen[id] {
				t.Fatalf("stdio board missing %s on %s", id, site)
			}
		}
	}
}

// The ordinary CLI opens an independent database handle while the REST
// and MCP listener pins the same controller policy.
func sharedEntrypoints(t *testing.T, pg bool) {
	ctx := t.Context()
	type authority interface {
		cluster.ServiceAuthority
		cluster.ParentSchedulerAuthority
		cluster.ParentIndex
		BindNodeHeartbeat(context.Context, ports.NodeObservation, []ports.Repository, ports.SHA256) error
	}
	var db authority
	var nodeAuthority cluster.NodeAuthority
	var ledger ports.IngressStore
	sites := []*maintenanceFixture{newMaintenanceSite(t, "entry", "edge"), newMaintenanceSite(t, "entry", "west")}
	edge, west := sites[0], sites[1]
	git := fixtureGit(t, edge.localFixture)
	git(west.repo.Root, "fetch", edge.repo.Root, string(edge.spec.Base))
	git(west.repo.Root, "reset", "--hard", string(edge.spec.Base))
	west.spec.Base = edge.spec.Base
	config := filepath.Join(t.TempDir(), "controller.json")
	nodes := map[ports.NodeID]postgres.NodeConfig{}
	cfgNodes := map[ports.NodeID]any{}
	grants := map[ports.NodeID]map[ports.RepoAlias]bool{}
	endpoints := map[ports.NodeID]cluster.NodeEndpoint{}
	policyNodes := map[ports.NodeID]any{}
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", fixturePrincipalToken)
	for _, site := range sites {
		id := site.node.Binding.Node
		token := fixtureNodeToken + "-" + string(id)
		key := "ATO_CLUSTER_FIXTURE_" + strings.ToUpper(string(id))
		t.Setenv(key, token)
		listener := httptest.NewUnstartedServer(nil)
		listener.Config.Handler = cluster.RPCHandler{Node: site.node, ControllerToken: token, AllowedHosts: map[string]bool{listener.Listener.Addr().String(): true}}
		defer listener.Close()
		endpoints[id] = cluster.NodeEndpoint{URL: "http://" + listener.Listener.Addr().String(), Token: token}
		cfgNodes[id] = map[string]any{"url": endpoints[id].URL, "allow_http": true, "token_env": key, "repositories": []string{"demo"}, "capacity": 2}
		policyNodes[id] = map[string]any{"url": endpoints[id].URL, "token_sha256": contract.SHA256([]byte(token)), "repositories": []string{"demo"}, "capacity": 2}
		grants[id] = map[ports.RepoAlias]bool{"demo": true}
		nodes[id] = postgres.NodeConfig{Capacity: 2, Repositories: []ports.RepoAlias{"demo"}, TokenSHA: contract.SHA256([]byte(token))}
		site.node.Codec = contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(site.root, "ato")}
		listener.Start()
	}
	doc := map[string]any{"cluster_id": "entry", "dsn_env": "ATO_CLUSTER_FIXTURE_DSN", "stdio_principal": "fixture", "allowed_hosts": []string{"fixture.invalid"},
		"execution_board_enabled": true,
		"nodes":                   cfgNodes, "principals": map[string]any{"fixture": map[string]any{"token_env": "ATO_SERVER_TOKEN_FIXTURE", "scopes": []string{"read", "control", "maintain"}, "grants": map[string][]string{"west": {"demo"}, "edge": {"demo"}}}}}
	if pg {
		pool, pgCtx := privatePostgres(t)
		ctx = pgCtx
		t.Setenv("ATO_CLUSTER_FIXTURE_DSN", pool.Config().ConnString())
		must(t, os.WriteFile(config, []byte(jsonText(t, doc)), 0600))
		requireReply(t, cliReply(t, ctx, cli.Options{}, "cluster", "init", "--config", config), "")
		store := &postgres.Store{Pool: pool, Cluster: "entry", Nodes: nodes, Codec: contract.Codec{}}
		must(t, pool.QueryRow(ctx, "SELECT policy,policy_sha256 FROM ato_cluster.meta").Scan(&store.Policy, &store.PolicySHA))
		must(t, store.EnsureLifecycle(ctx))
		db, nodeAuthority, ledger = store, host.WrapPostgresNodeAuthority(store), store
	} else {
		path := filepath.Join(t.TempDir(), "controller.db")
		doc["sqlite_path"] = path
		delete(doc, "dsn_env")
		must(t, os.WriteFile(config, []byte(jsonText(t, doc)), 0600))
		requireReply(t, cliReply(t, ctx, cli.Options{}, "cluster", "init", "--config", config), "")
		principal := map[string]any{"scopes": []string{"control", "maintain", "read"}, "grants": map[string][]string{"west": {"demo"}, "edge": {"demo"}}, "token_sha256": contract.SHA256([]byte(fixturePrincipalToken))}
		policy, err := contract.CanonicalJSON([]byte(jsonText(t, map[string]any{"nodes": policyNodes, "principals": map[string]any{"fixture": principal}})))
		must(t, err)
		store := &sqlite.Controller{Cluster: "entry", Path: path, Policy: policy, Codec: contract.Codec{}}
		must(t, store.Open(ctx))
		defer store.Close()
		db, nodeAuthority, ledger = store, store, store.Ingress()
	}
	for _, site := range sites {
		b := site.node.Binding
		now := time.Now().UTC()
		o := ports.NodeObservation{Binding: b, Capacity: 2, Repositories: []ports.RepoAlias{"demo"}, Ready: true, Current: true, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &b, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
		site.node.Observation = func(context.Context) (ports.NodeObservation, error) { return o, nil }
		must(t, db.BindNodeHeartbeat(ctx, o, []ports.Repository{site.repo}, nodes[b.Node].TokenSHA))
		site.node.Authority = nodeAuthority
	}
	p := auth.Principal{Name: "fixture", Token: fixturePrincipalToken, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeMaintain: true}, Repos: map[ports.RepoAlias]bool{"demo": true}, Authority: ports.ClusterAuthority}
	rpc := cluster.RPCClient{Cluster: "entry", Endpoints: endpoints}
	service, _, err := cluster.NewController(db, db, db, rpc, map[ports.PrincipalID]cluster.PrincipalGrant{p.Name: {Scopes: p.Scopes, Repositories: grants}}, "entrypoint", time.Minute, 10*time.Second)
	must(t, err)
	gw := host.NewClusterGateway(service, ports.InsightPricing{}, ledger)
	h := (&rest.Service{Gateway: gw, Cluster: true, Config: auth.Config{AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20, Principals: map[ports.PrincipalID]auth.Principal{p.Name: p}}, Ops: catalog.ServerOperations(ports.ClusterAuthority, false), MCPPath: "/mcp"}).NewHandler()
	f := entrySurfaces{t: t, ctx: ctx, handler: h, token: p.Token, config: config}
	ids := map[ports.TaskID]ports.NodeID{}
	for i, site := range sites {
		siteID := site.node.Binding.Node
		contract := map[string]any{"objective": "observe authority", "scope": "temporary checkout", "authorization": "fixture", "acceptance": []any{map[string]any{"id": "check", "kind": "manual", "description": "inspect artifact"}}}
		spec := map[string]any{"schema_version": 1, "repo": "demo", "base_ref": site.spec.Base, "worker_contract": contract}
		path := filepath.Join(site.root, "entry-spec.json")
		must(t, os.WriteFile(path, []byte(jsonText(t, spec)), 0600))
		key := fmt.Sprintf("submission-%d", i)
		id := f.taskID(f.cli("run", "--node", string(siteID), "--repo", "@demo", "--spec", path, "--request-id", key))
		args := map[string]any{"node": string(siteID), "repo": "demo", "request_id": key, "spec": spec}
		if f.taskID(f.tool("submit", args)) != id {
			t.Fatal("MCP replay diverged")
		}
		delete(args, "request_id")
		if f.taskID(f.rest("POST", "tasks", args, key)) != id {
			t.Fatal("REST replay diverged")
		}
		ids[id] = siteID
	}
	f.assertRead(ids)
	if !pg {
		for _, args := range [][]string{{"mcp"}, {"cluster", "mcp"}} {
			t.Run(strings.Join(args, "-")+"-stdio-board", func(t *testing.T) {
				checkControllerStdioBoard(t, config, args, ids)
			})
		}
	}
	// Admission freezes the whole graph up front. Its parent and members
	// remain addressable through the same listener and ordinary commands.
	worker := func(label string) map[string]any {
		return map[string]any{"objective": label, "scope": "temporary checkout", "authorization": "fixture",
			"acceptance": []any{map[string]any{"id": "inspect", "kind": "manual", "description": "inspect artifact"}}}
	}
	graph := map[string]any{"schema_version": 1, "repo": "demo", "base_ref": sites[0].spec.Base, "max_parallel": 1,
		"integration_node_id": "west", "final_node_id": "west", "worker_contract": worker("integrate"),
		"children": []any{
			map[string]any{"child_key": "build", "execution_node_id": "edge", "depends_on": []string{}, "worker_contract": worker("build")},
			map[string]any{"child_key": "package", "execution_node_id": "west", "depends_on": []string{"build"}, "worker_contract": worker("package")},
		}}
	docPath := filepath.Join(t.TempDir(), "graph.json")
	must(t, os.WriteFile(docPath, []byte(jsonText(t, graph)), 0600))
	parent := f.taskID(f.cli("run", "--repo", "@demo", "--spec", docPath, "--request-id", "entry-graph"))
	if f.taskID(f.tool("submit", map[string]any{"repo": "demo", "spec": graph, "request_id": "entry-graph"})) != parent {
		t.Fatal("DAG admission replay diverged")
	}
	snapshot, e := db.Parent(ctx, parent)
	must(t, e)
	if len(snapshot.Children) != 2 || snapshot.Task.ID != parent {
		t.Fatal("authority lost graph")
	}
	child := string(snapshot.Children[0].Task.ID)
	plain := string(parent)
	for _, r := range []envelope.Result{f.cli("list", "--parent-task-id", plain), f.rest("GET", "tasks?parent_task_id="+plain, nil, ""), f.tool("list", map[string]any{"parent_task_id": plain})} {
		if !strings.Contains(string(f.ok(r)), child) || !strings.Contains(string(r.Data), string(snapshot.Final.Task.ID)) {
			t.Fatal("lost graph binding")
		}
	}
	var overview bytes.Buffer
	if cli.Run(ctx, cli.Options{Out: &overview, Err: &overview}, []string{"status", string(parent), "--overview", "--config", config}) != 0 || !strings.Contains(overview.String(), string(parent)) {
		t.Fatalf("parent overview %s", overview.String())
	}
	f.ok(f.cli("status", plain))
	f.ok(f.tool("status", map[string]any{"task_id": plain, "child_task_id": child}))
	stop := f.cli("stop", plain, "--request-id", "entry-graph-stop")
	f.ok(stop)
	repeat := f.rest("POST", "tasks/"+plain+"/stop", map[string]any{}, "entry-graph-stop")
	f.ok(repeat)
	if decode[map[string]any](t, stop.Data)["command_id"] != decode[map[string]any](t, repeat.Data)["command_id"] {
		t.Fatal("parent command replay changed")
	}
	history, e := db.ParentCommandHistory(ctx, parent, ports.InputPage{})
	must(t, e)
	if len(history.Items) != 1 {
		t.Fatalf("parent control count %d", len(history.Items))
	}
}
