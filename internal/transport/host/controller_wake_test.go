package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func TestControllerWakeCapabilities(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const target = "12345678-1234-4234-9234-123456789abc"
	const absent = "55555555-5555-4555-8555-555555555555"
	probe := filepath.Join(root, "codex-fixture")
	t.Setenv("HOME", root)
	t.Setenv("CODEX_HOME", root)
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_THREAD_ID", absent)
	t.Setenv("ATO_QUEUE_BIN", probe)
	t.Setenv("ATO_CODEX_BIN", probe)
	t.Setenv("PATH", root)
	write := func(name, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	// A successful fixture accepts only initialize and one target-bound list.
	write("codex-fixture", `#!/bin/sh
[ "$*" = "app-server --listen stdio://" ] || exit 1
read -r init
case "$init" in *'"experimentalApi":true'*) ;; *) exit 2;; esac
echo '{"id":1,"result":{}}'
read -r initialized
read -r request
case "$request" in *'"method":"thread/queue/list"'*'"limit":1'*'"threadId":"12345678-1234-4234-9234-123456789abc"'*) ;; *) exit 3;; esac
printf '%s\n' 'list' >> "$CODEX_HOME/calls"
IFS= read -r reply < "$CODEX_HOME/reply"
printf '%s\n' "$reply"
`, 0700)

	q, row := newCheckWaitFixture(t, checkWaitInspector{})
	task := row.Summary.Task
	s := &Services{Layout: Layout{StateRoot: root}, Local: q.Store,
		App: &application.Local{Authorization: LocalTrust{Rows: q.Store}}, Gateway: &gateway.Gateway{}}
	var origin ports.SubmissionOrigin
	var reads int
	s.Gateway.Backend.SubmissionOrigin = func(_ context.Context, b ports.TaskBinding) (ports.SubmissionOrigin, error) {
		reads++
		if b.ID != task.ID {
			t.Fatal("looked up an unrelated controller")
		}
		return origin, nil
	}
	check := func(d ports.ControllerWakeDiagnostic, state ports.ControllerReachability, read, delivery ports.WakeCapability) {
		t.Helper()
		c := d.Capabilities
		if d.Reachability != state || c.QueueRead != read || c.NotificationDelivery != delivery ||
			c.NativeWakeAck != ports.WakeUnsupported || c.ReadAck != ports.WakeUnsupported ||
			d.Source == "" || d.ObservedAt.IsZero() {
			t.Fatalf("unexpected controller wake diagnostic %+v", d)
		}
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{target, absent, root, "fixture-private", "rollout.jsonl", "codex-fixture"} {
			if strings.Contains(string(raw), private) {
				t.Fatal("diagnostic disclosed private provider material")
			}
		}
	}
	diagnose := func() ports.ControllerWakeDiagnostic {
		t.Helper()
		d, err := s.ControllerWake(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	global, err := s.NotificationPolicy(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	host := global["controller_wake"].(ports.ControllerWakeDiagnostic)
	check(host, ports.ControllerUnknown, ports.WakeUnknown, ports.WakeUnknown)
	if !host.Capabilities.NotificationCommand || !host.Capabilities.QueueReadCommand {
		t.Fatal("host did not discover the synthetic commands")
	}
	if _, err := s.ControllerWake(ctx, ports.TaskID(target)); err == nil {
		t.Fatal("accepted a raw session as a task ID")
	}
	if _, err := s.ControllerWake(ctx, "task-00000000000000000000000000000002"); err == nil || reads != 0 {
		t.Fatal("unauthorized policy read reached the origin resolver")
	}
	check(diagnose(), ports.ControllerUnbound, ports.WakeUnknown, ports.WakeBlocked)
	origin = ports.SubmissionOrigin{Kind: "codex"}
	check(diagnose(), ports.ControllerUnbound, ports.WakeUnknown, ports.WakeBlocked)
	origin = ports.SubmissionOrigin{Kind: "agy", SessionID: new(target)}
	check(diagnose(), ports.ControllerUnsupported, ports.WakeUnknown, ports.WakeUnsupported)

	origin = ports.SubmissionOrigin{Kind: "codex", SessionID: new(target)}
	t.Run("commands unavailable", func(t *testing.T) {
		t.Setenv("ATO_CODEX_BIN", filepath.Join(root, "missing-codex"))
		check(diagnose(), ports.ControllerProbeUnavailable, ports.WakeUnavailable, ports.WakeUnavailable)
		t.Setenv("ATO_CODEX_BIN", probe)
		t.Setenv("ATO_QUEUE_BIN", filepath.Join(root, "missing-sender"))
		check(diagnose(), ports.ControllerProbeUnavailable, ports.WakeUnknown, ports.WakeUnavailable)
	})
	check(diagnose(), ports.ControllerProbeUnavailable, ports.WakeUnknown, ports.WakeUnknown)
	db, err := sql.Open("sqlite", filepath.Join(root, "state_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE threads(id TEXT PRIMARY KEY, rollout_path TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO threads VALUES (?,?)", target, filepath.Join(root, "rollout.jsonl")); err != nil {
		t.Fatal(err)
	}
	origin.SessionID = new(absent)
	check(diagnose(), ports.ControllerInvalidTarget, ports.WakeUnknown, ports.WakeBlocked)
	origin.SessionID = new(target)
	header := func(id string) {
		write("rollout.jsonl", `{"type":"session_meta","payload":{"id":"`+id+`"}}`+"\n", 0600)
	}
	header(absent)
	check(diagnose(), ports.ControllerInvalidTarget, ports.WakeUnknown, ports.WakeBlocked)
	header(target)
	t.Run("revoked submission route", func(t *testing.T) {
		routes := q.Store.BoardNotifications()
		route := ports.NotificationRoute{ID: contract.SubmissionRouteID(task.ID), Root: task.ID, Task: task.ID,
			Owner: auth.LocalCaller().Principal, Channel: ports.ChannelCodex, Target: target}
		if _, err := routes.PutNotificationRoute(ctx, route); err != nil {
			t.Fatal(err)
		}
		lookup := s.Gateway.Backend.SubmissionOrigin
		defer func() { s.Gateway.Backend.SubmissionOrigin = lookup }()
		s.Gateway.Backend.SubmissionOrigin = submissionOriginLookup(nil, routes)
		if ok, err := routes.RevokeNotificationRoute(ctx, route.Owner, route.ID); err != nil || !ok {
			t.Fatalf("revoke fixture route: %v", err)
		}
		check(diagnose(), ports.ControllerUnbound, ports.WakeUnknown, ports.WakeBlocked)
	})
	write("settings.json", `{"notifications_enabled":false}`, 0600)
	check(diagnose(), ports.ControllerMuted, ports.WakeUnknown, ports.WakeBlocked)
	write("settings.json", "{}", 0600)
	if _, err := s.TaskNotificationPolicy(ctx, task.ID, new(true)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "calls")); !os.IsNotExist(err) {
		t.Fatal("listed a queue without a verified, enabled diagnostic request")
	}
	for _, tc := range []struct {
		name, reply    string
		state          ports.ControllerReachability
		read, delivery ports.WakeCapability
	}{
		{"busy", `{"id":2,"result":{"data":[{"body":"fixture-private"}]}}`, ports.ControllerQueueOccupied, ports.WakeSupported, ports.WakeBlocked},
		{"unsupported", `{"id":2,"error":{"code":-32601,"message":"fixture-private"}}`, ports.ControllerUnsupported, ports.WakeUnsupported, ports.WakeBlocked},
		{"unavailable", `{"id":2,"error":{"code":-32603,"message":"fixture-private"}}`, ports.ControllerProbeUnavailable, ports.WakeUnavailable, ports.WakeUnknown},
		{"unknown list", `{"id":2,"result":{"data":null}}`, ports.ControllerProbeUnavailable, ports.WakeUnavailable, ports.WakeUnknown},
		{"empty", `{"id":2,"result":{"data":[]}}`, ports.ControllerCanAttempt, ports.WakeSupported, ports.WakeAttemptable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write("reply", tc.reply+"\n", 0600)
			view, err := s.TaskNotificationPolicy(ctx, task.ID, nil)
			if err != nil || view["task_failure_muted"] != true {
				t.Fatalf("task notification preference unavailable: %v", err)
			}
			d := view["controller_wake"].(ports.ControllerWakeDiagnostic)
			if d.Source != "codex_queue_list" && !(tc.state == ports.ControllerProbeUnavailable && d.Source == "codex_queue_slot") {
				t.Fatalf("unexpected source %s", d.Source)
			}
			check(d, tc.state, tc.read, tc.delivery)
		})
	}
	calls, err := os.ReadFile(filepath.Join(root, "calls"))
	if err != nil || string(calls) != strings.Repeat("list\n", 5) {
		t.Fatal("expected exactly one read-only request per authorized Codex sample")
	}
	t.Run("pending local workflow members", func(t *testing.T) {
		workflow := wakeLocalWorkflow(t, s, target)
		write("reply", `{"id":2,"result":{"data":[]}}`+"\n", 0600)
		for _, member := range []ports.TaskBinding{workflow.Children[0].Task, workflow.Final.Task} {
			if _, err := s.Local.Task(ctx, member.ID); !ports.Is(err, ports.ErrNotFound) {
				t.Fatalf("expected workflow registration alone, got %v", err)
			}
			view, err := s.TaskNotificationPolicy(ctx, member.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, exists := view["task_failure_muted"]; exists || view["repo"] != workflow.Task.Repository.Root {
				t.Fatal("workflow policy invented a standalone preference or lost the local checkout")
			}
			check(view["controller_wake"].(ports.ControllerWakeDiagnostic), ports.ControllerCanAttempt, ports.WakeSupported, ports.WakeAttemptable)
		}
	})
	t.Run("embedded workflow placement and privacy", func(t *testing.T) {
		embedded, workflow := wakeEmbeddedWorkflow(t, s, target)
		policy := func(id ports.TaskID, muted bool, state ports.ControllerReachability) {
			t.Helper()
			view, err := embedded.TaskNotificationPolicy(ctx, id, nil)
			if err != nil {
				t.Fatal(err)
			}
			if view["repo"] != "fixture" || view["task_id"] != id || view["repo_muted"] != muted ||
				view["notification_mode"] == nil || view["notifications_enabled"] == nil || view["muted_repos"] == nil {
				t.Fatal("missing public policy fields or wrong site selected")
			}
			if _, exists := view["task_failure_muted"]; exists {
				t.Fatal("workflow member inherited a standalone preference")
			}
			if view["controller_wake"].(ports.ControllerWakeDiagnostic).Reachability != state {
				t.Fatalf("unexpected placement policy for %s, want %v", id, state)
			}
			raw, err := json.Marshal(view)
			if err != nil || strings.Contains(string(raw), "fixture-private") || strings.Contains(string(raw), target) ||
				strings.Contains(string(raw), root) || strings.Contains(string(raw), "rollout.jsonl") {
				t.Fatal("complete policy exposed controller or placement material")
			}
		}
		write("reply", `{"id":2,"result":{"data":[]}}`+"\n", 0600)
		policy(workflow.Task.ID, false, ports.ControllerCanAttempt)
		write("settings.json", `{"muted_repos":[{"repo":"/fixture-private/integration"}]}`, 0600)
		policy(workflow.Task.ID, true, ports.ControllerMuted)
		for _, id := range []ports.TaskID{workflow.Children[0].Task.ID, workflow.Final.Task.ID} {
			policy(id, false, ports.ControllerCanAttempt)
		}
		write("settings.json", `{"muted_repos":["/fixture-private/execution"]}`, 0600)
		policy(workflow.Children[0].Task.ID, true, ports.ControllerMuted)
		policy(workflow.Final.Task.ID, true, ports.ControllerMuted)
		policy(workflow.Task.ID, false, ports.ControllerCanAttempt)
		write("settings.json", "{}", 0600)
		t.Run("running final stage on a peer", func(t *testing.T) {
			final := wakeRemoteFinal(t, embedded.Controller, target)
			if _, err := embedded.Controller.ClusterTask(ctx, final.ID); !ports.Is(err, ports.ErrNotFound) {
				t.Fatalf("unexpected standalone controller row for remote execution: %v", err)
			}
			policy(final.ID, false, ports.ControllerCanAttempt)
		})
		if _, err := embedded.TaskNotificationPolicy(ctx, workflow.Final.Task.ID, new(true)); !ports.Is(err, ports.ErrNotFound) {
			t.Fatalf("unexpected final-stage preference write result %v", err)
		}
		ledger := embedded.Controller.BoardNotifications()
		if ok, err := ledger.RevokeNotificationRoute(ctx, workflow.Task.Owner, contract.SubmissionRouteID(workflow.Task.ID)); err != nil || !ok {
			t.Fatalf("revoking synthetic parent route: %v", err)
		}
		policy(workflow.Task.ID, false, ports.ControllerUnbound)
		write("settings.json", `{"notifications_enabled":false}`, 0600)
		policy(workflow.Task.ID, false, ports.ControllerMuted)
		write("settings.json", "{}", 0600)
	})
	t.Run("cluster authority and late evidence", func(t *testing.T) {
		testClusterWake(t, s, task, target, absent, write, check)
	})
	t.Run("standalone controller enrollment", func(t *testing.T) {
		ctx := t.Context()
		owner := auth.Principal{Name: "owner", Authority: ports.ClusterAuthority, DSHSession: ports.DSHSessionID("session-" + target),
			Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}}
		caller := auth.NetworkCaller(owner, ports.OriginMCP, ports.ClusterAuthority)
		pinned := auth.WithPrincipal(auth.WithConfig(ctx, auth.Config{Principals: map[ports.PrincipalID]auth.Principal{owner.Name: owner}}), owner)
		token := contract.SHA256([]byte("wake-fixture"))
		node := record.ClusterNodeConfig{Capacity: 1, TokenSHA: token, Repositories: []ports.RepoAlias{"fixture"}}
		policy, err := record.JSON(map[string]any{
			"nodes": map[string]record.ClusterNodeConfig{"integration": node, "local": node},
			"principals": map[string]any{"owner": map[string]any{
				"scopes": []string{"read", "control"}, "dsh_session_id": owner.DSHSession,
				"grants": map[string][]string{"integration": {"fixture"}, "local": {"fixture"}},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		db := &sqlite.Controller{Path: filepath.Join(t.TempDir(), "controller.db"), Cluster: "fixture", Codec: contract.Codec{}, Policy: record.Document(policy)}
		if _, err := db.Initialize(ctx); err != nil {
			t.Fatal(err)
		}
		if err := db.Open(ctx); err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for id, repo := range map[ports.NodeID]ports.Repository{
			"integration": {Alias: "fixture", Root: "/fixture-private/integration", Key: "fixture-private-integration-key"},
			"local":       {Alias: "fixture", Root: "/fixture-private/execution", Key: "fixture-private-execution-key"},
		} {
			b := ports.NodeBinding{Cluster: db.Cluster, Node: id, Instance: ports.InstanceID("fixture-" + id)}
			o := ports.NodeObservation{Binding: b, Repositories: node.Repositories, ObservedAt: new(time.Now().UTC()), Ready: true}
			if err := db.BindNodeHeartbeat(ctx, o, []ports.Repository{repo}, token); err != nil {
				t.Fatal(err)
			}
		}
		doc := wakeClusterDefinition(t, "local")
		p, err := db.CreateParent(ctx, ports.ParentAdmission{
			Definition: ports.ParentDefinition{Document: doc},
			Request:    ports.RequestIntent{Caller: caller, Operation: ports.OpSubmit, Key: "wake-static", Digest: contract.SHA256(doc)},
			Origin:     ports.SubmissionOrigin{Kind: "dsh", SessionID: new(string(caller.DSHSession))},
		})
		if err != nil {
			t.Fatal(err)
		}
		grants := cluster.Grants{Authority: db, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
			owner.Name: {Scopes: owner.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{
				"integration": {"fixture": true}, "local": {"fixture": true},
			}},
		}}
		g := NewClusterGateway(cluster.Service{Authority: db, Auth: grants}, ports.InsightPricing{}, nil)
		d, err := s.Layout.ClusterControllerWake(pinned, g, caller, p.Final.Task.ID)
		if err != nil {
			t.Fatal(err)
		}
		check(d, ports.ControllerPullOnly, ports.WakeUnsupported, ports.WakeUnsupported)
	})
}

func wakeLocalWorkflow(t *testing.T, s *Services, target string) ports.ParentSnapshot {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "tasks.db")
	if err := sqlite.InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.InitializeParents(ctx, path); err != nil {
		t.Fatal(err)
	}
	parents, err := sqlite.OpenParents(ctx, path, contract.Codec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { parents.Close() })
	s.App.Authorization = LocalTrust{Rows: s.Local, Parents: parents}
	s.Gateway.Backend.SubmissionOrigin = func(ctx context.Context, b ports.TaskBinding) (ports.SubmissionOrigin, error) {
		p, err := parents.Parent(ctx, b.ID)
		return record.ParentSubmissionOrigin(p), err
	}
	doc := parentfixture.Frozen(t, ports.JSONDocument(`{"max_parallel":1,"parent":{},"nodes":[{"id":"member","spec":{}}]}`))
	workflow, err := parents.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: doc},
		Request:    ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpSubmit, Key: "local-wake", Digest: contract.SHA256(doc)},
		Origin:     ports.SubmissionOrigin{Kind: "codex", SessionID: &target},
	})
	if err != nil {
		t.Fatal(err)
	}
	return workflow
}

func wakeEmbeddedWorkflow(t *testing.T, local *Services, target string) (*Services, ports.ParentSnapshot) {
	t.Helper()
	ctx := t.Context()
	store, err := sqlite.EmbeddedController(filepath.Join(t.TempDir(), "control.db"), contract.Codec{}, contract.SHA256([]byte("local")), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Open(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	peer := sqlite.EmbeddedPeer{ClusterNodeConfig: record.ClusterNodeConfig{Capacity: 1,
		TokenSHA: contract.SHA256([]byte("integration")), Repositories: []ports.RepoAlias{"fixture"}},
		URL: "https://fixture.invalid", TokenEnv: "ATO_SYNTHETIC_PEER", Grants: []ports.RepoAlias{"fixture"}}
	if err := store.ConfigureEmbeddedPeers(ctx, store.EmbeddedPolicyDigest(), map[ports.NodeID]sqlite.EmbeddedPeer{"integration": peer}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Open(ctx); err != nil {
		t.Fatal(err)
	}
	binding := ports.NodeBinding{Cluster: store.Cluster, Node: "local", Instance: "fixture-local"}
	execution := ports.Repository{Alias: "fixture", Root: "/fixture-private/execution", Key: "fixture-private-execution-key"}
	if _, err := store.EmbeddedRepositories(ctx, binding, &execution); err != nil {
		t.Fatal(err)
	}
	integration := ports.Repository{Alias: "fixture", Root: "/fixture-private/integration", Key: "fixture-private-integration-key"}
	sample := ports.NodeObservation{Binding: ports.NodeBinding{Cluster: store.Cluster, Node: "integration", Instance: "fixture-remote"},
		Repositories: peer.Repositories, ObservedAt: new(time.Now().UTC()), Ready: true}
	if err := store.BindNodeHeartbeat(ctx, sample, []ports.Repository{integration}, peer.TokenSHA); err != nil {
		t.Fatal(err)
	}
	doc := wakeClusterDefinition(t, "local")
	workflow, err := store.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: doc},
		Request:    ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpSubmit, Key: "cluster-wake", Digest: contract.SHA256(doc)},
		Origin:     ports.SubmissionOrigin{Kind: "codex", SessionID: &target},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &Services{Layout: local.Layout, Local: local.Local, App: &application.Local{NodeStore: true},
		Runtime: &RuntimeHost{}, Controller: store, Gateway: &gateway.Gateway{}}
	s.Gateway.Backend.SubmissionOrigin = submissionOriginLookup(store, store.BoardNotifications())
	return s, workflow
}

func wakeClusterDefinition(t *testing.T, final ports.NodeID) ports.JSONDocument {
	t.Helper()
	return parentfixture.Frozen(t, ports.JSONDocument(`{"max_parallel":1,"parent":{},"repo_alias":"fixture",
		"repo_root":"fixture","repo_key":"fixture","integration_node_id":"integration","final_node_id":"`+string(final)+`",
		"bindings":{"integration":{"root":"/fixture-private/integration","key":"fixture-private-integration-key"},
			"local":{"root":"/fixture-private/execution","key":"fixture-private-execution-key"}},
		"nodes":[{"id":"member","node_id":"local","spec":{}}]}`))
}

func wakeRemoteFinal(t *testing.T, store *sqlite.Controller, target string) ports.TaskBinding {
	t.Helper()
	ctx := t.Context()
	doc := wakeClusterDefinition(t, "integration")
	before, err := store.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: doc},
		Request:    ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpSubmit, Key: "remote-final", Digest: contract.SHA256(doc)},
		Origin:     ports.SubmissionOrigin{Kind: "codex", SessionID: &target},
	})
	if err != nil {
		t.Fatal(err)
	}
	lease, _, err := store.ClaimActiveParent(ctx, before.Task.ID, "fixture-owner", time.Minute)
	if err != nil || lease == nil {
		t.Fatalf("claim fixture: %v", err)
	}
	defer store.ReleaseParent(ctx, *lease)
	state, err := record.Decode[record.Object](string(before.Document))
	if err != nil {
		t.Fatal(err)
	}
	nodes := record.Get[map[string]record.Object](state, "nodes")
	for key, value := range map[string]any{"state": "running", "generation": 1, "run_id": "run-00000000000000000000000000000007"} {
		if err := nodes[record.Final].Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.Set("nodes", nodes); err != nil {
		t.Fatal(err)
	}
	after := before
	after.Document, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTransition(ctx, ports.ParentTransition{Before: before, After: after, Lease: lease}); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Parent(ctx, before.Task.ID)
	if err != nil || saved.Final.State != "running" || saved.Final.RunID == nil || *saved.Definition.FinalExecution != "integration" {
		t.Fatalf("missing running member at synthetic peer: %v", err)
	}
	return saved.Final.Task
}

