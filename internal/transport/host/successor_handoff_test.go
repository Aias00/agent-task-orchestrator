package host

import "testing"

func TestSuccessorNodeHandoffGuard(t *testing.T) {
	const value = "fixture-only-credential-0123456789"
	q := LocalQueries{rejectNodeHandoff: materialGuard(nil, value)}
	if q.handoffAllowed(t.Context(), "review "+value) || !q.handoffAllowed(t.Context(), "missing build target") {
		t.Fatal("node guard did not enforce the configured credential boundary")
	}
}
