package credential

import "testing"

func TestBearerCredentialDetectionPreservesProse(t *testing.T) {
	for _, prose := range []string{
		"bearer token missing", "bearer credential is required", "bearer authentication is disabled",
		"bearer token.", "bearer <token>", "bearer [redacted]",
	} {
		if Contains(prose) || RedactAssignments(prose) != prose || string(RedactTokens([]byte(prose), "[redacted]")) != prose {
			t.Errorf("ordinary prose redacted: %q", prose)
		}
	}
	for _, tc := range []struct{ input, want string }{
		{"Saw bearer fixture-value", "Saw bearer [redacted]"},
		{"Saw bearer YWJjZA==", "Saw bearer [redacted]"},
		{"bearer opaque-fixture-1234", "bearer [redacted]"},
		{"Proxy-Authorization: Bearer short", "Proxy-Authorization: Bearer [redacted]"},
		{`"Authorization": "Bearer short"`, `"Authorization": "Bearer [redacted]"`},
		{"ATO_SERVER_TOKEN_FIXTURE='opaque fixture'", "ATO_SERVER_TOKEN_FIXTURE=[redacted]"},
	} {
		if got := RedactAssignments(tc.input); got != tc.want || !Contains(tc.input) {
			t.Errorf("credential detection/redaction = %q, want %q", got, tc.want)
		}
	}
}

func TestPublicBearerRedactionIncludesShortValues(t *testing.T) {
	for _, value := range []string{"short", "fake-token", "a1"} {
		if got := RedactAssignments("uses bearer " + value); got != "uses bearer [redacted]" {
			t.Errorf("short bearer value was not redacted: %q", got)
		}
	}
}
