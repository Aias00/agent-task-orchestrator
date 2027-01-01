package integrationtests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewFormatResumeRetainsImplementation(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 3}, nil)
	calls := 0
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls++
		if calls <= 3 {
			return ports.ReviewResult{Code: "INVALID_PROTOCOL", Detail: "fixture format failure"}
		}
		return regressionVerdict("approve")
	}
	r.run(t, "blocked", "INVALID_PROTOCOL")
	retryPrepareKind(t, r, ports.RunResume)
	r.run(t, "completed", "")
	if calls != 4 || r.workerCalls != 1 {
		t.Fatalf("reviews %d, worker calls %d", calls, r.workerCalls)
	}
}

func TestReviewFormatResumeWithChangedCandidate(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil)
	calls := 0
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls++
		if calls <= 3 {
			return ports.ReviewResult{Code: "INVALID_PROTOCOL", Detail: "fixture format failure"}
		}
		return regressionVerdict("approve")
	}
	r.run(t, "blocked", "INVALID_PROTOCOL")
	must(t, os.WriteFile(filepath.Join(r.prep.Worktree.Path, "new.txt"), []byte("new input"), 0600))
	retryPrepareKind(t, r, ports.RunResume)
	r.run(t, "completed", "")
	if calls != 4 || r.workerCalls != 2 {
		t.Fatalf("reviews %d, worker calls %d", calls, r.workerCalls)
	}
}

func TestReviewFormatResumeAfterRepair(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 3}, nil)
	calls := 0
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls++
		if calls == 1 {
			return regressionVerdict("request_changes", regressionFinding("R1"))
		}
		if calls <= 4 {
			return ports.ReviewResult{Code: "INVALID_PROTOCOL", Detail: "fixture format failure"}
		}
		if !strings.Contains(req.Prompt, "Frozen first-review plan") {
			t.Fatal("lost first review scope")
		}
		return regressionVerdict("approve")
	}
	r.run(t, "blocked", "INVALID_PROTOCOL")
	retryPrepareKind(t, r, ports.RunResume)
	r.run(t, "completed", "")
	if calls != 5 || r.workerCalls != 2 {
		t.Fatalf("reviews %d, worker calls %d", calls, r.workerCalls)
	}
}
