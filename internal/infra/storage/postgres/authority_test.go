package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fixtureCodec struct{ ports.ContractCodec }

func (fixtureCodec) CanonicalJSON(d ports.JSONDocument) ([]byte, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(d))
	decoder.UseNumber()
	if e := decoder.Decode(&value); e != nil {
		return nil, e
	}
	encoded, e := record.JSON(value)
	return []byte(encoded), e
}

func testAuthority(t *testing.T) (*Store, context.Context) {
	t.Helper()
	return testAuthorityWithCapacity(t, 1)
}

func testAuthorityWithCapacity(t *testing.T, capacity int, principals ...map[ports.PrincipalID]any) (*Store, context.Context) {
	t.Helper()
	s, ctx := testUnboundAuthority(t, capacity, principals...)
	node := s.Nodes["node"]
	now := time.Now()
	observation := ports.NodeObservation{Binding: ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "fixture-node"}, Capacity: capacity,
		Repositories: node.Repositories, ObservedAt: &now}
	if e := s.BindNodeHeartbeat(ctx, observation, []ports.Repository{{Alias: "fixture", Root: "/fixture", Key: "/fixture/.git"}}, node.TokenSHA); e != nil {
		t.Fatal(e)
	}
	return s, ctx
}

func testUnboundAuthority(t *testing.T, capacity int, principals ...map[ports.PrincipalID]any) (*Store, context.Context) {
	t.Helper()
	initDB, e := exec.LookPath("initdb")
	if e != nil {
		t.Skip("isolated PostgreSQL fixture requires initdb")
	}
	control, e := exec.LookPath("pg_ctl")
	if e != nil {
		t.Skip("isolated PostgreSQL fixture requires pg_ctl")
	}
	data, observeIPC := postgresfixture.TempData(t, "ato-storage-pg-")
	dir := filepath.Dir(data)
	t.Setenv("ATO_HOME", dir)
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	admin := func(ctx context.Context, binary string, args ...string) error {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
		b, e := cmd.CombinedOutput()
		if e != nil {
			t.Logf("%s: %s", filepath.Base(binary), b)
		}
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	if e = admin(ctx, initDB, "-D", data, "--username=fixture", "--auth=trust", "--no-locale", "--encoding=UTF8"); e != nil {
		t.Fatal(e)
	}
	params := "-c listen_addresses='' -c unix_socket_directories=" + dir
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); os.IsNotExist(err) {
			return
		}
		if e := admin(ctx, control, "-D", data, "-m", "immediate", "-w", "stop"); e != nil {
			t.Error(e)
		}
	})
	t.Cleanup(observeIPC)
	if e = admin(ctx, control, "-D", data, "-l", filepath.Join(dir, "postgres.log"), "-o", params, "-w", "start"); e != nil {
		t.Fatal(e)
	}
	observeIPC()
	q := url.Values{"host": {dir}, "sslmode": {"disable"}}
	dsn := url.URL{Scheme: "postgresql", User: url.User("fixture"), Path: "/postgres", RawQuery: q.Encode()}
	pool, e := pgxpool.New(ctx, dsn.String())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(pool.Close)
	token := record.Digest([]byte("synthetic-node-token"))
	node := NodeConfig{Capacity: capacity, Repositories: []ports.RepoAlias{"fixture"}, TokenSHA: token}
	nodes := map[ports.NodeID]NodeConfig{"node": node}
	policyDoc := map[string]any{"nodes": nodes}
	if len(principals) > 0 {
		policyDoc["principals"] = principals[0]
	}
	policy, e := record.JSON(policyDoc)
	if e != nil {
		t.Fatal(e)
	}
	s := &Store{Pool: pool, Cluster: "fixture", Policy: json.RawMessage(policy), Nodes: nodes, Codec: fixtureCodec{}}
	d, e := s.Codec.CanonicalJSON(s.Policy)
	if e != nil {
		t.Fatal(e)
	}
	s.PolicySHA = record.Digest(d)
	if _, e = s.Initialize(ctx); e != nil {
		t.Fatal(e)
	}
	return s, ctx
}

