package integrationtests

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestControllerWakeReadReceipt(t *testing.T) {
	t.Run("standalone_cli", testWakeReadCLI)
	t.Run("local_parent_rest_mcp", testWakeReadParent)
	t.Run("cluster_cli_final", testWakeReadClusterCLI)
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("cluster_postgres_final", testWakeReadPostgres)
	}
}

func wakeReceipt(t *testing.T, result envelope.Result) ports.NoticeFollowThrough {
	t.Helper()
	requireReply(t, result, "")
	pos := decode[ports.ConsumerPosition](t, result.Data)
	if pos.FollowThrough == nil || pos.FollowThrough.ReadAt == nil || pos.FollowThrough.ReadAt.IsZero() ||
		pos.FollowThrough.State != ports.FollowPending || pos.FollowThrough.ClaimedAt != nil || pos.FollowThrough.ProgressAt != nil ||
		pos.Consumer != "" || pos.ReceiptID != nil || pos.Cursor != 0 {
		t.Fatalf("read changed the handling phase or receipt cursor: %s", result.Data)
	}
	return *pos.FollowThrough
}

func wakeRows(t *testing.T, result envelope.Result) []ports.NoticeFollowThrough {
	t.Helper()
	requireReply(t, result, "")
	view := decode[struct {
		Rows []ports.NoticeFollowThrough `json:"notice_follow_through"`
	}](t, result.Data)
	return view.Rows
}

func wakeStatus(t *testing.T, result envelope.Result) ports.NoticeFollowThrough {
	t.Helper()
	for _, row := range wakeRows(t, result) {
		if row.Current {
			return row
		}
	}
	t.Fatalf("no current occurrence in status: %s", result.Data)
	return ports.NoticeFollowThrough{}
}

func testWakeReadCLI(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	run := f.claim(t, taskOne, runOne)
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	reason := ports.ErrorCode("WORKER_FAILED")
	_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, State: "blocked", Reason: &reason})
	must(t, err)
	status := func() ports.NoticeFollowThrough {
		return wakeStatus(t, actionItemsCLI(t, f.ctx, f.gw, "status", string(taskOne)))
	}
	pending := status()
	command := []string{"receipt-ack", string(taskOne), "--follow-through", "read", "--occurrence-id", pending.ID, "--request-id", "read-cli"}
	requireReply(t, actionItemsCLI(t, f.ctx, f.gw, append(command, "--consumer", "observer")...), ports.ErrUsage)
	// A network grant on the repository cannot impersonate the local operator.
	requireReply(t, replyFrom(t, f.handler(), request(f.ctx, "POST", taskPath(taskOne)+"/receipts/ack",
		jsonText(t, map[string]any{"follow_through": "read", "occurrence_id": pending.ID}), "read-network")), ports.ErrForbidden)
	if status().ReadAt != nil {
		t.Fatal("inspection or denied request marked occurrence read")
	}
	read := wakeReceipt(t, actionItemsCLI(t, f.ctx, f.gw, command...))
	if read.ID != pending.ID || !ports.Equal(read.ReadAt, status().ReadAt) {
		t.Fatal("CLI read did not reach durable status")
	}
	page := actionItemsPage(t, actionItemsCLI(t, f.ctx, f.gw, "inbox", "--aggregate"))
	if len(page.Items) != 1 || page.Items[0].FollowThrough == nil || page.Items[0].FollowThrough.ID != read.ID ||
		!ports.Equal(page.Items[0].FollowThrough.ReadAt, read.ReadAt) {
		t.Fatalf("read changed the pending action: %+v", page.Items)
	}
}

