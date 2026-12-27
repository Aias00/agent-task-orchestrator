package provider

import (
	"path/filepath"

	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestWorkflowReviewAuthRequiresProtocolWitness(t *testing.T) {
	for _, tc := range []struct {
		name, stdout, stderr string
		exit                 int
		code                 ports.ErrorCode
	}{
		{"incidental_auth_words", `{"type":"result","result":"Test case not logged in"}`, "", 0, "INVALID_PROTOCOL"},
		{"stderr_auth_witness", "", "not logged in", 1, "AUTH_BLOCKED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, _ := batchAdapter(t, ports.ProviderClaude, tc.stdout, tc.stderr, tc.exit)
			result, err := adapter.RunReview(t.Context(), ports.ReviewRequest{
				Agent: ports.AgentSelection{Kind: ports.ProviderClaude}, SessionMode: "fresh_only",
				Worktree: t.TempDir(), RuntimeDir: filepath.Join(t.TempDir(), "runtime"), Prompt: "synthetic review",
			})
			if err != nil || result.Code != tc.code || result.OK {
				t.Fatalf("review: %+v, %v", result, err)
			}
			if tc.exit != 0 && (!strings.Contains(string(result.Metadata), `"auth_witness":"stderr"`) || strings.Contains(strings.ToLower(result.Detail), "strict json")) {
				t.Fatalf("authentication diagnostic: %+v", result)
			}
		})
	}
	recorded := time.Unix(17, 0)
	disabled := false
	for reason, category := range map[ports.ErrorCode]string{
		"INVALID_PROTOCOL": "protocol", "TIMEOUT": "timeout", "EXECUTABLE_UNAVAILABLE": "executable",
		"UNSUPPORTED_CAPABILITY": "capability", "NODE_UNAVAILABLE": "connectivity", "AUTH_BLOCKED": "",
	} {
		e := task.Explain(task.StatusFacts{Task: ports.TaskSummary{State: "blocked", Blocker: &reason, Updated: recorded},
			ReportedState: "idle", AuthorityIdle: true, ReviewerConfigured: &disabled, Source: "fixture", ObservedAt: &recorded})
		if e.ReasonCategory != category || e.Review != "disabled" || e.At == nil || !e.At.Equal(recorded) ||
			reason == "AUTH_BLOCKED" && e.Reason != "AUTH_EVIDENCE_UNKNOWN" {
			t.Fatalf("%s: %+v", reason, e)
		}
	}
}
