package contract

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestAttemptLineExistsWithLegacyEmptyContext(t *testing.T) {
	file := ports.AttemptDiffFile{Patch: "diff --git a/app.go b/app.go\n--- a/app.go\n+++ b/app.go\n" +
		"@@ -57,4 +57,5 @@\n heading\n+extra heading\n\n-old body\n+new body\n tail\n" +
		"@@ -80 +81 @@\n-old end\n\\ No newline at end of file\n+new end\n\\ No newline at end of file\n" +
		"diff --git a/app.go b/app.go\n--- a/app.go\n+++ b/app.go\n@@ -0,0 +1 @@\n+new file\n"}
	for _, tc := range []struct {
		side string
		line int
		want bool
	}{
		{"before", 58, false}, {"before", 59, true},
		{"after", 59, false}, {"after", 60, true},
		{"before", 80, true}, {"after", 81, true},
		{"before", 81, false}, {"after", 82, false},
		{"before", 1, false}, {"after", 1, true},
	} {
		if got := AttemptLineExists(file, tc.side, tc.line); got != tc.want {
			t.Errorf("%s %d selectable = %v, want %v", tc.side, tc.line, got, tc.want)
		}
	}
}
