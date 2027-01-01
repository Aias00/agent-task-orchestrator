package integrationtests

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewFrozenPlanAcrossResumes(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 1}, nil)
	usePanelsLauncher(r)
	worker := r.onWorker
	const marker = "first-pass-only-observation"
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if r.workerCalls > 1 && (!strings.Contains(req.Prompt, marker) || strings.Contains(req.Prompt, "meaningful combinations")) {
			t.Fatal("worker did not receive the frozen cases")
		}
		return worker(req)
	}
	calls := 0
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls++
		if calls == 1 {
			out := regressionVerdict("request_changes", regressionFinding("R1"))
			out.Verdict.CheckedItems = []string{"criterion fixture\nrule handle inputs\noriginal case fail | empty | app.py#handle | rejected\nvariant case pass | absent | app.py#handle | rejected || case pass | default | API | " + marker}
			return out
		}
		if !strings.Contains(req.Prompt, marker) || strings.Contains(req.Prompt, "meaningful combinations") || req.Binding.Round != 1 {
			t.Fatal("resume lost first plan or restarted audit")
		}
		if calls == 2 {
			out := regressionVerdict("request_changes", regressionFinding("R1"))
			out.Verdict.CheckedItems = []string{"recheck R1 variant\nrule handle inputs\noriginal empty | fixed\nvariant unrelated | failed"}
			return out
		}
		if calls == 3 {
			if !strings.Contains(req.Prompt, "copy both case names") {
				t.Fatal("missing scope correction")
			}
			return regressionVerdict("request_changes", regressionFinding("R1"))
		}
		return regressionVerdict("approve")
	}
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	for i := 0; i < 2; i++ {
		q := pendingReviewBudget(t, r)
		requireReply(t, panelsCLI(t, r, "answer", string(q.ID), "--answer", "+1"), "")
		retryPrepareKind(t, r, ports.RunResume)
		if i == 0 {
			r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
		} else {
			r.run(t, "completed", "")
		}
	}
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if len(history.Items) != 3 || calls != 4 || r.workerCalls != 3 {
		t.Fatalf("scope correction consumed a worker or verdict: calls=%d workers=%d receipts=%d", calls, r.workerCalls, len(history.Items))
	}
}

func TestReviewExpansionCannotConsumeAnotherRound(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 3}, nil)
	calls := 0
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls++
		if req.Binding.Round == 1 {
			return regressionVerdict("request_changes", regressionFinding("R1"))
		}
		if req.Binding.Round != 2 || !strings.Contains(req.Prompt, "Frozen first-review plan") {
			t.Fatal("correction lost original review scope")
		}
		// A previously missed ordinary issue has no verified regression evidence.
		return regressionVerdict("request_changes", regressionFinding("extra"))
	}
	r.run(t, "blocked", "INVALID_PROTOCOL")
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if calls != 4 || r.workerCalls != 2 || len(history.Items) != 1 {
		t.Fatalf("invalid review was settled: calls=%d workers=%d receipts=%d", calls, r.workerCalls, len(history.Items))
	}
}

