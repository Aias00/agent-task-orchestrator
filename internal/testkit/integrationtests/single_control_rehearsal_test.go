package integrationtests

import (
	"context"
	"encoding/json"
	"encoding/pem"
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
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/web/workbench"
)

// TestSingleControlRehearsal correlates the same admissions across the public
// transports, durable authority, execution journals and signed-in board.
func TestSingleControlRehearsal(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	for _, name := range []string{"ATO_SOURCES_FILE", "ATO_TASK_SOURCES_FILE", "ATO_REPO_ROOT", "ATO_REPO_ALIAS",
		"CODEX_THREAD_ID", "ATO_SUBMISSION_KIND", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Setenv(name, "")
		must(t, os.Unsetenv(name))
	}
	t.Run("empty-desktop", rehearseDesktop)
	matrix := func(t *testing.T, shared bool) {
		t.Run("two-sites", func(t *testing.T) { rehearseAuthority(t, shared) })
		t.Run("history", func(t *testing.T) { testSingleControlControllerMigration(t, shared) })
	}
	t.Run("sqlite", func(t *testing.T) { matrix(t, false) })
	t.Run("legacy-desktop", testSingleControlDesktopMigration)
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres", func(t *testing.T) { matrix(t, true) })
	} else {
		t.Log("Only SQLite selected. The deployment matrix requires ATO_INTEGRATION_POSTGRES=1 on the execution host.")
	}
}

func rehearsalSpec(t *testing.T, site *maintenanceFixture, name, check string) map[string]any {
	t.Helper()
	return map[string]any{"schema_version": 1, "repo": site.repo.Alias, "base_ref": site.spec.Base,
		"worker_contract": map[string]any{"objective": name, "scope": "isolated checkout", "authorization": "offline fixture only", "max_attempts": 1,
			"acceptance": []any{map[string]any{"id": "fixture", "kind": "command", "description": "check generated file",
				"checks": [][]string{{"/bin/sh", "-ec", check}}}}}}
}

type rehearsalRun struct {
	node    ports.NodeID
	id      ports.RunID
	receipt string
}

func witnessRun(t *testing.T, db ports.ControllerAuthority, node *cluster.Node, store *sqlite.Local, id ports.TaskID) rehearsalRun {
	t.Helper()
	ctx := t.Context()
	row, err := db.ClusterTask(ctx, id)
	must(t, err)
	if row.Snapshot == nil || row.Status != "completed" || row.Placement.Reserved || row.Task.ID != id || row.Placement.Node != node.Binding || row.Task.ControlEpoch == nil {
		t.Fatalf("unsettled placement %s: %s %+v fault=%v", id, row.Status, row.Placement, row.Fault)
	}
	log, err := db.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	if len(log.Items) != 1 || log.Items[0].State != ports.CommandAcknowledged || log.Items[0].Kind != ports.CommandSubmit || log.Items[0].TaskID != id {
		t.Fatalf("expected exactly one acknowledged submit for %s: %+v", id, log.Items)
	}
	cmd := log.Items[0]
	journal, err := node.Journal.ReadCommand(ctx, ports.NodeFence{Binding: node.Binding, TaskID: id, Epoch: *row.Task.ControlEpoch, Version: cmd.Version}, cmd)
	must(t, err)
	checkpoint := embeddedCheckpoint(t, row)
	if !checkpoint.Execution.Verified || checkpoint.Execution.Run == "" {
		t.Fatalf("missing verified execution for %s", id)
	}
	run := checkpoint.Execution.Run
	if journal == nil || journal.State != ports.EffectApplied || !ports.Equal(journal.RunID, &run) {
		t.Fatalf("task %s command %s run %s: execution journal or controller checkpoint disagrees", id, cmd.ID, run)
	}
	for _, raw := range []ports.JSONDocument{cmd.Result, journal.Receipt} {
		reply := decode[envelope.Result](t, raw)
		requireReply(t, reply, "")
		v := decode[struct {
			Run   ports.RunID  `json:"run_id"`
			Local ports.TaskID `json:"local_task_id"`
		}](t, reply.Data)
		if v.Run != run || v.Local != row.Placement.LocalTaskID {
			t.Fatalf("placement %s command %s has a foreign receipt: %+v", id, cmd.ID, v)
		}
	}
	runs, err := store.Runs(ctx, row.Placement.LocalTaskID)
	must(t, err)
	if len(runs) != 1 || runs[0].Binding.RunID != run || runs[0].Binding.Task.ID != id || runs[0].State != ports.RunSettled || runs[0].Launch == nil || !runs[0].Launch.Claimed || runs[0].Executor == nil {
		t.Fatalf("task %s has %d node runs, expected one settled run %s", id, len(runs), run)
	}
	checks, err := store.CurrentChecks(ctx, row.Placement.LocalTaskID, &run)
	must(t, err)
	if len(checks) != 1 || checks[0].Criterion != "fixture" || checks[0].State != "passed" || checks[0].Proof.ReceiptID == "" ||
		len(checks[0].Invocations) != 1 || !checks[0].Invocations[0].Passed || checks[0].Invocations[0].ExitCode != 0 {
		t.Fatalf("missing command check on %s run %s: %+v", id, run, checks)
	}
	proof := checks[0].Proof
	if proof.Binding.TaskID != row.Placement.LocalTaskID || !ports.Equal(proof.Binding.RunID, &run) {
		t.Fatalf("host check bound to a different execution for %s", id)
	}
	t.Logf("task=%s node=%s instance=%s command=%s epoch=%d run=%s receipt=%s", id, node.Binding.Node, node.Binding.Instance, cmd.ID, *row.Task.ControlEpoch, run, proof.ReceiptID)
	return rehearsalRun{node.Binding.Node, run, proof.ReceiptID}
}

