package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestAutomationCLIRejectsRetiredCommands(t *testing.T) {
	for _, args := range [][]string{
		{"automation", "serve-webhooks", "--config", "fixture"},
		{"automation", "advance", "--config", "fixture"},
		{"automation", "trigger-fire"},
		{"automation", "vcs-create"},
		{"serve", "--automation-config", "fixture"},
		{"mcp", "--automation-config", "fixture"},
		{"cluster", "scheduler", "--automation-config", "fixture"},
	} {
		var out bytes.Buffer
		exit := Run(t.Context(), Options{Out: &out, Err: &out}, args)
		var result envelope.Result
		raw := bytes.TrimSpace(out.Bytes())
		if i := bytes.LastIndexByte(raw, '\n'); i >= 0 {
			raw = raw[i+1:]
		}
		if err := json.Unmarshal(raw, &result); err != nil || result.Error == nil ||
			result.Error.Code != ports.ErrUsage || exit != envelope.ExitCode(ports.ErrUsage) {
			t.Fatalf("%v reached a retired capability: %d %s", args, exit, out.String())
		}
	}
}

func TestHistoricalControlReadsOnlyLedgerBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "automation.json")
	raw := []byte(`{"control_id":"fixture","remotes":{"retired":{"write_token_env":"MISSING"}},"sources":{"retired":{"secret_env":"MISSING"}}}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readHistoricalControl(path); err != nil || got != "fixture" {
		t.Fatalf("historical control = %q, %v", got, err)
	}
}