func TestHeartbeatPreservesConfiguredCapacity(t *testing.T) {
	const configured = 2
	s, ctx := testUnboundAuthority(t, configured)
	binding := ports.NodeBinding{Cluster: s.Cluster, Node: "node", Instance: "fixture-node"}
	repo := ports.Repository{Alias: "fixture", Root: "/fixture", Key: "/fixture/.git"}
	bind := func(o ports.NodeObservation) error {
		return s.BindNodeHeartbeat(ctx, o, []ports.Repository{repo}, s.Nodes[binding.Node].TokenSHA)
	}
	recordHeartbeat := func(o ports.NodeObservation) error {
		return s.RecordNodeHeartbeat(ctx, o)
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	for _, step := range []struct {
		name     string
		reported int
		send     func(ports.NodeObservation) error
	}{
		{"bind", 1, bind},
		{"record", 3, recordHeartbeat},
	} {
		o := ports.NodeObservation{Binding: binding, Capacity: step.reported, Repositories: []ports.RepoAlias{repo.Alias}, ObservedAt: &at}
		if err := step.send(o); err != nil {
			t.Fatalf("%s heartbeat: %v", step.name, err)
		}
		nodes, err := s.NodeInventory(ctx)
		if err != nil || len(nodes) != 1 {
			t.Fatalf("inventory after %s: %v, %v", step.name, nodes, err)
		}
		node := nodes[0]
		if node.Capacity != configured || node.Binding != binding || node.ObservedAt == nil || !node.ObservedAt.Equal(at) {
			t.Fatalf("inventory after %s: %+v", step.name, node)
		}
		wrongInstance := o
		wrongInstance.Binding.Instance = "other-instance"
		if err := step.send(wrongInstance); !record.Is(err, ports.ErrBindingChanged) {
			t.Fatalf("%s with changed instance: got %v, want BINDING_CHANGED", step.name, err)
		}
		wrongRepo := o
		wrongRepo.Repositories = []ports.RepoAlias{"other-repo"}
		if err := step.send(wrongRepo); !record.Is(err, ports.ErrBindingChanged) {
			t.Fatalf("%s with changed repository: got %v, want BINDING_CHANGED", step.name, err)
		}
		at = at.Add(time.Second)
	}
}

func fixtureAdmission(key string, id ports.TaskID) ports.ClusterAdmission {
	b := ports.TaskBinding{ID: id, Repository: ports.Repository{Alias: "fixture", Root: "/fixture", Key: "/fixture/.git"}}
	doc := json.RawMessage(`{"worker_contract":{"acceptance":[]}}`)
	return ports.ClusterAdmission{
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Key: ports.RequestKey(key), Digest: "fixture-digest", Operation: "submit"},
		Kind:    ports.CommandSubmit, Task: b, Frozen: &ports.ClusterTask{Task: b,
			Placement: ports.Placement{Node: ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "fixture-node"}, Repo: "fixture", LocalTaskID: "local-fixture"},
			Spec:      ports.FrozenSpec{Repo: b.Repository, Document: doc, Base: "fixture-base", Digest: contract.SHA256(doc)},
			RawSpec:   json.RawMessage(`{}`),
		},
	}
}

