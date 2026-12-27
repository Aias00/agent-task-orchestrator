package postgres

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestLandingRepairSettlementQueuesOnceForPublishingRun(t *testing.T) {
	s, ctx := managedAuthorityFixture(t)
	const id ports.TaskID = "task-00000000000000000000000000000001"
	a := fixtureAdmission("submit", id)
	spec := &a.Frozen.Spec
	spec.Document = record.Document(`{"worker_contract":{"acceptance":[],"commit_on_completion":true}}`)
	spec.Digest = contract.SHA256(spec.Document)
	spec.Contract.CommitOnCompletion = true
	admitted, err := s.AdmitCommand(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.ClaimTask(ctx, "fixture-scheduler", time.Minute)
	if err != nil || lease == nil {
		t.Fatalf("claim: %v %v", lease, err)
	}
	c := admitted.Command
	c.State = ports.CommandAcknowledged
	run := ports.RunBinding{Task: a.Task, RunID: "run-00000000000000000000000000000001"}
	run.Task.Node = &a.Frozen.Placement.Node
	if err := s.BeginInputPublication(ctx, *lease, run, ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}); err != nil {
		t.Fatal(err)
	}
	settle := func(observed ports.RunID, command *ports.CommandRecord) error {
		doc, err := contract.Encode(map[string]any{
			"status": "blocked", "reason": ports.ErrLandingRepairRequired,
			"execution": map[string]any{"state": "idle", "verified": true, "run_id": observed},
		})
		if err != nil {
			return err
		}
		snapshot := ports.StatusView{Task: ports.TaskSummary{Task: a.Task}, Document: doc}
		return s.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: command, Snapshot: &snapshot})
	}
	if err := settle(run.RunID, &c); err != nil {
		t.Fatal(err)
	}
	task, err := s.ClusterTask(ctx, id)
	if err != nil || !task.Placement.Reserved || task.PublishRun == nil || *task.PublishRun != run.RunID || task.Version != c.Version {
		t.Fatalf("node settlement lost the publication witness: %+v %v", task, err)
	}
	if err := settle("run-00000000000000000000000000000002", nil); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.PendingCommand(ctx, id); pending != nil || err != nil {
		t.Fatalf("stale run queued %v, %v", pending, err)
	}
	if err := settle(run.RunID, nil); err != nil {
		t.Fatal(err)
	}
	if err := settle(run.RunID, nil); err != nil {
		t.Fatal(err)
	}
	pending, err := s.PendingCommand(ctx, id)
	if err != nil || pending == nil || pending.Kind != ports.CommandResume || pending.Principal != a.Request.Caller.Principal || pending.Version != c.Version+1 {
		t.Fatalf("expected authenticated repair resume, got %v %v", pending, err)
	}
	digest, err := contract.ClusterCommandDigest(id, string(pending.Kind), pending.Version, pending.Payload)
	if err != nil || pending.Digest != digest {
		t.Fatalf("unbound repair command: %v %v", pending, err)
	}
	task, err = s.ClusterTask(ctx, id)
	if err != nil || !task.Placement.Reserved || task.PublishRun != nil || task.Status != "queued" || task.Version != pending.Version {
		t.Fatalf("wrong repair state: %+v %v", task, err)
	}
	var count int
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM ato_cluster.commands WHERE task_id=$1 AND kind='resume'", id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("publication replay left %d resume commands: %v", count, err)
	}
}