// Only the standalone placement is synthetic. Members, parent origins,
// grants and subscription revocation run through the controller interfaces.
type wakeAuthority struct {
	*sqlite.Controller
	standalone ports.ClusterTask
}

func (a wakeAuthority) ClusterTask(ctx context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if id == a.standalone.Task.ID {
		return a.standalone, nil
	}
	return a.Controller.ClusterTask(ctx, id)
}

func testClusterWake(t *testing.T, s *Services, task ports.TaskBinding, target, absent string,
	write func(string, string, os.FileMode),
	check func(ports.ControllerWakeDiagnostic, ports.ControllerReachability, ports.WakeCapability, ports.WakeCapability),
) {
	t.Helper()
	ctx := t.Context()
	embedded, workflow := wakeEmbeddedWorkflow(t, s, target)
	operator := auth.Principal{Name: "operator", Authority: ports.ClusterAuthority,
		Scopes:              map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true},
		NotificationTargets: map[ports.NotificationChannel][]string{ports.ChannelCodex: {target}}}
	caller := auth.NetworkCaller(operator, ports.OriginCLI, operator.Authority)
	request := auth.WithPrincipal(ctx, operator)
	standalone := ports.ClusterTask{Task: task, Placement: ports.Placement{Repo: "fixture", Node: ports.NodeBinding{Node: "local"}}}
	authority := wakeAuthority{Controller: embedded.Controller, standalone: standalone}
	grants := cluster.Grants{Authority: authority, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		operator.Name: {Scopes: operator.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{
			"local": {"fixture": true}, "integration": {"fixture": true},
		}},
	}}
	g := NewClusterGateway(cluster.Service{Authority: authority, Auth: grants}, ports.InsightPricing{}, nil)
	routes := authority.BoardNotifications()
	route := ports.NotificationRoute{ID: contract.SubmissionRouteID(task.ID), Root: task.ID, Task: task.ID,
		Owner: operator.Name, Channel: ports.ChannelCodex, Target: target}
	if _, err := routes.PutNotificationRoute(ctx, route); err != nil {
		t.Fatal(err)
	}
	diagnose := func(ctx context.Context, c ports.Caller, id ports.TaskID) ports.ControllerWakeDiagnostic {
		t.Helper()
		d, err := s.Layout.ClusterControllerWake(ctx, g, c, id)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	write("reply", `{"id":2,"result":{"data":[]}}`+"\n", 0600)
	t.Run("standalone grant and submission subscription", func(t *testing.T) {
		if _, err := s.Layout.ClusterControllerWake(ctx, g, caller, task.ID); !ports.Is(err, ports.ErrForbidden) {
			t.Fatalf("missing principal accepted: %v", err)
		}
		check(diagnose(request, caller, task.ID), ports.ControllerCanAttempt, ports.WakeSupported, ports.WakeAttemptable)
	})
	t.Run("route withdrawn before publishing empty list", func(t *testing.T) {
		before, err := os.ReadFile(filepath.Join(s.Layout.StateRoot, "calls"))
		if err != nil {
			t.Fatal(err)
		}
		resolve := g.Backend.SubmissionOrigin
		defer func() { g.Backend.SubmissionOrigin = resolve }()
		lookups := 0
		g.Backend.SubmissionOrigin = func(ctx context.Context, b ports.TaskBinding) (ports.SubmissionOrigin, error) {
			lookups++
			if lookups == 2 {
				after, err := os.ReadFile(filepath.Join(s.Layout.StateRoot, "calls"))
				if err != nil || string(after) != string(before)+"list\n" {
					t.Fatal("the binding was not checked after the list")
				}
				if ok, err := routes.RevokeNotificationRoute(ctx, operator.Name, route.ID); err != nil || !ok {
					t.Fatalf("revoke origin: %v", err)
				}
			}
			return resolve(ctx, b)
		}
		d := diagnose(request, caller, task.ID)
		check(d, ports.ControllerUnknown, ports.WakeUnknown, ports.WakeUnknown)
		if lookups != 2 || d.Source == "codex_queue_list" {
			t.Fatal("published stale list result")
		}
		check(diagnose(request, caller, task.ID), ports.ControllerUnbound, ports.WakeUnknown, ports.WakeBlocked)
	})
	// Admit the cluster operator's workflow against the same frozen sites.
	principal := operator
	principal.DSHSession = ports.DSHSessionID("session-" + target)
	mcp := auth.NetworkCaller(principal, ports.OriginMCP, ports.ClusterAuthority)
	config := func(p auth.Principal) context.Context {
		return auth.WithPrincipal(auth.WithConfig(ctx, auth.Config{Principals: map[ports.PrincipalID]auth.Principal{p.Name: p}}), p)
	}
	grant := sqlite.EmbeddedGrant{Read: true, Control: true, Session: principal.DSHSession,
		Remote:    map[ports.NodeID][]ports.RepoAlias{"integration": {"fixture"}},
		Checkouts: []ports.Repository{workflow.Definition.NodeRepositories["local"]}}
	if err := authority.ReplaceExecutionGrants(ctx, map[ports.PrincipalID]sqlite.EmbeddedGrant{operator.Name: grant}); err != nil {
		t.Fatal(err)
	}
	admit := func(c ports.Caller, origin ports.SubmissionOrigin) ports.ParentSnapshot {
		t.Helper()
		p, err := authority.CreateParent(ctx, ports.ParentAdmission{
			Definition: workflow.Definition, Origin: origin,
			Request: ports.RequestIntent{Caller: c, Operation: ports.OpSubmit, Key: "wake-" + ports.RequestKey(origin.Kind), Digest: workflow.Definition.Digest},
		})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := admit(caller, ports.SubmissionOrigin{Kind: "codex", SessionID: &target})
	t.Run("cluster execution sites and final member", func(t *testing.T) {
		for _, id := range []ports.TaskID{p.Children[0].Task.ID, p.Final.Task.ID} {
			check(diagnose(request, caller, id), ports.ControllerCanAttempt, ports.WakeSupported, ports.WakeAttemptable)
		}
	})
	t.Run("stale controller session after provider reply", func(t *testing.T) {
		before, err := os.ReadFile(filepath.Join(s.Layout.StateRoot, "calls"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { g.Backend.CheckTaskSession = nil }()
		stale := false
		g.Backend.CheckTaskSession = func(ctx context.Context) error {
			after, err := os.ReadFile(filepath.Join(s.Layout.StateRoot, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			if len(after) > len(before) {
				stale = true
				return contract.Error(ports.ErrBindingChanged, nil)
			}
			return nil
		}
		check(diagnose(request, caller, p.Final.Task.ID), ports.ControllerUnknown, ports.WakeUnknown, ports.WakeUnknown)
		if !stale {
			t.Fatal("controller session fence missed the late response")
		}
	})
	t.Run("site withdrawn before publishing occupied list", func(t *testing.T) {
		write("reply", `{"id":2,"result":{"data":[{"body":"fixture-private"}]}}`+"\n", 0600)
		for _, denied := range []ports.TaskID{p.Children[0].Task.ID, p.Task.ID} {
			authz := g.Backend.Authorizer
			matches := 0
			g.Backend.Authorizer = waitAuthorize(func(ctx context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
				if req.Task.TaskID == denied {
					matches++
					if matches == 2 {
						delete(grants.Principals[operator.Name].Repositories, "integration")
					}
				}
				return authz.Authorize(ctx, req)
			})
			check(diagnose(request, caller, p.Children[0].Task.ID), ports.ControllerUnknown, ports.WakeUnknown, ports.WakeUnknown)
			if matches != 2 {
				t.Fatal("missing member or root reauthorization")
			}
			g.Backend.Authorizer = authz
			if _, err := s.Layout.ClusterControllerWake(request, g, caller, p.Final.Task.ID); !ports.Is(err, ports.ErrNotFound) {
				t.Fatalf("withdrawn site grant accepted: %v", err)
			}
			grants.Principals[operator.Name].Repositories["integration"] = map[ports.RepoAlias]bool{"fixture": true}
		}
	})
	pull := admit(mcp, ports.SubmissionOrigin{Kind: "dsh", SessionID: new(string(mcp.DSHSession))})
	// Keep both request snapshots and gateway grants fixed while changing
	// only the registration used by the controller's pull authorization.
	pinned := config(principal)
	members := []ports.TaskID{pull.Task.ID, pull.Children[0].Task.ID, pull.Final.Task.ID}
	checkPull := func(t *testing.T, want ports.ControllerReachability) {
		t.Helper()
		for _, id := range members {
			d := diagnose(pinned, mcp, id)
			if d.Reachability != want || (d.Source == "dsh_registration") != (want == ports.ControllerPullOnly) {
				t.Fatalf("reachability %s from %s, want %s", d.Reachability, d.Source, want)
			}
			check(d, want, ports.WakeUnsupported, ports.WakeUnsupported)
		}
	}
	replaceGrant := func(t *testing.T, current sqlite.EmbeddedGrant) {
		t.Helper()
		if err := authority.ReplaceExecutionGrants(ctx, map[ports.PrincipalID]sqlite.EmbeddedGrant{operator.Name: current}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("live registration and rotated owner session", func(t *testing.T) {
		checkPull(t, ports.ControllerPullOnly)
		check(diagnose(request, caller, pull.Final.Task.ID), ports.ControllerUnknown, ports.WakeUnsupported, ports.WakeUnsupported)
		check(diagnose(auth.WithPrincipal(ctx, principal), mcp, pull.Task.ID), ports.ControllerUnknown, ports.WakeUnsupported, ports.WakeUnsupported)
		changed := principal
		changed.DSHSession = ports.DSHSessionID("session-" + absent)
		rotatedGrant := grant
		rotatedGrant.Session = changed.DSHSession
		replaceGrant(t, rotatedGrant)
		checkPull(t, ports.ControllerUnknown)
		replacement := auth.NetworkCaller(changed, ports.OriginMCP, ports.ClusterAuthority)
		for _, id := range members {
			check(diagnose(config(changed), replacement, id), ports.ControllerUnknown, ports.WakeUnsupported, ports.WakeUnsupported)
			// An authenticated request can still carry the session pinned at
			// admission while the active principal has a different registration.
			rotated := auth.WithPrincipal(config(changed), principal)
			check(diagnose(rotated, mcp, id), ports.ControllerUnknown, ports.WakeUnsupported, ports.WakeUnsupported)
		}
	})
	t.Run("withdrawn workflow site with matching registration", func(t *testing.T) {
		revoked := grant
		revoked.Remote = nil
		replaceGrant(t, revoked)
		checkPull(t, ports.ControllerUnknown)
		revoked = grant
		revoked.Control = false
		replaceGrant(t, revoked)
		checkPull(t, ports.ControllerUnknown)
	})
	t.Run("withdrawn registration and member grant", func(t *testing.T) {
		replaceGrant(t, grant)
		checkPull(t, ports.ControllerPullOnly)
		if err := authority.ReplaceExecutionGrants(ctx, nil); err != nil {
			t.Fatal(err)
		}
		checkPull(t, ports.ControllerUnknown)
		check(diagnose(config(operator), caller, pull.Final.Task.ID), ports.ControllerUnknown, ports.WakeUnsupported, ports.WakeUnsupported)
		check(diagnose(auth.WithPrincipal(config(operator), principal), mcp, pull.Children[0].Task.ID), ports.ControllerUnknown, ports.WakeUnsupported, ports.WakeUnsupported)
		delete(grants.Principals[operator.Name].Repositories, "local")
		if _, err := s.Layout.ClusterControllerWake(config(principal), g, mcp, pull.Final.Task.ID); !ports.Is(err, ports.ErrNotFound) {
			t.Fatalf("accepted withdrawn member grant: %v", err)
		}
	})
}