func testWakeReadParent(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "verify"}}, false)
	owner := configureUnifiedLocalParent(g)
	other := owner
	other.Name, other.Token = "second-controller", "second-controller-fixture"
	g.cfg.Principals[other.Name] = other
	client := entrySurfaces{t: t, ctx: g.ctx, handler: g.handler(), token: owner.Token}
	complete := g.executor.Workers[ports.ProviderCodex]
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(context.Context, ports.WorkerRequest) (ports.WorkerResult, error) {
		return actionableWorker("missing_evidence", "fixture evidence absent"), nil
	})
	g.tick(t)
	g.finish(t, "verify")
	p := g.tick(t)
	path := "tasks/" + string(p.Task.ID)
	get := func() ports.NoticeFollowThrough {
		t.Helper()
		return wakeStatus(t, client.rest("GET", path, nil, ""))
	}
	initial := get()
	if initial.ReadAt != nil || initial.TaskID != p.Children[0].Task.ID || initial.Epoch == nil || initial.Generation == nil {
		t.Fatalf("initial parent occurrence: %+v", initial)
	}
	before := client.ok(client.rest("GET", path+"/receipts?consumer=watch", nil, ""))
	input := map[string]any{"follow_through": "read", "occurrence_id": initial.ID}
	nonOwner := client
	nonOwner.token = other.Token
	requireReply(t, nonOwner.rest("POST", path+"/receipts/ack", input, "read-foreign"), ports.ErrForbidden)
	requireReply(t, client.rest("POST", path+"/receipts/ack", map[string]any{"follow_through": "read"}, "read-missing"), ports.ErrUsage)
	requireReply(t, client.tool("receipt_ack", map[string]any{"task_id": p.Task.ID, "request_id": "mixed",
		"follow_through": "read", "occurrence_id": initial.ID, "cursor": 1}), ports.ErrUsage)
	if get().ReadAt != nil {
		t.Fatal("status, receipt listing or rejected acknowledgment recorded a read")
	}
	first := wakeReceipt(t, client.rest("POST", path+"/receipts/ack", input, "read-parent"))
	replay := wakeReceipt(t, client.tool("receipt_ack", map[string]any{"task_id": p.Task.ID, "request_id": "read-parent",
		"follow_through": "read", "occurrence_id": initial.ID}))
	if !ports.Equal(first.ReadAt, replay.ReadAt) || !ports.Equal(get().ReadAt, first.ReadAt) {
		t.Fatal("cross-transport replay changed read time")
	}
	after := client.ok(client.rest("GET", path+"/receipts?consumer=watch", nil, ""))
	if !bytes.Equal(before, after) {
		t.Fatalf("follow-through moved a receipt consumer: %s -> %s", before, after)
	}
	reopened, err := g.authority.Parent(g.ctx, p.Task.ID)
	must(t, err)
	if !bytes.Equal(p.Document, reopened.Document) || p.Epoch != reopened.Epoch || !p.Updated.Equal(reopened.Updated) {
		t.Fatal("read advanced the parent checkpoint")
	}

	g.executor.Workers[ports.ProviderCodex] = complete
	must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "verify"}}))
	g.tick(t)
	replacement := g.launch(t, "verify").RunID
	g.finish(t, "verify")
	member := g.tick(t).Children[0]
	if initial.RunID == nil || *initial.RunID == replacement || member.State != "passed" || member.Artifact == nil ||
		!ports.Equal(member.RunID, &replacement) || member.Artifact.RunID != replacement || member.Artifact.ProductID == "" {
		t.Fatalf("expected a verified replacement for the blocked run: %+v", member)
	}
	checkResolved := func() {
		t.Helper()
		rows := wakeRows(t, client.rest("GET", path, nil, ""))
		for _, row := range rows {
			if row.ID != initial.ID {
				continue
			}
			if row.Current || row.State != ports.FollowResolved || !ports.Equal(row.ReadAt, first.ReadAt) ||
				row.TaskID != initial.TaskID || !ports.Equal(row.RunID, initial.RunID) || !ports.Equal(row.Generation, initial.Generation) ||
				!ports.Equal(row.ParentID, &p.Task.ID) || !ports.Equal(row.Epoch, initial.Epoch) {
				t.Fatalf("resolved occurrence lost its original read or identity: %+v", row)
			}
			if r := row.Resolution; r == nil || r.TaskID != member.Task.ID || !ports.Equal(r.RunID, &replacement) ||
				!ports.Equal(r.Generation, &member.Generation) || r.ProductID != member.Artifact.ProductID {
				t.Fatalf("resolution did not bind the replacement product: %+v", r)
			}
			return
		}
		t.Fatalf("resolved occurrence %s missing from status: %+v", initial.ID, rows)
	}
	checkResolved()
	requireReply(t, client.rest("POST", path+"/receipts/ack", input, "read-resolved"), ports.ErrStaleRequest)
	checkResolved()
}

