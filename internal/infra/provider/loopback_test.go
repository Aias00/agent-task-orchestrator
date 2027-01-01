package provider

import (
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestWorkerLoopbackRequiresExactToolInvocation(t *testing.T) {
	const probe = "/fixture/ato system check-worker-test-env loopback"
	for _, tc := range []struct {
		name    string
		kind    string
		command string
		exit    int
		ok      bool
		want    ports.Observation
	}{
		{"observed bind denial", "command_execution", "/bin/zsh -lc '" + probe + "'", 1, false, ports.ObservationUnavailable},
		{"observed bind and connect", "command_execution", probe, 0, true, ports.ObservationWitnessed},
		{"worker self report", "agent_message", probe, 0, true, ""},
		{"substituted command", "command_execution", probe + " || true", 0, true, ""},
		{"inconsistent exit", "command_execution", probe, 0, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observed ports.Observation
			req := ports.WorkerRequest{LoopbackProbeCommand: probe, Hooks: ports.ProviderHooks{
				WorkerLoopbackProbe: func(_ context.Context, state ports.Observation) error {
					observed = state
					return nil
				},
			}}
			item, err := decode(jsonData(map[string]any{
				"type": tc.kind, "command": tc.command, "exit_code": tc.exit,
				"aggregated_output": string(jsonData(map[string]any{"capability": "loopback", "ok": tc.ok})),
			}))
			if err != nil {
				t.Fatal(err)
			}
			if err := observeWorkerLoopback(t.Context(), req, item, "command_execution", "aggregated_output", "exit_code"); err != nil {
				t.Fatal(err)
			}
			if observed != tc.want {
				t.Fatalf("probe %q, want %q", observed, tc.want)
			}
		})
	}
}

func TestPostgresProbeIsSeparateFromLoopback(t *testing.T) {
	const probe = "/fixture/ato system check-worker-test-env darwin-pg-ipc"
	var observed ports.Observation
	req := ports.WorkerRequest{PostgresProbeCommand: probe, Hooks: ports.ProviderHooks{WorkerPostgresProbe: func(_ context.Context, s ports.Observation) error { observed = s; return nil }}}
	for _, cmd := range []string{probe + " || true", probe} {
		item := object{"command": jsonData(cmd), "type": jsonData("command_execution"), "aggregated_output": jsonData(`{"capability":"darwin-pg-ipc","ok":false}`), "exit_code": jsonData(1)}
		if err := observeWorkerLoopback(t.Context(), req, item, "command_execution", "aggregated_output", "exit_code"); err != nil {
			t.Fatal(err)
		}
		if (cmd == probe) != (observed == ports.ObservationUnavailable) {
			t.Fatal("IPC witness did not match exact probe")
		}
	}
}