type rehearsalSession struct {
	send    boardRequest
	call    boardCall
	refresh func(*testing.T, string)
}

func checkRehearsalViews(t *testing.T, f entrySurfaces, board rehearsalSession, db ports.ControllerAuthority, runs map[ports.TaskID]rehearsalRun) {
	t.Helper()
	rows, err := db.ClusterTasks(t.Context(), ports.ListRequest{})
	must(t, err)
	if len(rows) != len(runs) {
		t.Fatalf("authority has %d rows for %d admissions", len(rows), len(runs))
	}
	ids := map[ports.TaskID]ports.NodeID{}
	for _, row := range rows {
		id := row.Task.ID
		r, ok := runs[id]
		if !ok || ids[id] != "" || row.Placement.Node.Node != r.node || embeddedCheckpoint(t, row).Execution.Run != r.id {
			t.Fatalf("unexpected control row %s", id)
		}
		ids[id] = r.node
	}
	f.assertRead(ids)
	read := func(query string) ports.ExecutionBoardPage {
		raw := board.call("GET", "execution-board"+query, nil, "")
		if strings.Contains(string(raw), `"task_source"`) || strings.Contains(string(raw), `"task_ref"`) {
			t.Fatal("qualified identity leaked onto the default board")
		}
		return decode[ports.ExecutionBoardPage](t, raw)
	}
	all := read("")
	if len(all.Groups) != len(runs) {
		t.Fatalf("workbench returned %d groups for %d rows", len(all.Groups), len(runs))
	}
	for _, g := range all.Groups {
		c := g.Root
		r, ok := runs[c.TaskID]
		if !ok || ids[c.TaskID] == "" || c.Node == nil || *c.Node != r.node || !ports.Equal(c.RunID, &r.id) || c.RawStatus != "completed" {
			t.Fatalf("workbench lost the authoritative task/run: %+v", c)
		}
		delete(ids, c.TaskID)
		path := string(c.TaskID)
		views := map[string]envelope.Result{
			"CLI":  f.cli("status", path),
			"REST": f.rest("GET", "tasks/"+path, nil, ""),
			"MCP":  f.tool("status", map[string]any{"task_id": path}),
		}
		for transport, reply := range views {
			v := decode[struct {
				ID       ports.TaskID    `json:"task_id"`
				Status   ports.TaskState `json:"status"`
				Evidence []struct {
					Receipt string `json:"receipt_id"`
				} `json:"checks"`
				Execution struct {
					Run ports.RunID `json:"run_id"`
				}
			}](t, f.ok(reply))
			if v.ID != c.TaskID || v.Status != c.RawStatus || v.Execution.Run != r.id || len(v.Evidence) != 1 || v.Evidence[0].Receipt != r.receipt {
				t.Fatalf("%s status for %s disagrees with run %s and check %s: %+v", transport, c.TaskID, r.id, r.receipt, v)
			}
		}
		t.Logf("board task=%s run=%s node=%s state=%s", c.TaskID, *c.RunID, *c.Node, c.RawStatus)
	}
	west := read("?node=west")
	if len(west.Groups) != 1 || runs[west.Groups[0].Root.TaskID].node != "west" {
		t.Fatal("node filter selected the wrong execution")
	}
	board.refresh(t, "tasks/"+string(west.Groups[0].Root.TaskID)+"?node=west")
}

