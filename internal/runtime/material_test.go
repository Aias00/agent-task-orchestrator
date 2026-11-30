package runtime

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type handoffLedger struct {
	ports.TaskRows
	ports.LocalRunTx
	events []ports.Event
}

func (l *handoffLedger) Runs(context.Context, ports.TaskID) ([]ports.RunRecord, error) {
	return nil, nil
}

func (l *handoffLedger) Events(_ context.Context, _ ports.TaskID, cursor *ports.EventID, limit int) ([]ports.Event, error) {
	start := max(0, len(l.events)-limit)
	if cursor != nil {
		start = int(*cursor)
	}
	return l.events[start:min(start+limit, len(l.events))], nil
}

func (l *handoffLedger) SaveProgress(_ context.Context, p ports.RunProgress) error {
	l.append(p.Run, p.Event.Kind, p.Event.Detail)
	// The original handoff must remain locatable even when it has fallen
	// out of the newest page by the time the writer looks up its reference.
	for range 205 {
		l.append(p.Run, "worker_usage", nil)
	}
	return nil
}

func (l *handoffLedger) append(run ports.RunBinding, kind string, detail ports.JSONDocument) {
	ref := ports.EventRef{TaskID: run.Task.ID, RunID: &run.RunID, ID: ports.EventID(len(l.events) + 1)}
	l.events = append(l.events, ports.Event{Ref: ref, Kind: kind, Detail: detail})
}

type handoffInputs struct {
	ports.TaskMaterialTx
}

func (handoffInputs) StoredInputs(context.Context, ports.TaskID) ([]ports.InputRecord, error) {
	return []ports.InputRecord{{Revision: 1}}, nil
}

func TestHandoffDispatchBindsExactAttemptAndSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(home, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	ctx := context.Background()
	binding := ports.RunBinding{Task: ports.TaskBinding{ID: "fixture-task"}, RunID: "fixture-run", Attempt: 2}
	row := ports.TaskRecord{Summary: ports.TaskSummary{Task: binding.Task}}
	inputs := ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}
	ledger := &handoffLedger{}
	ledger.append(binding, "native_input_ack", []byte(`{"revision":1}`))
	x := execution{engine: &Executor{Rows: ledger, Runs: ledger}, binding: binding, task: row, inputs: inputs}
	ref, _, err := x.handoff(ctx, nil, "")
	if err != nil || ref.ID != 2 {
		t.Fatalf("handoff ref = %+v, err = %v", ref, err)
	}

	for _, attempt := range []ports.Attempt{2, 3} {
		detail, err := document(map[string]any{"attempt": attempt, "revision": inputs.Revision, "input_sha256": inputs.Digest, "handoff": ref})
		if err != nil {
			t.Fatal(err)
		}
		ledger.append(binding, "worker_dispatch_open", detail)
		progress, handoff, err := ReadExecutionEvidence(ctx, ledger, handoffInputs{}, row, ports.RunRecord{Binding: binding, Kind: ports.RunResume})
		if attempt == 3 {
			if codeOf(err, "") != ports.ErrInvalidEvidence || handoff != nil {
				t.Fatalf("wrong attempt projected as evidence: %+v, %v", handoff, err)
			}
			continue
		}
		if err != nil || handoff == nil || handoff.Dispatch == nil || handoff.Binding.Attempt != 2 {
			t.Fatalf("handoff = %+v, err = %v", handoff, err)
		}
		if progress.NativeAck == nil || *progress.NativeAck != 1 || progress.Covered != nil || !progress.Pending {
			t.Fatalf("unexpected ACK or coverage: %+v", progress)
		}
	}
}
