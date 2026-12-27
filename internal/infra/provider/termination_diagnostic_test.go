package provider

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestBoundedTerminationKeepsWholeUTF8Runes(t *testing.T) {
	prefix := strings.Repeat("a", 2047)
	if got := boundedTermination(prefix + "界"); !utf8.ValidString(got) || got != prefix {
		t.Fatalf("truncation returned %d bytes of valid UTF-8=%t", len(got), utf8.ValidString(got))
	}
}

func TestCodexTerminationDiagnosticRecognizesTypedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		code          ports.ErrorCode
	}{
		{"loop guard", "Worker terminated by loop guard: repeated write_stdin call", ports.ErrWorkerLoopDetected},
		{"turn interrupted", "Provider turn interrupted: the provider stopped the turn", ports.ErrProviderTurnInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := codexTerminationDiagnostic([]byte(tc.payload), []byte(`{"type":"turn.completed"}`), []byte("stderr"), ports.WorkerBatch)
			if d == nil || d.Code != tc.code || d.Runtime != ports.WorkerBatch || d.Execution != "unknown" || d.SideEffects != "unknown" || d.Reason != tc.payload {
				t.Fatalf("diagnostic = %+v", d)
			}
		})
	}
}

func TestCodexTerminationDiagnosticRecognizesRealLoopGuardEvidence(t *testing.T) {
	payload := syntheticFixture(t, "codex-loop-guard.txt")
	d := codexTerminationDiagnostic(payload, []byte(`{"type":"turn.completed"}`), []byte("stderr"), ports.WorkerBatch)
	if d == nil || d.Code != ports.ErrWorkerLoopDetected || d.Reason != strings.TrimSpace(string(payload)) ||
		d.Execution != "unknown" || d.SideEffects != "unknown" {
		t.Fatalf("diagnostic = %+v", d)
	}
}

func TestCodexTerminationDiagnosticRejectsOrdinaryProse(t *testing.T) {
	if d := codexTerminationDiagnostic([]byte("The worker saw a repeated write_stdin call and continued."), nil, nil, ports.WorkerBatch); d != nil {
		t.Fatalf("ordinary prose was trusted: %+v", d)
	}
}

func TestCodexTerminationDiagnosticDoesNotOverrideValidExitResult(t *testing.T) {
	payload := []byte(`{"status":"completed","summary":"Provider turn interrupted: the provider stopped the turn, but the task completed.","blocker":"","next_step":""}`)
	if d := codexTerminationDiagnosticIfUnvalidated(payload, "OK", payload, nil, []byte("Provider turn interrupted: stale prose"), ports.WorkerBatch); d != nil {
		t.Fatalf("valid exit result was treated as termination: %+v", d)
	}
}