func testWakeReadClusterCLI(t *testing.T) {
	ctx := t.Context()
	root := isolated(t)
	path, config := filepath.Join(root, "read.db"), filepath.Join(root, "controller.json")
	const id ports.ClusterID = "wake-read"
	t.Setenv("ATO_SERVER_TOKEN_WAKE", fixturePrincipalToken)
	nodes, policyNodes := map[string]any{}, map[string]any{}
	grants := map[string][]string{"east": {"demo"}, "west": {"demo"}}
	repos := map[string]ports.Repository{}
	for alias := range grants {
		token := fixtureNodeToken + "-" + alias
		env := "ATO_CLUSTER_WAKE_" + strings.ToUpper(alias)
		t.Setenv(env, token)
		target := "https://" + alias + ".invalid"
		nodes[alias] = map[string]any{"url": target, "token_env": env, "repositories": grants[alias], "capacity": 2}
		policyNodes[alias] = map[string]any{"url": target, "token_sha256": contract.SHA256([]byte(token)), "repositories": grants[alias], "capacity": 2}
		repos[alias] = ports.Repository{Alias: "demo", Root: filepath.Join(root, alias), Key: ports.RepoKey(filepath.Join(root, alias, ".git"))}
	}
	scopes := []string{"control", "read"}
	cfg := map[string]any{"cluster_id": id, "sqlite_path": path, "allowed_hosts": []string{"fixture.invalid"}, "stdio_principal": "operator",
		"nodes": nodes, "principals": map[string]any{"operator": map[string]any{"token_env": "ATO_SERVER_TOKEN_WAKE", "grants": grants, "scopes": scopes}}}
	must(t, os.WriteFile(config, []byte(jsonText(t, cfg)), 0600))
	principal := map[string]any{"token_sha256": contract.SHA256([]byte(fixturePrincipalToken)), "grants": grants, "scopes": scopes}
	policy, err := contract.CanonicalJSON([]byte(jsonText(t, map[string]any{"nodes": policyNodes, "principals": map[string]any{"operator": principal}})))
	must(t, err)
	s := &sqlite.Controller{Path: path, Cluster: id, Policy: policy, Codec: contract.Codec{}}
	_, err = s.Initialize(ctx)
	must(t, err)
	must(t, s.Open(ctx))
	defer s.Close()
	now := time.Now().UTC()
	for alias, repo := range repos {
		node := ports.NodeBinding{Cluster: id, Node: ports.NodeID(alias), Instance: ports.InstanceID("wake-" + alias)}
		must(t, s.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: node, Capacity: 2, ObservedAt: &now, Ready: true,
			Repositories: []ports.RepoAlias{repo.Alias}}, []ports.Repository{repo}, contract.SHA256([]byte(fixtureNodeToken+"-"+alias))))
	}
	p, err := s.CreateParent(ctx, actionParentAdmission(t, repos["east"], repos["west"]))
	must(t, err)
	lease, err := s.ClaimParent(ctx, "read-scheduler", nil, time.Minute)
	must(t, err)
	if lease == nil {
		t.Fatal("missing controller lease")
	}
	next := actionParentState(t, p, "request-00000000000000000000000000000041", "request-00000000000000000000000000000042")
	must(t, s.SaveTransition(ctx, ports.ParentTransition{Before: p, After: next, Lease: lease}))
	final := controllerFinal(t, ctx, s, p)
	client := entrySurfaces{ctx: ctx, config: config, t: t}
	ack := func(action string) envelope.Result {
		return client.cli("cluster", "receipt-ack", "--task-id", string(p.Task.ID), "--follow-through", action,
			"--occurrence-id", final.ID, "--request-id", "cluster-"+action)
	}
	requireReply(t, ack("seen"), ports.ErrUsage)
	read := wakeReceipt(t, ack("read"))
	if read.TaskID != p.Final.Task.ID || !ports.Equal(read.ReadAt, controllerFinal(t, ctx, s, p).ReadAt) {
		t.Fatal("cluster CLI failed to bind the final member")
	}
}

