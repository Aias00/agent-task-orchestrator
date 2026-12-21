package host

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestTerminalRuntimeState(t *testing.T) {
	tests := []struct {
		state ports.TaskState
		want  bool
	}{
		{state: "completed", want: true},
		{state: "stopped", want: true},
		{state: "blocked", want: false},
		{state: "running", want: false},
		{state: "", want: false},
	}
	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			if got := terminalRuntimeState(tt.state); got != tt.want {
				t.Fatalf("terminalRuntimeState(%q) = %v, want %v", tt.state, got, tt.want)
			}
		})
	}
}
