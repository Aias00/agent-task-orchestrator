package validate

import (
	"errors"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestRuntimeDrainArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
		mode string
	}{
		{"drain", map[string]any{"mode": "drain", "request_id": "once"}, "drain"},
		{"open", map[string]any{"mode": "open", "request_id": "once"}, "open"},
		{"missing mode", map[string]any{"request_id": "once"}, ""},
		{"empty mode", map[string]any{"mode": "", "request_id": "once"}, ""},
		{"non-string mode", map[string]any{"mode": true, "request_id": "once"}, ""},
		{"unknown mode", map[string]any{"mode": "close", "request_id": "once"}, ""},
		{"missing request ID", map[string]any{"mode": "drain"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Arguments(ports.OpRuntimeDrain, tc.args)
			if tc.mode != "" {
				if err != nil || got["mode"] != tc.mode || got["request_id"] != tc.args["request_id"] {
					t.Fatalf("arguments = %v, err = %v", got, err)
				}
				return
			}
			var api *ports.APIError
			if !errors.As(err, &api) || api.Code != ports.ErrUsage {
				t.Fatalf("error = %v, want %s", err, ports.ErrUsage)
			}
		})
	}
}