func controllerFinal(t *testing.T, ctx context.Context, store record.ParentFollowThroughReader, p ports.ParentSnapshot) ports.NoticeFollowThrough {
	t.Helper()
	rows, err := store.ReadParentFollowThrough(ctx, p.Task.ID, p.Task.Owner)
	must(t, err)
	for _, f := range rows {
		if f.Current && f.TaskID == p.Final.Task.ID {
			if !ports.Equal(f.RunID, new(runTwo)) || !ports.Equal(f.Generation, new(ports.Generation(1))) ||
				!ports.Equal(f.ParentID, &p.Task.ID) || !ports.Equal(f.Epoch, &p.Epoch) {
				t.Fatalf("unbound final occurrence: %+v", f)
			}
			return f
		}
	}
	t.Fatalf("missing final member: %+v", rows)
	return ports.NoticeFollowThrough{}
}

func testWakeReadPostgres(t *testing.T) {
	const clusterID ports.ClusterID = "controller-read"
	east, west := ports.Repository{Alias: "demo", Root: "/fixture/east", Key: "/fixture/east/.git"},
		ports.Repository{Alias: "demo", Root: "/fixture/west", Key: "/fixture/west/.git"}
	fixture := newActionItemsAuthority(t, clusterID, map[ports.NodeID]string{"east": "https://east.invalid", "west": "https://west.invalid"},
		map[ports.NodeID]string{"east": fixtureNodeToken, "west": fixtureNodeToken + "-west"}, map[ports.NodeBinding][]ports.Repository{
			{Cluster: clusterID, Node: "east", Instance: "read-east"}: {east},
			{Cluster: clusterID, Node: "west", Instance: "read-west"}: {west},
		})
	p := fixture.parent(east, west, "request-00000000000000000000000000000041", "request-00000000000000000000000000000042")
	store := fixture.authority.(record.ParentFollowThroughReader)
	readFinal := func() ports.NoticeFollowThrough {
		t.Helper()
		return controllerFinal(t, fixture.ctx, store, p)
	}
	final := readFinal()
	if final.ReadAt != nil {
		t.Fatalf("unbound initial final: %+v", final)
	}
	req := ports.ReceiptAckRequest{ParentID: p.Task.ID, Key: "read-final",
		FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowRead, Occurrence: final.ID}}
	_, err := fixture.authority.AcknowledgeReceipt(fixture.ctx, "observer", req)
	requireCode(t, err, ports.ErrForbidden)
	reply, err := fixture.authority.AcknowledgeReceipt(fixture.ctx, p.Task.Owner, req)
	must(t, err)
	if f := reply.FollowThrough; f == nil || f.ReadAt == nil || !ports.Equal(f.ReadAt, readFinal().ReadAt) {
		t.Fatalf("final read was not recorded: %+v", f)
	}
	before := fixture.snapshot()
	_, err = fixture.authority.AcknowledgeReceipt(fixture.ctx, p.Task.Owner, req)
	must(t, err)
	if fixture.snapshot() != before {
		t.Fatal("duplicate read rewrote cluster authority")
	}
}