func rehearsalBoard(t *testing.T, f *entrySurfaces, cfg auth.Config, shared bool) (rehearsalSession, *auth.ConfigStore) {
	t.Helper()
	files, err := workbench.Release()
	must(t, err)
	assets, err := rest.LoadExecutionBoardAssets(files)
	must(t, err)
	cfg.AllowedHosts = map[string]bool{"127.0.0.1:8787": true, "fixture.invalid": true}
	cfg.AllowedOrigins = map[string]bool{boardOrigin: true}
	cfg.ExecutionBoardEnabled, cfg.ExecutionBoardActions = true, true
	configs := auth.NewConfigStore(cfg)
	authority := ports.LocalAuthority
	if shared {
		authority = ports.ClusterAuthority
	}
	f.handler = (&rest.Service{ConfigSource: configs.Current, Gateway: f.options.Gateway, Cluster: shared,
		Ops: catalog.ServerOperations(authority, false), ExecutionBoardAssets: assets, MCPPath: "/mcp"}).NewHandler()
	send, call := signInBoard(t, f.handler, f.token)
	refresh := func(t *testing.T, path string) {
		t.Helper()
		page := send(http.MethodGet, boardMount+path, "", "")
		if !signedInBoard(page) {
			t.Fatalf("workbench reload lost the signed-in session for %s: HTTP %d", path, page.Code)
		}
	}
	return rehearsalSession{send, call, refresh}, configs
}

