package runtime

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestClassifyWorkerTerminationKeepsExecutionUnknown(t *testing.T) {
	diagnostic := &ports.WorkerTerminationDiagnostic{
		Code: ports.ErrWorkerLoopDetected, Reason: "Worker terminated by loop guard: repeated write_stdin call",
		Source: "codex_batch", Runtime: ports.WorkerBatch, Execution: "unknown", SideEffects: "unknown",
	}
	code := ports.ErrWorkerLoopDetected
	decision := classifyWorker(ports.WorkerResult{FailureCode: &code, Termination: diagnostic}, nil, true)
	if decision.reason != ports.ErrExecutionUnknown || decision.effect != ports.EffectUnknown || decision.retry || decision.diagnostic != diagnostic {
		t.Fatalf("decision = %+v", decision)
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
