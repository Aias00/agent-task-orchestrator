package validate

import (
	"errors"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func requireUsageErr(t *testing.T, err error, label string) {
	t.Helper()
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrUsage {
		t.Fatalf("%s: got %T (%v), want APIError %s", label, err, err, ports.ErrUsage)
	}
}

func TestExecutionBoardQueryRejectsNonPositiveAndInvalidLimits(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
	}{
		{"limit_zero", map[string]any{"limit": 0, "assigned_to_me": true, "bogus": "1"}},
		{"limit_zero_str", map[string]any{"limit": "0", "root_task_id": "bad"}},
		{"limit_neg", map[string]any{"limit": -5, "display_phase": "not_a_phase"}},
		{"member_limit_zero", map[string]any{"member_limit": 0, "cursor": "a", "member_cursor": "b"}},
		{"member_limit_neg_str", map[string]any{"member_limit": "-1"}},
		{"limit_alpha", map[string]any{"limit": "abc"}},
		{"member_limit_float_str", map[string]any{"member_limit": "1.5"}},
		{"limit_bool", map[string]any{"limit": true}},
	}
	for _, tc := range cases {
		// Repeat to defeat Go's randomized map iteration order.
		for i := 0; i < 32; i++ {
			if _, err := ExecutionBoardQuery(tc.args); err == nil {
				t.Fatalf("%s (iter %d): unexpectedly succeeded", tc.name, i)
			} else {
				requireUsageErr(t, err, tc.name)
			}
		}
	}

	q, err := ExecutionBoardQuery(map[string]any{"limit": "1", "member_limit": 9999})
	if err != nil || q.Limit != 1 || q.MemberLimit != ports.ExecutionBoardMaxLimit {
		t.Fatalf("valid limits failed: %+v, %v", q, err)
	}
}

func TestExecutionBoardSortQuery(t *testing.T) {
	for _, sort := range []string{"created_desc", "created_asc", "updated_desc", "updated_asc"} {
		q, err := ExecutionBoardQuery(map[string]any{"sort": sort, "standalone_only": "true", "assigned_to_me": true, "limit": "1"})
		if err != nil || string(q.Sort) != sort || !q.StandaloneOnly || !q.AssignedToMe || q.Limit != 1 {
			t.Fatalf("sort %q: %+v %v", sort, q, err)
		}
	}
	for _, value := range []any{"", "recent", "created", "CREATED_DESC", " updated_desc", true, 3} {
		_, err := ExecutionBoardQuery(map[string]any{"sort": value})
		requireUsageErr(t, err, "invalid board sort")
	}
	q, err := ExecutionBoardQuery(nil)
	if err != nil || q.Sort.Temporal() || q.StandaloneOnly {
		t.Fatalf("legacy defaults: %+v %v", q, err)
	}
}