func rehearseAuthority(t *testing.T, shared bool) {
	ctx := t.Context()
	d, enroll, config := prepareDecisionDeployment(t, shared, false)
	local, peer := d.sites[0], d.sites[1]
	config["stdio_principal"] = d.actor.Name
	path := filepath.Join(t.TempDir(), "controller.json")
	must(t, os.WriteFile(path, []byte(jsonText(t, config)), 0600))
	var ingress ports.IngressStore
	if shared {
		ingress = d.decisionStore.(ports.IngressStore)
	} else {
		ingress = d.decisionStore.(*sqlite.Controller).Ingress()
	}
	p := d.actor
	p.Token = fixturePrincipalToken + "-0"
	cfg := auth.Config{Principals: map[ports.PrincipalID]auth.Principal{p.Name: p}, MaxBodyBytes: 1 << 20}
	f := entrySurfaces{t: t, ctx: ctx, config: path, token: p.Token, options: cli.Options{Gateway: host.NewClusterGateway(d.service, ports.InsightPricing{}, ingress)}}
	board, _ := rehearsalBoard(t, &f, cfg, true)
	submit := func(key string, site *maintenanceFixture) ports.TaskID {
		t.Helper()
		spec := rehearsalSpec(t, local, key, "test -s app.py")
		file := filepath.Join(t.TempDir(), "task.json")
		must(t, os.WriteFile(file, []byte(jsonText(t, spec)), 0600))
		id := f.taskID(f.cli("run", "--node", string(site.node.Binding.Node), "--repo", "@"+string(site.repo.Alias),
			"--spec", file, "--request-id", key))
		body := map[string]any{"node": site.node.Binding.Node, "repo": site.repo.Alias, "spec": spec}
		if replay := f.taskID(f.rest("POST", "tasks", body, key)); replay != id {
			t.Fatal("configured CLI and REST disagreed about the admission")
		}
		if again := f.taskID(f.rest("POST", "tasks", body, key)); again != id {
			t.Fatal("admission replay changed task ID")
		}
		return id
	}
	until := func(id ports.TaskID, ready func(ports.ClusterTask) bool) {
		t.Helper()
		for deadline := time.Now().Add(35 * time.Second); ; {
			_, err := d.scheduler.Tick(ctx)
			must(t, err)
			row, err := d.ClusterTask(ctx, id)
			must(t, err)
			if ready(row) {
				return
			}
			if time.Now().After(deadline) || row.Status == "blocked" || row.Status == "failed" {
				t.Fatalf("task %s did not settle: %s, reserved=%v fault=%v", id, row.Status, row.Placement.Reserved, row.Fault)
			}
			time.Sleep(65 * time.Millisecond)
		}
	}
	completed := func(row ports.ClusterTask) bool { return row.Status == "completed" && !row.Placement.Reserved }
	if d.service.LocalSite != nil || f.options.Gateway.Backend.DefaultNode != "" {
		t.Fatal("independent controller acquired an implicit desktop binding")
	}
	// An independent controller has no trusted client checkout, even if
	// an authorized endpoint happens to have the name "local".
	unsited := map[string]any{"repo": local.repo.Alias, "spec": rehearsalSpec(t, local, "missing placement", "test -s app.py")}
	requireReply(t, f.rest("POST", "tasks", unsited, "rehearse-unsited"), ports.ErrUsage)
	rows, err := d.ClusterTasks(ctx, ports.ListRequest{})
	must(t, err)
	if len(rows) != 0 {
		t.Fatalf("omitted placement admitted %d tasks", len(rows))
	}
	first := submit("rehearse-first", local)
	until(first, completed)
	original := witnessRun(t, d, local.node, local.store, first)
	if original.node != "local" {
		t.Fatal("explicit local placement was lost")
	}
	f.ok(f.cli("status", string(first)))
	enroll()
	if again := submit("rehearse-first", local); again != first {
		t.Fatal("membership changed the identity of the original task")
	}
	if recovered := witnessRun(t, d, local.node, local.store, first); recovered != original {
		t.Fatal("node enrollment changed settled local execution")
	}

	// Drop only controller-to-peer RPC while the offline worker is in its
	// real worktree. Wait for a failed probe before admitting independent work.
	hold := filepath.Join(peer.root, "hold-worker")
	must(t, os.WriteFile(hold, nil, 0600))
	t.Cleanup(func() { _ = os.Remove(hold) })
	remote := submit("rehearse-west", peer)
	// Keep the receipt of the previous lease owner for a late settlement.
	retired, e := d.ClaimTask(ctx, "former-scheduler", time.Minute)
	must(t, e)
	if retired == nil || retired.TaskID != remote {
		t.Fatal("missing durable admission lease")
	}
	must(t, d.ReleaseLease(ctx, *retired))
	until(remote, func(row ports.ClusterTask) bool {
		entries, err := filepath.Glob(filepath.Join(peer.root, "executing-*"))
		must(t, err)
		return len(entries) == 1 && row.Placement.Reserved
	})
	d.down.Store(true)
	_, err = d.scheduler.Tick(ctx)
	must(t, err)
	status := decode[struct {
		Explanation struct{ Evidence struct{ Source string } }
		Execution   struct{ Verified bool }
	}](t, f.ok(f.rest("GET", "tasks/"+string(remote), nil, "")))
	if status.Explanation.Evidence.Source != "cluster_snapshot" || status.Execution.Verified {
		t.Fatalf("disconnected execution was presented as current: %+v", status)
	}
	whileDown := submit("rehearse-offline", local)
	until(whileDown, completed)
	independent := witnessRun(t, d, local.node, local.store, whileDown)
	if independent.node != "local" || whileDown == first || whileDown == remote {
		t.Fatal("independent admission lost its local binding")
	}
	d.down.Store(false)
	must(t, os.Remove(hold))
	until(remote, completed)
	must(t, peer.node.RecordHeartbeat(ctx, d.decisionStore))
	must(t, local.node.RecordHeartbeat(ctx, d.decisionStore))
	if replay := submit("rehearse-west", peer); replay != remote {
		t.Fatal("remote replay changed ID")
	}
	history, e := d.CommandHistory(ctx, remote, ports.InputPage{})
	must(t, e)
	if len(history.Items) != 1 {
		t.Fatalf("remote journal has %d commands", len(history.Items))
	}
	requireCode(t, d.SettleCommand(ctx, ports.ClusterSettlement{Lease: *retired, Command: &history.Items[0]}), ports.ErrLeaseLost)
	west := witnessRun(t, d, peer.node, peer.store, remote)
	if recovered := witnessRun(t, d, local.node, local.store, whileDown); recovered != independent {
		t.Fatal("reconnection changed the task completed during the outage")
	}
	if west.node != "west" || west.id == original.id {
		t.Fatal("execution failed to retain remote placement")
	}
	runs := map[ports.TaskID]rehearsalRun{first: original, remote: west, whileDown: independent}
	checkRehearsalViews(t, f, board, d, runs)
	full := decode[ports.ExecutionBoardPage](t, board.call("GET", "execution-board", nil, ""))
	if len(full.Groups) != len(runs) {
		t.Fatal("node filter changed the deployment view")
	}
	for _, site := range d.sites {
		assertNoLegacyAdmissions(t, sqlite.RequestPath(site.path))
	}
	t.Logf("reconnected %s on %s after local %s completed, deployment=%s", remote, west.node, whileDown, peer.node.Binding.Cluster)
	bindDecisionSession(t)
	for _, site := range d.sites {
		t.Run("decisions-"+string(site.node.Binding.Node), func(t *testing.T) {
			question := d.siteDecisions(t, site, path)
			occurrence := question.Occurrence
			key := string(occurrence.TaskID)
			for _, result := range []ports.DecisionReceipt{
				decode[ports.DecisionReceipt](t, f.ok(f.cli("decision-receipt", "--task-id", key, "--occurrence-id", occurrence.ID))),
				decode[ports.DecisionReceipt](t, board.call("GET", "tasks/"+key+"/decisions/"+occurrence.ID, nil, "")),
			} {
				if result.ID != question.ID || result.Actor != question.Actor || result.State != question.State || result.Occurrence.TaskID != occurrence.TaskID ||
					result.Occurrence.ID != occurrence.ID || !ports.Equal(result.Occurrence.RunID, occurrence.RunID) {
					t.Fatalf("decision receipt mismatch for %s: %+v", key, result)
				}
			}
			t.Logf("human task=%s occurrence=%s receipt=%s state=%s", key, occurrence.ID, question.ID, question.State)
			root := d.finalGate(t, site)
			graph, err := d.Parent(t.Context(), root)
			must(t, err)
			if len(graph.Children) != 1 || graph.Final.Approval == nil || graph.Status != "completed" {
				t.Fatalf("missing settled parent %s", root)
			}
			child := graph.Children[0].Task.ID
			board.refresh(t, "tasks/"+string(root)+"/"+string(child))
			page := decode[ports.ExecutionBoardPage](t, board.call("GET", "execution-board?root_task_id="+string(root), nil, ""))
			if len(page.Groups) != 1 || page.Groups[0].Root.TaskID != root || len(page.Groups[0].Members) != 1 ||
				page.Groups[0].Members[0].TaskID != child || page.Groups[0].Members[0].RootTaskID != root ||
				page.Groups[0].FinalAcceptance == nil || page.Groups[0].FinalAcceptance.TaskID != graph.Final.Task.ID ||
				!ports.Equal(page.Groups[0].FinalAcceptance.RunID, graph.Final.RunID) {
				t.Fatalf("workbench parent binding lost for %s / %s", root, child)
			}
			t.Logf("root=%s child=%s site=%s final=%s accepted=%s", root, child, site.node.Binding.Node, graph.Final.Task.ID, graph.Final.Approval.ProductID)
		})
	}
}