func TestIncompleteRepairReturnsToWorkerBeforeReview(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
	finding := regressionFinding("R13")
	finding.RequiredFix = "item temporary outage | app.py#retry | reuse request key after temporary outage\nitem revocation | app.py#clear | discard the old draft on revocation" + fixtureCases
	worker := r.onWorker
	checks, reviews := 0, 0
	r.onCheck = func(ports.ExecRequest) int { checks++; return 0 }
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		result := worker(req)
		if r.workerCalls == 1 {
			return result
		}
		if len(req.RepairItems) != 4 || !strings.Contains(req.Prompt, "R13:2") {
			t.Fatal("lost obligations on retry")
		}
		result.Summary = "All issues fixed"
		for _, item := range req.RepairItems {
			if r.workerCalls == 2 && item.ID == "R13:2" {
				continue
			}
			result.RepairChecks = append(result.RepairChecks, ports.WorkerRepairCheck{ItemID: item.ID, Verified: true, Path: "app.py", Lines: "L1", Observation: fixtureObservation(item, "replayed ")})
		}
		if r.workerCalls == 3 && (!strings.Contains(req.Prompt, "missing repair items: R13:2") || checks != 1 || reviews != 1) {
			t.Fatal("partial fix advanced or lost its diagnostic")
		}
		return result
	}
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		reviews++
		if reviews == 1 {
			return regressionVerdict("request_changes", finding)
		}
		if r.workerCalls != 3 || req.Binding.Round != 2 || !strings.Contains(req.Prompt, "replayed R13:2") {
			t.Fatal("review did not receive corrected evidence")
		}
		return regressionVerdict("approve")
	}
	r.run(t, "completed", "")
	if reviews != 2 || checks != 2 || r.workerCalls != 3 {
		t.Fatalf("reviews=%d checks=%d workers=%d", reviews, checks, r.workerCalls)
	}
	events, err := r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	receipts := 0
	for _, e := range events {
		if e.Kind != "worker_repair_coverage" {
			continue
		}
		receipts++
		record := decode[struct {
			Complete bool
			Checks   []ports.WorkerRepairCheck `json:"repair_checks"`
			Attempt  int
			Reason   string
		}](t, e.Detail)
		if len(record.Checks) != record.Attempt+1 || record.Complete != (record.Attempt == 3) || (!record.Complete && !strings.Contains(record.Reason, "R13:2")) {
			t.Fatalf("receipt: %s", e.Detail)
		}
	}
	if receipts != 2 {
		t.Fatalf("got %d repair receipts", receipts)
	}
}

func TestMissingRepairEvidenceStopsAtExecutionLimit(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
	reviews := 0
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		reviews++
		return regressionVerdict("request_changes", regressionFinding("R13"))
	}
	worker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		w := worker(req)
		w.RepairChecks = []ports.WorkerRepairCheck{}
		return w
	}
	r.run(t, "blocked", "WORKER_FAILED")
	if reviews != 1 || r.workerCalls != 3 {
		t.Fatalf("reviews=%d workers=%d", reviews, r.workerCalls)
	}
}

func TestRepairBlockedCandidateCannotBypassCoverage(t *testing.T) {
	for _, suggest := range []bool{false, true} {
		name := "needs-help"
		if suggest {
			name = "suggested-verification"
		}
		t.Run(name, func(t *testing.T) {
			r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
			reviews := 0
			r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
				reviews++
				if reviews == 1 {
					return regressionVerdict("request_changes", regressionFinding("R13"))
				}
				return regressionVerdict("approve")
			}
			worker := r.onWorker
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				out := worker(req)
				if r.workerCalls == 2 {
					out.Status = ports.WorkerBlocked
					out.NextStep = "Need evidence"
					if suggest {
						out.AcceptanceSuggestions = []string{"fixture"}
					}
				}
				if r.workerCalls == 3 && !strings.Contains(req.Prompt, "missing repair items: R13:1") {
					t.Fatal("failed to report missing evidence")
				}
				return out
			}
			if suggest {
				r.run(t, "completed", "")
				if reviews != 2 || r.workerCalls != 3 {
					t.Fatal("incomplete candidate entered review")
				}
			} else {
				r.run(t, "blocked", "WORKER_BLOCKED")
				if reviews != 1 || r.workerCalls != 2 {
					t.Fatal("intervention caused an automatic retry")
				}
			}
		})
	}
}

