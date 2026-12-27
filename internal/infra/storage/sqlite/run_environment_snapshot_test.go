package sqlite

import (
	"bytes"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestRunEnvironmentSnapshotIsAvailableBeforeLaunchAndSurvivesSpecChange(t *testing.T) {
	store, ctx, task := fixtureLocal(t)
	p := ports.RunPreparation{Task: task.Summary.Task, RunID: "run-00000000000000000000000000000001",
		Kind: ports.RunInitial, ExpectedRowRevision: task.Revision, Frozen: task.Spec}
	run, err := store.PrepareRun(ctx, p)
	must(t, err)
	if run.State != ports.RunLaunching {
		t.Fatalf("phase %s", run.State)
	}
	initial, err := atoruntime.ReadRunEnvironment(ctx, store, task, run, false)
	must(t, err)
	snapshot := initial.Evidence.Snapshot
	if snapshot == nil || snapshot.Kind != p.Kind || snapshot.SpecSHA256 != p.Frozen.Digest ||
		snapshot.ExecutionPolicy != ports.ObserverOnly || initial.Evidence.SamplingStatus != "unavailable" {
		t.Fatalf("unexpected preparation evidence: %#v", initial.Evidence)
	}
	_, err = store.PrepareRun(ctx, p)
	must(t, err)
	// The environment read for this run uses the receipt, including after a
	// newer frozen spec becomes the current task spec.
	task.Spec.Contract.Agent = ports.AgentSelection{Kind: ports.ProviderPi, Transport: ports.WorkerBatch}
	task.Spec.Digest = contract.SHA256([]byte("newer spec"))
	retained, err := atoruntime.ReadRunEnvironment(ctx, store, task, run, true)
	must(t, err)
	if retained.Evidence.SnapshotSHA256 != initial.Evidence.SnapshotSHA256 ||
		retained.Evidence.Declared.Agent != snapshot.Declared.Agent || retained.Evidence.Snapshot.SpecSHA256 != snapshot.SpecSHA256 {
		t.Fatalf("historical evidence borrowed the current spec: %#v", retained.Evidence)
	}
	events, err := store.Events(ctx, task.Summary.Task.ID, nil, 100)
	must(t, err)
	for _, event := range events {
		if event.Kind != ports.RunEnvironmentSnapshotEvent {
			continue
		}
		scope := contract.RunEnvironmentScope(p.Task, p.RunID)
		// Replay must give us a single strictly shaped receipt.
		_, err = contract.ReadRunEnvironmentSnapshot(event.Detail, scope, p.RunID)
		must(t, err)
		tampered := bytes.Replace(event.Detail, []byte(`"platform"`), []byte(`"Platform"`), 1)
		store.execFixture(t, ctx, `UPDATE events SET detail_json=? WHERE id=?`, string(tampered), event.Ref.ID)
		_, err = atoruntime.ReadRunEnvironment(ctx, store, task, run, true)
		if !record.Is(err, ports.ErrInvalidEvidence) {
			t.Fatalf("accepted changed receipt: %v", err)
		}
		return
	}
	t.Fatal("run preparation did not persist a snapshot")
}
