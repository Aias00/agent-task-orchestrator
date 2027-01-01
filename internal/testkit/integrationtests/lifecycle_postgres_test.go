package integrationtests

import (
	"fmt"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
)

func TestLifecycleClusterResumesRemotePageAfterCollectorLoss(t *testing.T) {
	pool, ctx := privatePostgres(t)
	node := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "fixture-node"}
	repo := ports.Repository{Alias: "demo", Root: "/fixture/repo", Key: "/fixture/repo/.git"}
	token := contract.SHA256([]byte("fixture-token"))
	cfg := postgres.NodeConfig{Capacity: 2, Repositories: []ports.RepoAlias{repo.Alias}, TokenSHA: token}
	policy, err := contract.Encode(map[string]any{"nodes": map[string]any{"edge": map[string]any{
		"url": "https://fixture.invalid", "capacity": cfg.Capacity, "repositories": cfg.Repositories, "token_sha256": token,
	}}})
	must(t, err)
	s := initPostgresController(t, ctx, pool, node.Cluster, map[ports.NodeID]postgres.NodeConfig{node.Node: cfg}, policy)
	must(t, s.EnsureLifecycle(ctx))
	now := time.Now().UTC()
	must(t, s.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: node, Capacity: 2, Repositories: []ports.RepoAlias{repo.Alias}, ObservedAt: &now}, []ports.Repository{repo}, token))
	b := ports.TaskBinding{ID: taskOne, Repository: repo, Kind: ports.StandaloneTask}
	doc := ports.JSONDocument(`{"worker_contract":{"acceptance":[]}}`)
	receipt, err := s.AdmitCommand(ctx, ports.ClusterAdmission{
		Task: b, Kind: ports.CommandSubmit, Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "test-lifecycle", Digest: contract.SHA256([]byte("test"))},
		Frozen: &ports.ClusterTask{Task: b, Placement: ports.Placement{Node: node, Repo: repo.Alias, LocalTaskID: taskOne},
			Spec: ports.FrozenSpec{Base: "0000000000000000000000000000000000000001", Repo: repo, Document: doc, Digest: contract.SHA256(doc)}, RawSpec: ports.JSONDocument(`{}`)},
	})
	must(t, err)
	streams, err := s.LifecycleStreams(ctx, taskOne, 0, 10)
	must(t, err)
	if len(streams) != 2 || streams[0].State != "not_reported" || streams[1].State != "not_reported" {
		t.Fatalf("admission did not publish stream intents: %+v", streams)
	}
	// Prioritize the runtime source for this test and explicitly expire its
	// collector reservation to simulate loss before committing the reply.
	_, err = pool.Exec(ctx, "UPDATE ato_cluster.lifecycle_stream SET next_poll=clock_timestamp()+interval '1 hour' WHERE source='journal'")
	must(t, err)
	original, err := s.ClaimLifecycleStream(ctx)
	must(t, err)
	if original == nil {
		t.Fatal("no runtime stream to collect")
	}
	entry := ports.LifecycleEntry{Cursor: 11, EventID: fmt.Sprintf("sqlite:%s:11", taskOne), TaskID: taskOne, RunID: pointer(runOne), CommandID: receipt.Command.ID, Kind: "run_prepared"}
	page := ports.LifecycleNodePage{Present: true, LifecyclePage: ports.LifecyclePage{Entries: []ports.LifecycleEntry{entry}}}
	_, err = pool.Exec(ctx, "UPDATE ato_cluster.lifecycle_stream SET next_poll=clock_timestamp() WHERE id=$1", original.ID)
	must(t, err)
	reopened := &postgres.Store{Pool: pool, Cluster: s.Cluster, Nodes: s.Nodes, Policy: s.Policy, PolicySHA: s.PolicySHA, Codec: s.Codec}
	must(t, reopened.EnsureLifecycle(ctx))
	current, err := reopened.ClaimLifecycleStream(ctx)
	must(t, err)
	if current == nil || current.PollEpoch <= original.PollEpoch || current.Cursor != original.Cursor {
		t.Fatalf("lost page was acknowledged: original=%+v current=%+v", original, current)
	}
	requireCode(t, s.FinishLifecycleStream(ctx, *original, &page), ports.ErrStaleRequest)
	must(t, reopened.FinishLifecycleStream(ctx, *current, &page))
	requireCode(t, reopened.FinishLifecycleStream(ctx, *current, &page), ports.ErrStaleRequest)
	_, err = pool.Exec(ctx, "UPDATE ato_cluster.lifecycle_stream SET next_poll=clock_timestamp() WHERE id=$1", current.ID)
	must(t, err)
	offline, err := reopened.ClaimLifecycleStream(ctx)
	must(t, err)
	if offline == nil || offline.Cursor != entry.Cursor {
		t.Fatalf("committed acknowledgement missing: %+v", offline)
	}
	must(t, reopened.FinishLifecycleStream(ctx, *offline, nil))
	stream, err := reopened.LifecycleStream(ctx, taskOne, offline.ID)
	must(t, err)
	retained, err := reopened.LifecycleNodeEvents(ctx, stream.ID, nil, 0, 10)
	must(t, err)
	run, err := reopened.LifecycleCommandRun(ctx, taskOne, receipt.Command.ID)
	must(t, err)
	if stream.State != "unknown" || len(retained.Entries) != 1 || run != runOne || stream.Cursor != entry.Cursor {
		t.Fatalf("offline evidence was lost or repeated: %+v %+v %s", stream, retained, run)
	}
}
