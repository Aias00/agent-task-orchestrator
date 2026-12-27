package contract

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestActionPolicy(t *testing.T) {
	policy, err := ParseActionPolicy([]byte(`{"version":1,"actions":{"task_admission":"ASK","host_check":"DENY","git_publication":"ALLOW"}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		action   ports.PolicyAction
		decision ports.PolicyDecision
		message  string
	}{
		{ports.PolicyTaskAdmission, ports.PolicyAsk, "Operator approval"},
		{ports.PolicyHostCheck, ports.PolicyDeny, "Action policy denies"},
		{ports.PolicyGitPublication, ports.PolicyAllow, ""},
		{"unknown", ports.PolicyDeny, "not permitted"},
	} {
		if got := policy.Decide(tc.action); got != tc.decision {
			t.Fatalf("%s: got %s, want %s", tc.action, got, tc.decision)
		}
		err := policy.Require(tc.action, nil)
		if tc.message == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil || HTTPStatus(err) != 403 || !strings.Contains(PublicError(err).Message, tc.message) {
			t.Fatalf("%s: unexpected error %v", tc.action, err)
		}
	}
	if zero, err := ParseActionPolicy(nil); err != nil || zero.Decide(ports.PolicyTaskAdmission) != ports.PolicyAllow {
		t.Fatalf("missing configuration: %v, %v", zero, err)
	}
}

func TestActionPolicyRejectsMalformedConfig(t *testing.T) {
	for _, raw := range []string{
		`null`,
		`{"version":1}`,
		`{"version":2,"actions":{}}`,
		`{"version":1,"Version":1,"actions":{}}`,
		`{"version":1,"actions":null}`,
		`{"version":1,"actions":{"host_check":"ALLOW","host_check":"DENY"}}`,
		`{"version":1,"actions":{"host_check":null}}`,
		`{"version":1,"actions":{"host_check":"allow"}}`,
		`{"version":1,"actions":{"unknown":"ALLOW"}}`,
		strings.Repeat(" ", 2049) + `{"version":1,"actions":{}}`,
	} {
		if _, err := ParseActionPolicy([]byte(raw)); err == nil || PublicError(err).Code != ports.ErrInvalidServerConfig {
			t.Fatalf("accepted invalid policy %q: %v", raw, err)
		}
	}
}