func TestAdmissionFaultRollsBackPlacementAndCommand(t *testing.T) {
	s, ctx := testAuthority(t)
	commands := []string{
		`CREATE FUNCTION ato_cluster.fail_request() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture fault'; END; $$`,
		`CREATE TRIGGER fail_request BEFORE INSERT ON ato_cluster.requests FOR EACH ROW EXECUTE FUNCTION ato_cluster.fail_request()`,
	}
	for _, sql := range commands {
		if _, e := s.Pool.Exec(ctx, sql); e != nil {
			t.Fatal(e)
		}
	}
	a := fixtureAdmission("request-key", "task-00000000000000000000000000000001")
	if _, e := s.AdmitCommand(ctx, a); e == nil {
		t.Fatal("fault committed admission")
	}
	var count int
	if e := s.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ato_cluster.requests)+(SELECT count(*) FROM ato_cluster.tasks)+
		(SELECT count(*) FROM ato_cluster.commands)`).Scan(&count); e != nil || count != 0 {
		t.Fatalf("transaction leaked: %d %v", count, e)
	}
	if _, e := s.Pool.Exec(ctx, "DROP TRIGGER fail_request ON ato_cluster.requests"); e != nil {
		t.Fatal(e)
	}
	r, e := s.AdmitCommand(ctx, a)
	if e != nil || r.Replay {
		t.Fatalf("new admission: %v %v", r, e)
	}
	again, e := s.AdmitCommand(ctx, a)
	if e != nil || !again.Replay || r.Command.ID != again.Command.ID {
		t.Fatalf("request replay: %v %v", again, e)
	}
}

func TestResumeAdmissionReturnsTaskUpdateFault(t *testing.T) {
	s, ctx := testAuthorityWithCapacity(t, 1, map[ports.PrincipalID]any{"fixture": map[string]any{
		"scopes": []ports.Scope{ports.ScopeControl},
		"grants": map[ports.NodeID][]ports.RepoAlias{"node": {"fixture"}},
	}})
	const id = ports.TaskID("task-00000000000000000000000000000001")
	if _, e := s.AdmitCommand(ctx, fixtureAdmission("submit", id)); e != nil {
		t.Fatal(e)
	}
	setup := []string{
		`UPDATE ato_cluster.nodes SET capabilities=coalesce(capabilities,'{}'::jsonb) ||
			jsonb_build_object('runtime',jsonb_build_object('execution_policy','` + ports.ObserverOnly + `')) WHERE node_id='node'`,
		`UPDATE ato_cluster.commands SET state='` + string(ports.CommandAcknowledged) + `' WHERE task_id='` + string(id) + `'`,
		`UPDATE ato_cluster.tasks SET reserved=false,status='stopped',desired='stop',
			snapshot='{"execution":{"state":"idle"}}'::jsonb WHERE task_id='` + string(id) + `'`,
		`CREATE FUNCTION ato_cluster.fail_resume() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			RAISE EXCEPTION 'fixture lock timeout' USING ERRCODE = 'lock_not_available'; END; $$`,
		`CREATE TRIGGER fail_resume BEFORE UPDATE ON ato_cluster.tasks FOR EACH ROW
			WHEN (OLD.status <> 'queued' AND NEW.status = 'queued') EXECUTE FUNCTION ato_cluster.fail_resume()`,
	}
	for _, sql := range setup {
		if _, e := s.Pool.Exec(ctx, sql); e != nil {
			t.Fatal(e)
		}
	}
	b := ports.TaskBinding{ID: id, Repository: ports.Repository{Alias: "fixture", Root: "/fixture", Key: "/fixture/.git"}}
	resume := ports.ClusterAdmission{
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Key: "resume", Digest: "fixture-digest", Operation: "resume"},
		Kind:    ports.CommandResume, Task: b,
	}
	if _, e := s.AdmitCommand(ctx, resume); !record.Is(e, ports.ErrNotResumable) {
		t.Fatalf("resume with unverified idle execution: got %v, want NOT_RESUMABLE", e)
	}
	// Only a verified idle observation can reach the faulting task update.
	if _, e := s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET snapshot='{"execution":{"state":"idle","verified":true}}'::jsonb WHERE task_id=$1`, id); e != nil {
		t.Fatal(e)
	}
	if _, e := s.AdmitCommand(ctx, resume); !record.Is(e, ports.ErrBusy) {
		t.Fatalf("resume admission hid the task update lock timeout: got %v, want BUSY", e)
	}
	var count int
	if e := s.Pool.QueryRow(ctx, `SELECT count(*) FROM ato_cluster.commands WHERE task_id=$1 AND kind='resume'`, id).Scan(&count); e != nil || count != 0 {
		t.Fatalf("failed resume left %d commands: %v", count, e)
	}
	if _, e := s.Pool.Exec(ctx, "DROP TRIGGER fail_resume ON ato_cluster.tasks"); e != nil {
		t.Fatal(e)
	}
	if r, e := s.AdmitCommand(ctx, resume); e != nil || r.Command.Kind != ports.CommandResume {
		t.Fatalf("resume admission after fault: %v %v", r, e)
	}
}

