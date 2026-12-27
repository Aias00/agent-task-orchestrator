package record

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestWorkerBlockerReadBoundary(t *testing.T) {
	makeReceipt := func(size int) string {
		const prefix = `{"status":"blocked","reported":true,"blocker_details":{"version":1,"category":"other"},"padding":"`
		const suffix = `"}`
		raw := prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
		if len(raw) != size || !json.Valid([]byte(raw)) {
			t.Fatalf("fixture is not valid JSON at %d bytes", size)
		}
		return raw
	}
	for _, size := range []int{contract.WorkerBlockerEventMaxBytes - 1, contract.WorkerBlockerEventMaxBytes} {
		if got := WorkerBlocker(makeReceipt(size), ports.RunID("run-fixture"), 9); got == nil {
			t.Fatalf("valid receipt at %d bytes was dropped", size)
		}
	}
	if got := WorkerBlocker(makeReceipt(contract.WorkerBlockerEventMaxBytes+1), ports.RunID("run-fixture"), 9); got != nil {
		t.Fatal("valid receipt over the event budget was returned")
	}
}
