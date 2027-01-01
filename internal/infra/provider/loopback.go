package provider

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Only a completed tool invocation of the exact ATO probe yields an
// observation. Agent messages and structured final responses carry no probe.
func observeWorkerLoopback(ctx context.Context, req ports.WorkerRequest, item object, itemType, outputField, exitField string) error {
	if err := observeCapability(ctx, req.PostgresProbeCommand, req.Hooks.WorkerPostgresProbe, "darwin-pg-ipc", item, itemType, outputField, exitField); err != nil {
		return err
	}
	return observeCapability(ctx, req.LoopbackProbeCommand, req.Hooks.WorkerLoopbackProbe, "loopback", item, itemType, outputField, exitField)
}
func observeCapability(ctx context.Context, command string, witness func(context.Context, ports.Observation) error, capability string, item object, itemType, outputField, exitField string) error {
	if command == "" || witness == nil || field[string](item, "type") != itemType {
		return nil
	}
	observed := field[string](item, "command")
	if observed != command {
		shell, script, ok := strings.Cut(observed, " -lc ")
		switch filepath.Base(shell) {
		case "sh", "bash", "zsh":
		default:
			return nil
		}
		if !ok || (script != "'"+command+"'" && script != strconv.Quote(command)) {
			return nil
		}
	}
	var result struct {
		Capability string `json:"capability"`
		OK         *bool  `json:"ok"`
	}
	exit := field[*int](item, exitField)
	if exit == nil || json.Unmarshal([]byte(field[string](item, outputField)), &result) != nil ||
		result.Capability != capability || result.OK == nil {
		return nil
	}
	switch {
	case *exit == 0 && *result.OK:
		return witness(ctx, ports.ObservationWitnessed)
	case *exit == 1 && !*result.OK:
		return witness(ctx, ports.ObservationUnavailable)
	default:
		return nil
	}
}