func TestExpiredLeaseAndUnknownKeepCapacityReserved(t *testing.T) {
	s, ctx := testAuthority(t)
	a := fixtureAdmission("first", "task-00000000000000000000000000000001")
	r, e := s.AdmitCommand(ctx, a)
	if e != nil {
		t.Fatal(e)
	}
	l, e := s.ClaimTask(ctx, "fixture-owner", time.Minute)
	if e != nil || l == nil {
		t.Fatalf("claim: %v %v", l, e)
	}
	cmd := r.Command
	cmd.State = ports.CommandUnknown
	reason := ports.ErrNodeTimeout
	if e = s.SettleCommand(ctx, ports.ClusterSettlement{Lease: *l, Command: &cmd, Fault: &reason}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET lease_until=clock_timestamp()-interval '1 second' WHERE task_id=$1`, a.Task.ID); e != nil {
		t.Fatal(e)
	}
	next, e := s.ClaimTask(ctx, "next-fixture-owner", time.Minute)
	if e != nil || next == nil || next.Epoch <= l.Epoch {
		t.Fatalf("takeover: %v %v", next, e)
	}
	if _, e = s.FenceTask(ctx, *l, nil); !record.Is(e, ports.ErrLeaseLost) {
		t.Fatalf("old owner retained fence: %v", e)
	}
	second := fixtureAdmission("second", "task-00000000000000000000000000000002")
	if _, e = s.AdmitCommand(ctx, second); !record.Is(e, ports.ErrNodeCapacity) {
		t.Fatalf("unknown freed capacity: %v", e)
	}
	if p, e := s.PendingCommand(ctx, a.Task.ID); e != nil || p == nil || p.ID != cmd.ID || p.State != ports.CommandUnknown {
		t.Fatalf("lost original command: %v %v", p, e)
	}
}

func TestParentSlotAndStateRollbackTogether(t *testing.T) {
	s, ctx := testAuthority(t)
	spec := json.RawMessage(`{"base_commit":"fixture-base","repo_alias":"fixture","repo_root":"fixture","repo_key":"fixture","max_parallel":1,"order":["child"],"integration_node_id":"node","final_node_id":"node","bindings":{"node":{"root":"/fixture","key":"/fixture/.git"}},"parent":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}},"nodes":[{"id":"child","node_id":"node","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}]}`)
	p, e := s.CreateParent(ctx, ports.ParentAdmission{Definition: ports.ParentDefinition{Document: parentfixture.Frozen(t, spec)},
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Key: "parent", Digest: "fixture-digest", Operation: "submit"}})
	if e != nil {
		t.Fatal(e)
	}
	lease, e := s.ClaimParent(ctx, "fixture-owner", nil, time.Minute)
	if e != nil || lease == nil {
		t.Fatalf("claim parent: %v %v", lease, e)
	}
	state, e := record.Decode[record.Object](string(p.Document))
	if e != nil {
		t.Fatal(e)
	}
	nodes := record.Get[map[string]record.Object](state, "nodes")
	if e = nodes["child"].Set("state", "reserved"); e != nil {
		t.Fatal(e)
	}
	if e = state.Set("nodes", nodes); e != nil {
		t.Fatal(e)
	}
	data, e := record.JSON(state)
	if e != nil {
		t.Fatal(e)
	}
	after := p
	after.Document = record.Document(data)
	change := ports.ParentTransition{Before: p, After: after, Lease: lease}
	for _, sql := range []string{
		`CREATE FUNCTION ato_cluster.fail_parent() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture fault'; END; $$`,
		`CREATE TRIGGER fail_parent BEFORE UPDATE OF state ON ato_cluster.workflows FOR EACH ROW EXECUTE FUNCTION ato_cluster.fail_parent()`,
	} {
		if _, e = s.Pool.Exec(ctx, sql); e != nil {
			t.Fatal(e)
		}
	}
	if e = s.SaveTransition(ctx, change); e == nil {
		t.Fatal("failed parent state committed")
	}
	var slots int
	if e = s.Pool.QueryRow(ctx, "SELECT count(*) FROM ato_cluster.workflow_slots WHERE workflow_id=$1", p.Task.ID).Scan(&slots); e != nil || slots != 0 {
		t.Fatalf("orphan capacity slot: %d %v", slots, e)
	}
	if _, e = s.Pool.Exec(ctx, "DROP TRIGGER fail_parent ON ato_cluster.workflows"); e != nil {
		t.Fatal(e)
	}
	if e = s.SaveTransition(ctx, change); e != nil {
		t.Fatal(e)
	}
	p, e = s.Parent(ctx, p.Task.ID)
	if e != nil || len(p.Children) != 1 || p.Children[0].State != "reserved" {
		t.Fatalf("child reservation: %v %v", p.Children, e)
	}
	if e = s.Pool.QueryRow(ctx, "SELECT count(*) FROM ato_cluster.workflow_slots WHERE workflow_id=$1", p.Task.ID).Scan(&slots); e != nil || slots != 1 {
		t.Fatalf("capacity slot: %d %v", slots, e)
	}
}

func TestMigratePreservesRetiredWorkflowAndRollsBackDDL(t *testing.T) {
	s, ctx := testAuthority(t)
	for _, statement := range []string{
		"UPDATE ato_cluster.meta SET version=4 WHERE singleton",
		"DROP TABLE ato_cluster.workflow_commands",
		`INSERT INTO ato_cluster.workflows (id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
			VALUES ('workflow-fixture','fixture','legacy-key','legacy-request','{}','legacy-spec','{"status":"running"}',1,1)`,
	} {
		if _, e := s.Pool.Exec(ctx, statement); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := s.Migrate(ctx, true); !record.Is(e, ports.ErrBusy) {
		t.Fatalf("migration crossed retired workflow: %v", e)
	}
	checkSchema := func(want int, workflowCommands bool) {
		t.Helper()
		var version int
		var hasCommands bool
		var digest string
		e := s.Pool.QueryRow(ctx, `SELECT version,to_regclass('ato_cluster.workflow_commands') IS NOT NULL,
			(SELECT spec_digest FROM ato_cluster.workflows WHERE id='workflow-fixture') FROM ato_cluster.meta WHERE singleton`).
			Scan(&version, &hasCommands, &digest)
		if e != nil || version != want || hasCommands != workflowCommands || digest != "legacy-spec" {
			t.Fatalf("migration state: version=%d commands=%v digest=%q error=%v", version, hasCommands, digest, e)
		}
	}
	checkSchema(4, false)
	if _, e := s.Pool.Exec(ctx, `UPDATE ato_cluster.workflows SET state='{"status":"completed"}' WHERE id='workflow-fixture'`); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Migrate(ctx, true); e != nil {
		t.Fatal(e)
	}
	checkSchema(ports.PGSchemaVersion, true)
}
