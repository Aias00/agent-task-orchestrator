package integrationtests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/testfixture/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func privatePostgres(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	// The explicit gate covers initdb and a private PostgreSQL subprocess. No DSN is accepted.
	if os.Getenv("ATO_INTEGRATION_POSTGRES") != "1" {
		t.Skip("requires explicit permission to start temporary socket-only PostgreSQL")
	}
	isolated(t)
	initdb, err := exec.LookPath("initdb")
	must(t, err)
	control, err := exec.LookPath("pg_ctl")
	must(t, err)
	postgresfixture.RequireIPC(t)
	// Keep the Unix socket path within platform length limits.
	socket, err := os.MkdirTemp("/tmp", "ato-it-pg-")
	must(t, err)
	t.Cleanup(func() { must(t, os.RemoveAll(socket)) })
	database := filepath.Join(socket, "db")
	admin := func(ctx context.Context, binary string, args ...string) error {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = socket
		cmd.Env = []string{"HOME=" + socket, "LC_ALL=C", "PATH=" + filepath.Dir(binary) + ":/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s: %s", filepath.Base(binary), out)
		}
		return err
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	must(t, admin(ctx, initdb, "-D", database, "--username=fixture", "--auth=trust", "--no-locale", "--encoding=UTF8"))
	port := "55432"
	params := "-c listen_addresses='' -c unix_socket_directories=" + socket + " -c port=" + port
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := os.Stat(filepath.Join(database, "postmaster.pid")); err == nil {
			must(t, admin(cleanup, control, "-D", database, "-m", "immediate", "-w", "stop"))
		}
	})
	must(t, admin(ctx, control, "-D", database, "-l", filepath.Join(socket, "postgres.log"), "-o", params, "-w", "start"))
	for _, name := range []string{"PGSERVICE", "PGSERVICEFILE", "PGOPTIONS", "PGHOSTADDR", "PGPASSFILE", "PGPASSWORD"} {
		t.Setenv(name, "")
	}
	q := url.Values{"host": {socket}, "sslmode": {"disable"}, "port": {port}}
	dsn := url.URL{Scheme: "postgresql", User: url.User("fixture"), Path: "/postgres", RawQuery: q.Encode()}
	cfg, err := pgxpool.ParseConfig(dsn.String())
	must(t, err)
	if cfg.ConnConfig.Host != socket || len(cfg.ConnConfig.Fallbacks) != 0 {
		t.Fatal("PostgreSQL config escaped socket fixture")
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	must(t, err)
	t.Cleanup(pool.Close)
	return pool, ctx
}

func TestC15PostgresCapacityAfterSchedulerDisconnect(t *testing.T) {
	pool, ctx := privatePostgres(t)
	codec := contract.Codec{}
	node := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "fixture-node"}
	repo := ports.Repository{Alias: "demo", Root: os.Getenv("ATO_HOME") + "/repo", Key: ports.RepoKey(os.Getenv("ATO_HOME") + "/repo/.git")}
	token := contract.SHA256([]byte("node-token"))
	config := postgres.NodeConfig{Capacity: 1, Repositories: []ports.RepoAlias{repo.Alias}, TokenSHA: token}
	nodes := map[ports.NodeID]postgres.NodeConfig{node.Node: config}
	policy, err := contract.Encode(map[string]any{"nodes": map[ports.NodeID]any{node.Node: map[string]any{
		"url": "https://fixture.invalid", "capacity": config.Capacity, "repositories": config.Repositories, "token_sha256": config.TokenSHA,
	}}})
	must(t, err)
	s := &postgres.Store{Pool: pool, Cluster: node.Cluster, Policy: policy, PolicySHA: contract.SHA256(policy), Nodes: nodes, Codec: codec}
	_, err = s.Initialize(ctx)
	must(t, err)
	now := time.Now().UTC()
	must(t, s.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: node, Capacity: 1, Repositories: []ports.RepoAlias{repo.Alias}, ObservedAt: &now}, []ports.Repository{repo}, token))
	admission := func(id ports.TaskID, key ports.RequestKey) ports.ClusterAdmission {
		b := ports.TaskBinding{ID: id, Repository: repo, Kind: ports.StandaloneTask}
		doc := json.RawMessage(`{"worker_contract":{"acceptance":[]}}`)
		return ports.ClusterAdmission{
			Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Key: key, Digest: contract.SHA256([]byte(key)), Operation: ports.OpSubmit},
			Kind:    ports.CommandSubmit, Task: b, Frozen: &ports.ClusterTask{Task: b, Placement: ports.Placement{Node: node, Repo: repo.Alias, LocalTaskID: id},
				Spec: ports.FrozenSpec{Repo: repo, Base: "0000000000000000000000000000000000000001", Document: doc, Digest: contract.SHA256(doc)}, RawSpec: json.RawMessage(`{}`)},
		}
	}
	first, err := s.AdmitCommand(ctx, admission(taskOne, "first"))
	must(t, err)
	owner, err := s.ClaimTask(ctx, "owner-before-disconnect", time.Minute)
	must(t, err)
	if owner == nil {
		t.Fatal("missing first lease")
	}
	// Fixture records the pre-RPC intent and expires the lease using the database clock.
	command := first.Command
	command.State = ports.CommandUnknown
	must(t, s.SettleCommand(ctx, ports.ClusterSettlement{Lease: *owner, Command: &command}))
	_, err = pool.Exec(ctx, `UPDATE ato_cluster.tasks SET lease_until=clock_timestamp()-interval '1 second' WHERE task_id=$1`, taskOne)
	must(t, err)
	var calls int
	remote := cluster.RPCClient{Cluster: node.Cluster, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{node.Node: {URL: "https://fixture.invalid", Token: "node-token"}},
		HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			var wire struct {
				Operation string
				Arguments ports.TaskLease
			}
			must(t, json.NewDecoder(r.Body).Decode(&wire))
			if wire.Operation != "reconcile" || wire.Arguments.Epoch <= owner.Epoch || wire.Arguments.Owner == owner.Owner {
				t.Fatalf("unknown effect was issued again: %+v", wire)
			}
			return nil, errors.New("synthetic disconnection")
		})}}
	next := cluster.Scheduler{Authority: s, Nodes: remote, Owner: "owner-after-disconnect", LeaseDuration: time.Minute, RPCTimeout: time.Second}
	did, err := next.Tick(ctx)
	must(t, err)
	if !did || calls != 1 {
		t.Fatalf("scheduler did=%v rpc calls=%d", did, calls)
	}
	_, err = s.FenceTask(ctx, *owner, nil)
	requireCode(t, err, ports.ErrLeaseLost)
	_, err = s.AdmitCommand(ctx, admission(taskTwo, "second"))
	requireCode(t, err, ports.ErrNodeCapacity)
	pending, err := s.PendingCommand(ctx, taskOne)
	must(t, err)
	if pending == nil || pending.ID != command.ID || pending.State != ports.CommandUnknown {
		t.Fatalf("original issue was overwritten: %+v", pending)
	}
}