func TestRepairRetrySurvivesStopAndRepeatedResume(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts int
		same     bool
		reason   ports.ErrorCode
	}{
		{"different-gaps", 2, false, "WORKER_FAILED"},
		{"same-gap", 4, true, "REPEATED_NO_PROGRESS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil, func(w map[string]any) {
				w["max_attempts"] = tc.attempts
				w["max_no_progress_rounds"] = 1
			})
			reviews := 0
			r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
				reviews++
				return regressionVerdict("request_changes", regressionFinding("R13"))
			}
			worker := r.onWorker
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				if r.workerCalls == 1 {
					return worker(req)
				}
				if r.workerCalls > 4 {
					t.Fatal("exhausted repair started another worker")
				}
				if r.workerCalls == 3 {
					_, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
					must(t, err)
				}
				out := ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted, RepairChecks: []ports.WorkerRepairCheck{}}
				if r.workerCalls == 4 && !tc.same {
					out.RepairChecks = append(out.RepairChecks, ports.WorkerRepairCheck{ItemID: "R13:1", Verified: true, Path: "app.py", Lines: "L1", Observation: "handle | resolved first gap"})
				}
				return out
			}
			r.run(t, "stopped", "STOPPED")
			for _, want := range []int{1, 2, 2} {
				retryPrepareKind(t, r, ports.RunResume)
				prepared, err := r.store.Run(r.ctx, r.prep.RunID)
				must(t, err)
				if c := prepared.Preparation.ReviewContinuation; c == nil || c.RepairFailures != want || c.Used != 1 {
					t.Fatalf("resume lost or replayed a failure: %+v, want %d", c, want)
				}
				r.run(t, "blocked", tc.reason)
				end, err := r.store.Run(r.ctx, r.prep.RunID)
				must(t, err)
				stage := decode[map[string]any](t, end.Stage)
				if stage["execution_failures"] != float64(2) || stage["review_rework_rounds"] != float64(1) || r.workerCalls != 4 || reviews != 1 {
					t.Fatalf("workers=%d reviews=%d stage=%s", r.workerCalls, reviews, end.Stage)
				}
				if want == 2 && !tc.same {
					queue, err := r.store.NoticeHistory(r.ctx, taskOne)
					must(t, err)
					if len(queue) == 0 {
						t.Fatal("missing notice for exhausted repair attempts")
					}
					delivery := queue[len(queue)-1]
					requireActionableBody(t, delivery.Body, "跨运行", "执行次数", "未派发")
					if !strings.Contains(delivery.Body, string(r.prep.RunID)) {
						t.Fatal("prior continuation supplied the notice")
					}
				}
			}
		})
	}
}

// Two operations share one authorization rule. A recheck cannot silently
// substitute the other operation after a budget grant and a fresh run.
func TestReviewFrozenPathsAcrossBudgetGrant(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
	usePanelsLauncher(r)
	f := regressionFinding("F02")
	f.RequiredFix = "item revoked before prepare | app.py#child | no child workspace\nitem revoked before prepare | app.py#standalone | no standalone record" + fixtureCases
	const first = "criterion fixture\nrule check before first effect\noriginal case fail | revoked before prepare | app.py#child | tree created\nvariant case fail | revoked before prepare | app.py#standalone | row created"
	const cases = "\noriginal empty | tested child\nvariant absent | tested standalone"
	calls := 0
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls++
		current := f
		switch calls {
		case 1:
			out := regressionVerdict("request_changes", current)
			out.Verdict.CheckedItems = []string{first}
			return out
		case 2:
			current.Evidence = "remaining 2\nstandalone created a record"
			out := regressionVerdict("request_changes", current)
			out.Verdict.CheckedItems = []string{"recheck F02 unresolved\nrule 1 pass | revoked before prepare | app.py#child | no tree || 2 fail | revoked before prepare | app.py#standalone | record created" + cases}
			return out
		case 3:
			if !strings.Contains(req.Prompt, "remaining 2") || !strings.Contains(req.Prompt, "app.py#standalone") {
				t.Fatal("resume lost previous outcome")
			}
			current.Evidence = "remaining 1\nchild tree created"
			out := regressionVerdict("request_changes", current)
			out.Verdict.CheckedItems = []string{"recheck F02 unresolved\nrule 1 fail | revoked before prepare | app.py#child | tree created || 2 pass | revoked before prepare | app.py#standalone | no record" + cases}
			return out
		case 4:
			if !strings.Contains(req.Prompt, "already closed") {
				t.Fatal("missing scoped correction")
			}
			out := regressionVerdict("approve")
			out.Verdict.CheckedItems = []string{"recheck F02 resolved\nrule 1 pass | revoked before prepare | app.py#child | no tree || 2 pass | revoked before prepare | app.py#standalone | no record" + cases}
			return out
		default:
			t.Fatal("unexpected additional review")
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
	if len(history.Items) != 3 || calls != 4 || r.workerCalls != 3 {
		t.Fatalf("unexpected settled reviews %d, calls %d, workers %d", len(history.Items), calls, r.workerCalls)
	}
}

func TestRepairOutOfRangeBeforeVerification(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
	worker := r.onWorker
	checks, reviews := 0, 0
	r.onCheck = func(ports.ExecRequest) int { checks++; return 0 }
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		w := worker(req)
		if r.workerCalls == 2 {
			for _, item := range req.RepairItems {
				w.RepairChecks = append(w.RepairChecks, ports.WorkerRepairCheck{ItemID: item.ID, Verified: true, Path: "app.py", Lines: "L1-L999", Observation: fixtureObservation(item, "claim ")})
			}
		}
		if r.workerCalls == 3 && (checks != 1 || reviews != 1 || !strings.Contains(req.Prompt, "invalid evidence")) {
			t.Fatal("nonexistent lines reached verification")
		}
		return w
	}
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		reviews++
		if reviews == 1 {
			return regressionVerdict("request_changes", regressionFinding("F02"))
		}
		return regressionVerdict("approve")
	}
	r.run(t, "completed", "")
	if r.workerCalls != 3 || reviews != 2 || checks != 2 {
		t.Fatalf("workers %d, reviews %d, checks %d", r.workerCalls, reviews, checks)
	}
}

