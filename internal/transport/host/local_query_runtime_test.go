package host

import (
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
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
			if got := task.TerminalState(string(tt.state)); got != tt.want {
				t.Fatalf("TerminalState(%q) = %v, want %v", tt.state, got, tt.want)
			}
		})
	}
}

func TestTerminalRuntimeEvidenceHidesHistoricalIncidents(t *testing.T) {
	raw := ports.JSONDocument(`{"incidents":[{"code":"EXECUTION_UNKNOWN"}],"incidents_truncated":true,"usage":{"samples":1}}`)
	var got map[string]any
	if err := json.Unmarshal(terminalRuntimeEvidence(raw), &got); err != nil {
		t.Fatal(err)
	}
	if incidents, ok := got["incidents"].([]any); !ok || len(incidents) != 0 || got["incidents_truncated"] != false {
		t.Fatalf("terminal runtime evidence retained incidents: %#v", got)
	}
}

func TestTerminalReservationBlocksExternalEffects(t *testing.T) {
	for _, tt := range []struct {
		name   string
		detail string
		want   bool
	}{
		{name: "land", detail: `{"operation":"land"}`, want: true},
		{name: "accept", detail: `{"operation":"accept"}`, want: true},
		{name: "submit", detail: `{"operation":"submit"}`, want: false},
		{name: "malformed", detail: `{`, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := terminalReservationBlocks(ports.Incident{Detail: ports.JSONDocument(tt.detail)})
			if got != tt.want {
				t.Fatalf("terminalReservationBlocks(%s) = %v, want %v", tt.detail, got, tt.want)
			}
		})
	}
}
