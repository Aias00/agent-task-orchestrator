package integrationtests

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// One cause, four distinct migration settlement paths. Exercise the real
// review/repair loop across a grant in the disposable task store.
func TestReviewFrozenEntryMatrix(t *testing.T) {
	operations := []string{"SettleVerificationExit", "SaveChecks", "SaveReview", "SettleRun"}
	f := regressionFinding("R5")
	var requirements, results []string
	for i, op := range operations {
		path := "stale owner | app.py#" + op
		requirements = append(requirements, "item "+path+" | reject settlement")
		results = append(results, fmt.Sprintf("%d pass | %s | rejected", i+1, path))
	}
	f.RequiredFix = strings.Join(requirements, "\n") + fixtureCases
	items := contract.RepairItems([]ports.Finding{f})
	const cases = "\noriginal empty | mismatch rejected\nvariant absent | absent witness rejected"
	approval := "recheck R5 resolved\nrule " + strings.Join(results, " || ") + cases
	t.Run("frozen_scope", func(t *testing.T) {
		old := f
		old.Evidence = "remaining 3\nreview still accepts stale owner"
		check := func(text string, want bool, extra ...ports.Finding) {
			t.Helper()
			verdict := "approve"
			if len(extra) > 0 {
				verdict = "request_changes"
			}
			v := regressionVerdict(verdict, extra...).Verdict
			v.CheckedItems = []string{text}
			err := contract.ValidateReviewScope(v, []ports.Criterion{{ID: "fixture"}}, []ports.Finding{old}, nil)
			if (err == nil) != want {
				t.Fatalf("valid=%v, got %v for %s", want, err, text)
			}
		}
		check(approval, true)
		for i, result := range results {
			check(strings.Replace(approval, result, "", 1), false)
			check(strings.Replace(approval, "#"+operations[i]+" |", "#"+operations[(i+1)%4]+" |", 1), false)
		}
		check(strings.Replace(approval, "variant absent", "variant changed", 1), false)
		reopened := strings.Replace(approval, results[1], "2 fail | stale owner | app.py#SaveChecks | exception E1 | receipt accepted", 1)
		exception := regressionFinding("E1")
		exception.RequiredFix = requirements[1] + fixtureCases
		check(reopened, false, exception)
		exception.Evidence = "exception data_integrity fixture\ncause stale owner\nreproduction replay stale receipt\nimpact incorrect settlement"
		check(reopened, true, exception)
		exception.RequiredFix = requirements[3] + fixtureCases
		check(reopened, false, exception)
	})
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
	usePanelsLauncher(r)
	worker := r.onWorker
	calls := 0
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if r.workerCalls > 1 && !slices.Equal(req.RepairItems, items) {
			t.Fatalf("worker %d lost frozen items: %v", r.workerCalls, req.RepairItems)
		}
		return worker(req)
	}
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls++
		switch calls {
		case 1:
			return regressionVerdict("request_changes", f)
		case 2:
			next := f
			next.Evidence = "remaining 3\nreview still accepts stale owner"
			out := regressionVerdict("request_changes", next)
			rows := slices.Clone(results)
			rows[2] = "3 fail | stale owner | app.py#SaveReview | accepted"
			out.Verdict.CheckedItems = []string{"recheck R5 unresolved\nrule " + strings.Join(rows, " || ") + cases}
			return out
		case 3, 4, 5:
			if !strings.Contains(req.Prompt, "remaining 3") || !strings.Contains(req.Prompt, "app.py#SettleRun") {
				t.Fatal("lost outstanding item or closed path after resume")
			}
			text := approval
			if calls == 3 {
				text = "recheck R5 resolved\nrule " + results[2] + cases
			} else if calls == 4 {
				text = strings.Replace(approval, "#SaveReview", "#SaveChecks", 1)
			}
			out := regressionVerdict("approve")
			out.Verdict.CheckedItems = []string{text}
			return out
		default:
			t.Fatal("extra review")
			return ports.ReviewResult{}
		}
	}
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	q := pendingReviewBudget(t, r)
	requireReply(t, panelsCLI(t, r, "answer", string(q.ID), "--answer", "+1"), "")
	retryPrepareKind(t, r, ports.RunResume)
	r.run(t, "completed", "")
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if calls != 5 || r.workerCalls != 3 || len(history.Items) != 3 {
		t.Fatalf("corrections changed settlement: reviews=%d workers=%d receipts=%d", calls, r.workerCalls, len(history.Items))
	}
}
