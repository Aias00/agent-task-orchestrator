package integrationtests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func handoffStatus(t *testing.T, f *localFixture) map[string]any {
	t.Helper()
	reply := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(taskOne), "", ""))
	requireReply(t, reply, "")
	status := decode[map[string]any](t, reply.Data)
	h, _ := status["foreground_handoff"].(map[string]any)
	return h
}

func TestForegroundHandoffEvidence(t *testing.T) {
	for _, scenario := range []string{"unchanged", "candidate", "input", "check"} {
		t.Run(scenario, func(t *testing.T) {
			r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil, func(worker map[string]any) {
				// Preserve the frozen declaration order, including when it differs from lexical order.
				worker["acceptance"] = []map[string]any{
					{"id": "second", "kind": "command", "description": "second check", "checks": [][]string{{"second-check"}}},
					{"id": "first", "kind": "command", "description": "first check", "checks": [][]string{{"first-check"}}},
				}
			})
			reviews, checks := 0, 0
			r.onCheck = func(ports.ExecRequest) int { checks++; return 0 }
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				reviews++
				if reviews <= 3 {
					return ports.ReviewResult{Code: "INVALID_PROTOCOL", Detail: "fixture format failure"}
				}
				if req.Binding.Run.RunID == runOne || checks != 4 {
					t.Fatal("missing new independent verification")
				}
				return regressionVerdict("approve")
			}
			row := r.run(t, "blocked", "INVALID_PROTOCOL")
			if checks != 2 || reviews != 3 || row.Product == nil {
				t.Fatal("missing blocked candidate")
			}
			switch scenario {
			case "candidate":
				must(t, os.WriteFile(filepath.Join(r.prep.Worktree.Path, "new.txt"), []byte("changed"), 0600))
			case "input":
				requireReply(t, panelsCLI(t, r, "input-add", string(taskOne), "--request-id", "handoff-input", "--text", "new guidance"), "")
			case "check":
				fixtureSQL(t, r.localFixture, "UPDATE checks SET product_id=? WHERE task_id=? AND run_id=?", "product-"+strings.Repeat("a", 64), taskOne, runOne)
			}
			h := handoffStatus(t, r.localFixture)
			if h["source_run"] != string(runOne) || h["candidate_product_id"] != string(row.Product.ID) {
				t.Fatalf("missing candidate: %v", h)
			}
			switch scenario {
			case "input", "check":
				if h["implementation_reuse"] != "unavailable" || h["host_check_receipts"] != nil {
					t.Fatalf("misbound evidence: %v", h)
				}
			default:
				receipts, _ := h["host_check_receipts"].([]any)
				if len(receipts) != 2 || h["implementation_reuse"] != "revalidate_on_resume" || h["requires_new_checks_and_review"] != true {
					t.Fatalf("missing handoff evidence: %v", h)
				}
			}
			retryPrepareKind(t, r, ports.RunResume)
			r.run(t, "completed", "")
			workers := 2
			if scenario == "unchanged" {
				workers = 1
			}
			if reviews != 4 || r.workerCalls != workers || checks != 4 {
				t.Fatalf("reviews=%d workers=%d checks=%d", reviews, r.workerCalls, checks)
			}
			events, err := r.store.Events(r.ctx, taskOne, nil, 200)
			must(t, err)
			reused := false
			for _, e := range events {
				if e.Kind == "review_implementation_reused" {
					detail := decode[map[string]any](t, e.Detail)
					if e.Ref.RunID == nil || *e.Ref.RunID != r.prep.RunID || detail["source_run"] != string(runOne) || detail["product_id"] != string(row.Product.ID) {
						t.Fatal("wrong reuse evidence")
					}
					reused = true
				}
			}
			if reused != (scenario == "unchanged") {
				t.Fatalf("unexpected reuse=%v", reused)
			}
			if handoffStatus(t, r.localFixture) != nil {
				t.Fatal("stale handoff after approval")
			}
		})
	}
	t.Run("requested_changes", func(t *testing.T) {
		r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 1}, nil)
		r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
			return regressionVerdict("request_changes", regressionFinding("R1"))
		}
		r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
		h := handoffStatus(t, r.localFixture)
		ref, _ := h["unresolved_review"].(map[string]any)
		id, ok := ref["review_id"].(float64)
		if !ok || ref["section"] != string(ports.ReviewFindings) || h["implementation_reuse"] != "unavailable" {
			t.Fatalf("missing current findings: %v", h)
		}
		page, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{ReviewID: pointer(int64(id)), Section: pointer(ports.ReviewFindings)})
		must(t, err)
		if len(page.Items) != 1 || !strings.Contains(string(page.Items[0]), "R1") {
			t.Fatal("current findings reference does not resolve")
		}
	})
	t.Run("unknown", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil)
		r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
			return ports.WorkerResult{Status: ports.WorkerFailed, Metadata: ports.JSONDocument(`{"failure":{"source":"fixture","code":"STREAM_LOST","category":"network","phase":"submitted","execution":"unknown","side_effects":"occurred"}}`)}
		}
		row := r.run(t, "blocked", ports.ErrExecutionUnknown)
		h := handoffStatus(t, r.localFixture)
		if h["reconciliation_required"] != true || h["reason"] != "execution_unknown" || h["implementation_reuse"] != "unavailable" {
			t.Fatalf("unknown handoff: %v", h)
		}
		_, err := r.store.PrepareRun(r.ctx, ports.RunPreparation{Task: row.Summary.Task, RunID: runTwo, Kind: ports.RunResume, ExpectedRowRevision: row.Revision, Frozen: row.Spec, Worktree: row.Worktree})
		requireCode(t, err, ports.ErrExecutionUnknown)
		if r.workerCalls != 1 {
			t.Fatal("unknown stream replayed")
		}
	})
	t.Run("stop", func(t *testing.T) {
		f := newLocal(t)
		f.seed(t, taskOne, runOne, f.repo)
		binding := f.claim(t, taskOne, runOne)
		fixtureSQL(t, f, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
   VALUES(?,?,'worker_dispatch_open','{"attempt":1}',1)`, taskOne, runOne)
		stop := ports.StopRequest{TaskID: taskOne, ExpectedRun: &binding.RunID}
		_, err := f.store.RequestStop(f.ctx, stop)
		must(t, err)
		must(t, f.store.SettleStop(f.ctx, stop, ports.ProcessExited))
		h := handoffStatus(t, f)
		if h["reconciliation_required"] != true || h["reason"] != "stop_with_unsettled_dispatch" || h["implementation_reuse"] != "unavailable" {
			t.Fatalf("stop handoff: %v", h)
		}
		pending, err := f.store.RecoveryEvidence(f.ctx, taskOne, runOne)
		must(t, err)
		token := decode[struct {
			Token ports.SHA256 `json:"recovery_token"`
		}](t, pending).Token
		_, err = f.store.RecordRecovery(f.ctx, ports.RecoveryResolution{Run: binding, Actor: "fixture", Token: token, Evidence: ports.SHA256(strings.Repeat("a", 64))})
		must(t, err)
		if handoffStatus(t, f) != nil {
			t.Fatal("stale handoff after reconciliation")
		}
	})
}