func TestReviewFreshCorrectionRetainsMixedDraft(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2, "session_mode": "fresh_only"}, nil)
	const secret = "synthetic-private-marker"
	r.engine.Redact = func(s string) string { return strings.ReplaceAll(s, secret, "[redacted]") }
	const row = "criterion fixture\nrule handle input\noriginal case fail | empty | app.py#handle | wrong result\nvariant case fail | absent | app.py#badge | stale"
	calls := 0
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls++
		if req.ResumeSessionID != nil || strings.Contains(req.Prompt, secret) {
			t.Fatal("session or secret leaked")
		}
		if req.Binding.Round == 2 {
			if calls != 4 || strings.Contains(req.Prompt, "Rejected draft") {
				t.Fatal("draft escaped the format retry")
			}
			return regressionVerdict("approve")
		}
		b, a := regressionFinding("B"), regressionFinding("A")
		a.Severity = "major"
		a.RequiredFix = "item absent | app.py#badge | clear the old badge" + fixtureCases
		out := regressionVerdict("request_changes", b, a)
		out.Verdict.CheckedItems = []string{row}
		if calls == 1 {
			out.Verdict.Summary = "draft marker " + secret
			out.Verdict.CheckedItems = []string{strings.NewReplacer("#handle", "#other", "#badge", "#extra").Replace(row)}
			return out
		}
		if !strings.Contains(req.Prompt, "draft marker [redacted]") || !strings.Contains(req.Prompt, "clear the old badge") || strings.Count(req.Prompt, "Rejected draft") != 1 {
			t.Fatal("lost or duplicated draft")
		}
		if calls == 2 {
			for _, s := range []string{"unmatched or duplicate failed case at empty | app.py#other", "unmatched or duplicate failed case at absent | app.py#extra", "missing case fail for B:1"} {
				if !strings.Contains(req.Prompt, s) {
					t.Fatalf("missing correction %q", s)
				}
			}
			return ports.ReviewResult{Code: "INVALID_PROTOCOL", Detail: "request_changes requires at least one blocker finding"}
		}
		return out
	}
	worker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if r.workerCalls == 2 && (len(req.RepairItems) != 3 || req.RepairItems[0].ID != "B:1" || strings.Contains(req.Prompt, "draft marker")) {
			t.Fatal("draft or advisory became a repair")
		}
		return worker(req)
	}
	r.run(t, "completed", "")
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if calls != 4 || r.workerCalls != 2 || len(history.Items) != 2 {
		t.Fatalf("calls=%d workers=%d reviews=%d", calls, r.workerCalls, len(history.Items))
	}
}
