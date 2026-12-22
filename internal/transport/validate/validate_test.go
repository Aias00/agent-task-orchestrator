package validate

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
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

func TestOptionalTaskRejectsInvalidIdentifiers(t *testing.T) {
	validTask := "task-0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name string
		op   ports.Operation
		args map[string]any
	}{
		{"status child", ports.OpStatus, map[string]any{"task_id": validTask, "child_task_id": "not-a-task"}},
		{"stop child", ports.OpStop, map[string]any{"task_id": validTask, "request_id": "request-key", "child_task_id": "not-a-task"}},
		{"list cursor", ports.OpList, map[string]any{"cursor": "not-a-task"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var api *ports.APIError
			if _, err := Arguments(tc.op, tc.args); !errors.As(err, &api) || api.Code != ports.ErrUsage {
				t.Fatalf("accepted invalid optional task %v: %v", tc.args, err)
			}
		})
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

func TestTimelineEventKindsArguments(t *testing.T) {
	for _, op := range []ports.Operation{ports.OpTrace, ports.OpEvidence} {
		args := map[string]any{"task_id": "task-0123456789abcdef0123456789abcdef"}
		if op == ports.OpEvidence {
			args["section"] = "trace"
		}
		args["event_kinds"] = []any{"worker_started", "worker-finished", "worker_started"}
		got, err := Arguments(op, args)
		if err != nil {
			t.Fatal(err)
		}
		if q := TimelineQuery(got); q == nil || !slices.Equal(q.EventKinds, []string{"worker-finished", "worker_started"}) {
			t.Fatalf("%s query = %+v", op, q)
		}
		args["event_id"] = json.Number("1")
		if _, err := Arguments(op, args); err == nil {
			t.Fatalf("%s combined exact event and whitelist", op)
		}
		delete(args, "event_id")
		for _, bad := range []any{nil, "worker_started", []any{true}, []any{""}, []any{"upperCASE"}, []any{"a,b"},
			[]any{strings.Repeat("a", 65)}, slices.Repeat([]string{"valid"}, 33)} {
			args["event_kinds"] = bad
			var api *ports.APIError
			if _, err := Arguments(op, args); !errors.As(err, &api) || api.Code != ports.ErrUsage {
				t.Fatalf("%s accepted invalid event kinds %v: %v", op, bad, err)
			}
		}
		args["event_kinds"] = []any{}
		got, err = Arguments(op, args)
		if err != nil || TimelineQuery(got) != nil {
			t.Fatalf("%s empty event kinds changed legacy format: %v %v", op, got, err)
		}
	}
	args := map[string]any{"task_id": "task-0123456789abcdef0123456789abcdef", "section": "run_usage",
		"run_id": "run-0123456789abcdef0123456789abcdef", "event_kinds": []string{"worker_started"}}
	if _, err := Arguments(ports.OpEvidence, args); err == nil {
		t.Fatal("non-trace evidence accepted an event filter")
	}
	legacy, _ := json.Marshal(ports.TimelineQuery{})
	empty, _ := json.Marshal(ports.TimelineQuery{EventKinds: []string{}})
	if string(legacy) != "{}" || string(empty) != string(legacy) {
		t.Fatalf("legacy timeline wire changed: %s %s", legacy, empty)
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

func TestStrictObjectRejectsNestedDuplicates(t *testing.T) {
	for _, raw := range []string{
		`{"spec":{"base_ref":"first","base_ref":"second"}}`,
		`{"materials":[{"path":"first","path":"second"}]}`,
	} {
		var api *ports.APIError
		if _, err := StrictObject([]byte(raw)); !errors.As(err, &api) || api.Code != ports.ErrInvalidJSON {
			t.Fatalf("expected invalid JSON, got %v", err)
		}
	}
	args, err := StrictObject([]byte(`{"items":[{"id":9223372036854775807},{"id":1e2}]}`))
	if err != nil {
		t.Fatal(err)
	}
	items := args["items"].([]any)
	if items[0].(map[string]any)["id"] != json.Number("9223372036854775807") ||
		items[1].(map[string]any)["id"] != json.Number("1e2") {
		t.Fatalf("number tokens changed: %v", items)
	}
}

func TestOperationRejectsFieldFromUnrelatedOperation(t *testing.T) {
	_, err := Arguments(ports.OpStop, map[string]any{
		"task_id": "task-0123456789abcdef0123456789abcdef", "request_id": "once", "text": "input material",
	})
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrUsage {
		t.Fatalf("expected usage error, got %v", err)
	}
}
