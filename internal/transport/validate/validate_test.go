package validate

import (
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestStatusArgumentsByAuthority(t *testing.T) {
	args := map[string]any{
		"task_id": "task-0123456789abcdef0123456789abcdef", "result_key": "delivery-1", "overview": true,
	}
	got, err := Arguments(ports.OpStatus, args)
	if err != nil || got["result_key"] != args["result_key"] || got["overview"] != true {
		t.Fatalf("status = %v, err = %v", got, err)
	}

	args["command_cursor"], args["command_limit"] = json.Number("0"), "25"
	got, err = ClusterArguments(ports.OpStatus, args)
	if err != nil || got["command_cursor"] != int64(0) || got["command_limit"] != int64(25) {
		t.Fatalf("cluster status = %v, err = %v", got, err)
	}
	if _, err := LocalCLIArguments(ports.OpStatus, args); err == nil {
		t.Fatal("local status accepted cluster command pagination")
	}
}

func TestEvidenceTracePaginationWithTimeline(t *testing.T) {
	args := map[string]any{
		"task_id": "task-0123456789abcdef0123456789abcdef", "section": "trace",
		"trace_version": json.Number("1"), "cursor": json.Number("9223372036854775807"), "limit": json.Number("20"),
	}
	got, err := Arguments(ports.OpEvidence, args)
	if err != nil || got["cursor"] != int64(math.MaxInt64) || got["limit"] != int64(20) {
		t.Fatalf("trace evidence = %v, err = %v", got, err)
	}
	if query := TimelineQuery(got); query == nil || query.Version == nil || *query.Version != 1 {
		t.Fatalf("timeline query = %+v", query)
	}
	args["cursor"] = "1"
	if _, err := Arguments(ports.OpEvidence, args); err == nil {
		t.Fatal("trace evidence accepted a quoted cursor")
	}
	args["cursor"] = json.Number("1")
	args["review_id"] = json.Number("3")
	if _, err := Arguments(ports.OpEvidence, args); err == nil {
		t.Fatal("trace evidence accepted a review filter")
	}
}

func TestEvidenceRunUsageAcceptsExactRunWithoutHistoryCursor(t *testing.T) {
	args := map[string]any{
		"task_id": "task-0123456789abcdef0123456789abcdef", "section": "run_usage",
		"run_id": "run-0123456789abcdef0123456789abcdef",
	}
	got, err := Arguments(ports.OpEvidence, args)
	if err != nil || got["run_id"] != args["run_id"] {
		t.Fatalf("selected run usage = %v, err = %v", got, err)
	}
	args["cursor"] = json.Number("1")
	if _, err := Arguments(ports.OpEvidence, args); err == nil {
		t.Fatal("single-run usage accepted a history cursor")
	}
}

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
