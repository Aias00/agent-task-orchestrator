package runtime

import (
	"bytes"
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type terminationRunTx struct {
	progress ports.RunProgress
}

func (f *terminationRunTx) CreateTask(context.Context, ports.TaskCreation) (ports.TaskRecord, error) {
	return ports.TaskRecord{}, nil
}
func (f *terminationRunTx) PrepareRun(context.Context, ports.RunPreparation) (ports.RunRecord, error) {
	return ports.RunRecord{}, nil
}
func (f *terminationRunTx) MarkRunStarted(context.Context, ports.RunClaim) error { return nil }
func (f *terminationRunTx) ClaimRun(context.Context, ports.RunClaim) (ports.RunRecord, error) {
	return ports.RunRecord{}, nil
}
func (f *terminationRunTx) RecordChild(context.Context, ports.RunBinding, *ports.ProcessIdentity) error {
	return nil
}
func (f *terminationRunTx) SaveProgress(_ context.Context, progress ports.RunProgress) error {
	f.progress = progress
	return nil
}
func (f *terminationRunTx) OpenDispatch(context.Context, ports.DispatchIntent) (ports.DispatchIntent, error) {
	return ports.DispatchIntent{}, nil
}
func (f *terminationRunTx) ResolveDispatch(context.Context, ports.DispatchIntent, ports.EffectState, *ports.ErrorCode) error {
	return nil
}
func (f *terminationRunTx) RequestStop(context.Context, ports.StopRequest) (ports.ControlReceipt, error) {
	return ports.ControlReceipt{}, nil
}
func (f *terminationRunTx) SettleStop(context.Context, ports.StopRequest, ports.ProcessDisposition) error {
	return nil
}
func (f *terminationRunTx) SettleRun(context.Context, ports.RunOutcome) (ports.RunRecord, error) {
	return ports.RunRecord{}, nil
}
func (f *terminationRunTx) RecordRecovery(context.Context, ports.RecoveryResolution) (ports.ControlReceipt, error) {
	return ports.ControlReceipt{}, nil
}

func TestClassifyWorkerTerminationKeepsExecutionUnknown(t *testing.T) {
	const reason = "This turn was stopped before it reached the model: the agent ran the same tool call 9 times in a row and got the same result every time (exec [REDACTED])"
	diagnostic := &ports.WorkerTerminationDiagnostic{
		Code: ports.ErrWorkerLoopDetected, Reason: reason,
		Source: "codex_batch", Runtime: ports.WorkerBatch, Execution: "unknown", SideEffects: "unknown",
	}
	code := ports.ErrWorkerLoopDetected
	decision := classifyWorker(ports.WorkerResult{FailureCode: &code, Termination: diagnostic}, nil, true)
	if decision.reason != ports.ErrExecutionUnknown || decision.effect != ports.EffectUnknown || decision.retry || decision.diagnostic != diagnostic {
		t.Fatalf("decision = %+v", decision)
	}

	store := &terminationRunTx{}
	execution := &execution{engine: &Executor{Runs: store, Redact: func(value string) string { return value }},
		binding: ports.RunBinding{Attempt: 1}, agent: ports.AgentSelection{Kind: ports.ProviderCodex, Transport: ports.WorkerBatch}}
	if err := execution.workerFailure(t.Context(), decision, ports.WorkerResult{Termination: diagnostic}, ports.DispatchIntent{Ref: ports.EventRef{ID: 1}}); err != nil {
		t.Fatal(err)
	}
	if store.progress.Event == nil || !bytes.Contains(store.progress.Event.Detail, []byte(reason)) {
		t.Fatalf("failure evidence = %s", store.progress.Event.Detail)
	}
}

func TestClassifyWorkerTerminationUsesExplicitNoSideEffectProof(t *testing.T) {
	diagnostic := &ports.WorkerTerminationDiagnostic{
		Code: ports.ErrProviderTurnInterrupted, Reason: "Provider turn interrupted: no request was issued",
		Source: "codex_batch", Runtime: ports.WorkerBatch, Execution: "none", SideEffects: "none", NoSideEffect: true,
	}
	decision := classifyWorker(ports.WorkerResult{Termination: diagnostic}, nil, false)
	if decision.reason != diagnostic.Code || decision.effect != ports.EffectNotIssued || decision.retry {
		t.Fatalf("decision = %+v", decision)
	}
}
