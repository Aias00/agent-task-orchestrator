package task

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRollingActivityWindow(t *testing.T) {
	var w protocolWindow
	feed := func(i int, boundary bool) {
		w.apply(ports.Event{Ref: ports.EventRef{ID: ports.EventID(i + 1)}}, ports.WorkerProtocolActivity{Sequence: i, Stream: "stream", Phase: "completed", Call: "call", IdleBoundary: boundary})
	}
	feed(210, false)
	if w.coverage() != "partial" {
		t.Fatal("lost prefix trusted")
	}
	feed(211, true)
	if w.coverage() != "open" {
		t.Fatal("unambiguous idle boundary not used")
	}
	feed(213, true)
	if w.coverage() != "partial" {
		t.Fatal("real gap concealed")
	}
}