func assertNoLegacyAdmissions(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	db := openSQLite(t, path)
	var count int
	must(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM requests WHERE operation=?", ports.OpSubmit).Scan(&count))
	if count != 0 {
		t.Fatalf("legacy ledger independently admitted %d submissions", count)
	}
}

func rehearseDesktop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	peer := newMaintenanceSite(t, "local", "west")
	root := isolated(t)
	t.Setenv("ATO_HOME", "")
	git := fixtureGit(t, peer.localFixture)
	repo := filepath.Join(root, "demo")
	git(root, "clone", "--local", peer.repo.Root, repo)
	for _, role := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+role+"_NAME", "Fixture")
		t.Setenv("GIT_"+role+"_EMAIL", "fixture@example.invalid")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	tool := filepath.Join(root, "offline-worker")
	must(t, os.WriteFile(tool, []byte(syntheticCodex(workerOld)), 0700))
	t.Setenv("ATO_CODEX_BIN", tool)
	binary, err := os.Executable()
	must(t, err)
	exe := filepath.Join(root, "ato")
	must(t, os.WriteFile(exe, []byte("#!/bin/sh\nexec '"+strings.ReplaceAll(binary, "'", "'\\''")+"' -test.run='^TestEmbeddedCLIProcess$' -- \"$@\"\n"), 0700))
	t.Setenv("ATO_FIXTURE_EXECUTABLE", exe)
	must(t, os.WriteFile(filepath.Join(root, "release"), nil, 0600))
	path := filepath.Join(root, "task.json")
	must(t, os.WriteFile(path, []byte(jsonText(t, rehearsalSpec(t, peer, "initial desktop", "test -s ready.txt"))), 0600))
	alias := peer.repo.Alias
	t.Setenv("ATO_REPO_ROOT", repo)
	t.Setenv("ATO_REPO_ALIAS", string(alias))
	args := []string{"run", "--repo", repo, "--spec", path, "--foreground", "--request-id", "rehearsal-initial"}
	layout := host.LayoutFromEnv()
	if _, err := os.Stat(layout.TasksDB); !os.IsNotExist(err) || layout.Embedded() {
		t.Fatalf("desktop fixture not empty: stat=%v, embedded=%t", err, layout.Embedded())
	}
	first := embeddedCLIReceipt(t, embeddedCLI(t, ctx, args...))
	s, err := host.Bootstrap(ctx)
	must(t, err)
	if s.Controller == nil || s.ParentEngine != nil || !layout.Embedded() {
		t.Fatal("fresh CLI did not enroll an embedded controller")
	}
	before, err := s.Controller.NodeInventory(ctx)
	must(t, err)
	if len(before) != 1 || before[0].Binding.Node != "local" || before[0].Binding.Instance == "" {
		t.Fatalf("empty deployment: %+v", before)
	}
	cp, err := s.OpenLocalController(ctx)
	must(t, err)
	initial := witnessRun(t, s.Controller, cp.Node, s.Local, first.ID)
	if first.Run != initial.id {
		t.Fatal("first CLI returned another run")
	}
	must(t, cp.Close())
	dbPath := s.Controller.Path
	must(t, s.Close())
	assertEmbeddedObservations(t, ctx, first.ID, first.Run, "completed", "")
	aliasSet := []ports.RepoAlias{alias}
	token := fixtureNodeToken + "-peer"
	const variable = "ATO_CLUSTER_TEST_PEER"
	t.Setenv(variable, token)
	listener := httptest.NewUnstartedServer(nil)
	var offline atomic.Bool
	rpc := cluster.RPCHandler{Node: peer.node, ControllerToken: token, AllowedHosts: map[string]bool{listener.Listener.Addr().String(): true}}
	listener.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			http.Error(w, "fixture offline", http.StatusServiceUnavailable)
			return
		}
		rpc.ServeHTTP(w, r)
	})
	listener.StartTLS()
	defer listener.Close()
	ca := filepath.Join(root, "ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: listener.Certificate().Raw}), 0600))
	prior := http.DefaultClient
	http.DefaultClient = listener.Client()
	defer func() { http.DefaultClient = prior }()
	inventory := filepath.Join(root, "nodes.json")
	peerJSON := map[string]any{"capacity": 1, "repositories": aliasSet, "grants": aliasSet, "url": listener.URL, "token_env": variable}
	must(t, os.WriteFile(inventory, []byte(jsonText(t, map[string]any{"nodes": map[string]any{"west": peerJSON}})), 0600))
	admin, err := host.Bootstrap(ctx)
	must(t, err)
	requireReply(t, cliReply(t, ctx, cli.Options{Host: admin, Gateway: admin.Gateway}, "nodes", "configure", "--file", inventory), "")
	must(t, admin.Close())
	live, err := host.Bootstrap(ctx)
	must(t, err)
	defer live.Close()
	desktopFixture(t, live, ca)
	if live.Controller.Path != dbPath {
		t.Fatal("enrollment changed controller path")
	}
	bindDecisionSite(t, peer, live.Controller, contract.SHA256([]byte(token)))
	// Use the same stdio principal, bearer token and repository grants for
	// the CLI status reader, HTTP, MCP and the signed-in browser session.
	const tokenName = "ATO_SERVER_TOKEN_REHEARSAL"
	t.Setenv(tokenName, fixturePrincipalToken)
	access := filepath.Join(root, "access.json")
	loadAccess := func(grants map[ports.NodeID][]ports.RepoAlias) auth.Config {
		t.Helper()
		user := map[string]any{"personal": true, "token_env": tokenName, "repositories": aliasSet, "node_grants": grants,
			"scopes": []ports.Scope{ports.ScopeRead, ports.ScopeControl, ports.ScopeHuman, ports.ScopeMaintain}}
		doc := map[string]any{"allowed_hosts": []string{"fixture.invalid"}, "stdio_principal": "fixture",
			"repositories": map[ports.RepoAlias]string{alias: repo}, "principals": map[string]any{"fixture": user}}
		must(t, os.WriteFile(access, []byte(jsonText(t, doc)), 0600))
		cfg, err := cli.LoadServerConfig(ctx, access)
		must(t, err)
		return cfg
	}
	cfg := loadAccess(map[ports.NodeID][]ports.RepoAlias{"west": aliasSet})
	p := cfg.Principals[cfg.StdioPrincipal]
	must(t, live.ConfigureLocal(cfg))
	must(t, live.PublishExecutionGrants(ctx, cfg))
	f := entrySurfaces{t: t, ctx: ctx, token: p.Token, options: cli.Options{Host: live, Gateway: live.Gateway}}
	board, policy := rehearsalBoard(t, &f, cfg, false)
	cp, err = live.OpenLocalController(ctx)
	must(t, err)
	defer cp.Close()
	if cp.Node.Binding != before[0].Binding || witnessRun(t, live.Controller, cp.Node, live.Local, first.ID) != initial {
		t.Fatal("restart lost the original placement or receipt")
	}
	// The peer uses its own checkout and execution journal. It cannot
	// accept a business task through the old standalone request ledger.
	remoteSpec := filepath.Join(root, "west.json")
	must(t, os.WriteFile(remoteSpec, []byte(jsonText(t, rehearsalSpec(t, peer, "loopback task", "test -s app.py"))), 0600))
	remoteArgs := []string{"run", "--node", "west", "--repo", "@" + string(alias), "--spec", remoteSpec, "--request-id", "rehearsal-remote"}
	west := f.taskID(f.cli(remoteArgs...))
	wait := func(id ports.TaskID) {
		t.Helper()
		for {
			active, e := live.Controller.HasWork(ctx, id)
			must(t, e)
			drivers, e := filepath.Glob(filepath.Join(root, "driver-*"))
			must(t, e)
			if !active && len(drivers) == 0 {
				return
			}
			must(t, ctx.Err())
			time.Sleep(65 * time.Millisecond)
		}
	}
	wait(west)
	if f.taskID(f.cli(remoteArgs...)) != west {
		t.Fatal("CLI replay changed remote admission")
	}
	wait(west)
	must(t, peer.node.RecordHeartbeat(ctx, live.Controller))
	result := witnessRun(t, live.Controller, peer.node, peer.store, west)
	if west == first.ID || result.node != "west" || result.id == initial.id {
		t.Fatal("independent admission replaced the original local run")
	}
	// The last GET and refresh select west. Keep that session, both live
	// heartbeats and the full grants until the next admission has settled.
	checkRehearsalViews(t, f, board, live.Controller, map[ports.TaskID]rehearsalRun{first.ID: initial, west: result})
	body := map[string]any{"repo": alias, "spec": rehearsalSpec(t, peer, "submitted after west filter", "test -s standalone.txt")}
	created := board.call("POST", "board/tasks", body, "rehearsal-board-default")
	here := decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, created).ID
	if !contract.ValidID(string(here), "task") || here == first.ID || here == west {
		t.Fatalf("missing independent board admission: %s", created)
	}
	wait(here)
	placed := witnessRun(t, live.Controller, cp.Node, live.Local, here)
	if placed.node != "local" {
		t.Fatal("west filter changed default workbench submission")
	}
	unfiltered := decode[ports.ExecutionBoardPage](t, board.call("GET", "execution-board", nil, ""))
	if len(unfiltered.Groups) != 3 || !strings.Contains(jsonText(t, unfiltered), string(placed.id)) {
		t.Fatal("clearing the filter lost a placement or its new receipt")
	}
	if !strings.Contains(string(f.ok(f.cli("status", string(west), "--config", access))), result.receipt) {
		t.Fatal("the configured CLI actor lacked the west check before grant withdrawal")
	}
	f.ok(f.cli("status", string(first.ID), "--config", access))
	if page := string(f.ok(f.cli("list", "--config", access))); !strings.Contains(page, string(west)) || !strings.Contains(page, string(first.ID)) {
		t.Fatalf("configured CLI list missing enrolled tasks before withdrawal: %s", page)
	}
	cfg = loadAccess(nil)
	must(t, live.PublishExecutionGrants(ctx, cfg))
	current := policy.Current()
	current.Principals = cfg.Principals
	policy.Swap(current)
	hidden := board.call("GET", "execution-board", nil, "")
	if strings.Contains(string(hidden), string(west)) || !strings.Contains(string(hidden), string(first.ID)) ||
		strings.Contains(string(hidden), string(result.id)) {
		t.Fatal("withdrawn peer grant still usable on an existing session")
	}
	for _, page := range []envelope.Result{f.cli("list", "--config", access), f.rest("GET", "tasks", nil, ""), f.tool("list", map[string]any{})} {
		raw := string(f.ok(page))
		if strings.Contains(raw, string(west)) || strings.Contains(raw, string(result.id)) ||
			!strings.Contains(raw, string(first.ID)) || !strings.Contains(raw, string(here)) {
			t.Fatalf("task list did not reflect the current grant: %s", raw)
		}
	}
	pathToWest := "tasks/" + string(west)
	detail := board.send("GET", boardAPI+pathToWest, "", "")
	if detail.Code != http.StatusNotFound || strings.Contains(detail.Body.String(), string(result.id)) {
		t.Fatalf("existing board session retained west detail: %d %s", detail.Code, detail.Body)
	}
	for _, denial := range []envelope.Result{f.cli("status", string(west), "--config", access),
		f.rest("GET", pathToWest, nil, ""), f.tool("status", map[string]any{"task_id": string(west)})} {
		requireReply(t, denial, ports.ErrNotFound)
		if strings.Contains(jsonText(t, denial), string(result.id)) || strings.Contains(jsonText(t, denial), result.receipt) {
			t.Fatal("revoked evidence leaked through a transport")
		}
	}
	for _, visible := range []json.RawMessage{f.ok(f.cli("status", string(here), "--config", access)),
		f.ok(f.rest("GET", "tasks/"+string(here), nil, "")), f.ok(f.tool("status", map[string]any{"task_id": string(here)})),
		board.call("GET", "tasks/"+string(here), nil, "")} {
		if !strings.Contains(string(visible), string(placed.id)) || !strings.Contains(string(visible), placed.receipt) {
			t.Fatalf("local run or evidence lost during revocation: %s", visible)
		}
	}
	t.Logf("principal=%s withdrew west=%s in the original session, retained local=%s and default workbench admission=%s", p.Name, west, first.ID, here)
	offline.Store(true)
	if f.cli("run", "--repo", "@"+string(alias), "--spec", remoteSpec, "--node", "west", "--request-id", "rehearsal-unreachable").OK {
		t.Fatal("unreachable placement was accepted")
	}
	available := filepath.Join(root, "independent.json")
	must(t, os.WriteFile(available, []byte(jsonText(t, rehearsalSpec(t, peer, "independent fixture", "test -s standalone.txt"))), 0600))
	extra := f.taskID(f.cli("run", "--repo", "@"+string(alias), "--spec", available, "--foreground", "--request-id", "rehearsal-independent"))
	wait(extra)
	if actual := witnessRun(t, live.Controller, cp.Node, live.Local, extra); actual.node != "local" {
		t.Fatal("peer outage prevented independent local execution")
	}
	offline.Store(false)
	if replay := embeddedCLIReceipt(t, embeddedCLI(t, ctx, args...)); replay != first {
		t.Fatal("original foreground replay diverged")
	}
	if witnessRun(t, live.Controller, cp.Node, live.Local, first.ID) != initial {
		t.Fatal("replay changed the local check receipt")
	}
	assertNoLegacyAdmissions(t, live.Layout.RequestsDB)
	assertNoLegacyAdmissions(t, sqlite.RequestPath(peer.path))
	_, err = live.Local.Task(ctx, west)
	requireCode(t, err, ports.ErrNotFound)
	_, err = peer.store.Task(ctx, first.ID)
	requireCode(t, err, ports.ErrNotFound)
	t.Logf("SQLite restart, admission replay and withdrawal verified. Local task %s, added node task %s, independent task %s", first.ID, west, extra)
}
