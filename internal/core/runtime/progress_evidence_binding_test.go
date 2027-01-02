package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestProgressEvidenceBinding(t *testing.T) {
	t.Run("late success cannot erase a new failure", testLateCheckSuccess)
	t.Run("lost snapshots separate check histories", testMissingCheckSnapshot)
	t.Run("terminal frames close calls before delayed starts", testCheckFrameOrder)
	t.Run("restored review at settlement", testReviewBaselineSettlement)

	t.Run("dispatch observations and check recovery", func(t *testing.T) {
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			f := &supervisorFixture{binding: ports.RunBinding{RunID: "current", Attempt: 2, Owner: "worker"}, product: "base"}
			r := execution{engine: &Executor{Rows: f, Products: f, Runs: f}, binding: f.binding, stage: "implement", started: time.Now()}
			req := ports.WorkerRequest{RuntimeDir: dir}
			join := r.supervise(t.Context(), &req, ports.AttemptBoundary{Snapshot: &ports.AttemptSnapshot{Product: "base"}})
			defer join()
			synctest.Wait()
			tick := func(progress bool) convergenceSample {
				t.Helper()
				time.Sleep(time.Minute)
				synctest.Wait()
				var doc struct {
					Run      ports.RunID       `json:"run_id"`
					Turn     ports.Attempt     `json:"turn"`
					Sample   convergenceSample `json:"convergence"`
					Progress *bool             `json:"progress_made"`
				}
				if json.Unmarshal(f.stage(), &doc) != nil || doc.Run != f.binding.RunID || doc.Turn != 2 ||
					doc.Progress == nil || *doc.Progress != progress || !doc.Sample.Observed.Equal(time.Now()) {
					t.Fatalf("progress=%v stage=%s", progress, f.stage())
				}
				return doc.Sample
			}
			check := func(call, phase string) {
				req.Hooks.WorkerCheck(call, "check", "started")
				req.Hooks.WorkerCheck(call, "check", phase)
			}
			tick(false)
			check("failure", "failed")
			tick(false)
			check("repair", "completed")
			fixed := tick(true)
			if fixed.Recovered == nil || !fixed.Recovered.Equal(fixed.Observed) || fixed.Changed != nil || fixed.Passed != 1 || fixed.Failed != 1 {
				t.Fatalf("missing check recovery: %+v", fixed)
			}
			for i := range 360 {
				check(fmt.Sprint(i), "completed")
			}
			replay := tick(false)
			if replay.Repeats != 360 || replay.Unchanged != 60 || replay.Recovered == nil || !replay.Recovered.Equal(*fixed.Recovered) {
				t.Fatalf("repeated checks renewed evidence: %+v", replay)
			}
			req.Hooks.WorkerCheck("long", "another", "started")
			if busy := tick(false); busy.Tests != 1 || busy.Action != "waiting_test" {
				t.Fatalf("live test lost: %+v", busy)
			}
			f.mu.Lock()
			f.product = "updated"
			f.mu.Unlock()
			changed := tick(true)
			if changed.Changed == nil || changed.Recovered != nil || changed.Repeats != 0 {
				t.Fatalf("candidate carried an earlier result: %+v", changed)
			}
			req.Hooks.WorkerCheck("long", "another", "failed")
			req.Hooks.WorkerCheck("later", "another", "started")
			req.Hooks.WorkerCheck("later", "another", "completed")
			if s := tick(false); s.Recovered != nil || s.Unchanged != 60 {
				t.Fatalf("call crossed a candidate boundary: %+v", s)
			}
			// Heartbeats preserve the same clock even when a tool emits
			// out-of-order or replayed terminal frames.
			req.Hooks.WorkerCheck("overlap", "flaky", "started")
			req.Hooks.WorkerCheck("late", "flaky", "started")
			req.Hooks.WorkerCheck("late", "flaky", "failed")
			req.Hooks.WorkerCheck("overlap", "flaky", "completed")
			req.Hooks.WorkerCheck("overlap", "flaky", "completed")
			for i := range 9 {
				s := tick(false)
				if s.Unchanged != 60*(i+2) || s.Recovered != nil || s.Changed == nil || !s.Changed.Equal(*changed.Changed) {
					t.Fatalf("heartbeat or late result renewed evidence: %+v", s)
				}
			}
		})
	})

	t.Run("precheck belongs to sampled candidate", func(t *testing.T) {
		start := time.Now().Add(-time.Minute)
		var m convergence
		m.observe(start, "old", false)
		m.observe(start.Add(time.Second), "current", false)
		m.sample.Preview = "running"
		if _, ok := m.finishPreview(previewResult{product: "old", state: "passed"}); ok {
			t.Fatal("late precheck attached to the new candidate")
		}
		done, ok := m.finishPreview(previewResult{product: "current", state: "passed"})
		if !ok || !done.advanced() || done.Prechecked == nil || done.Passed != 0 {
			t.Fatalf("precheck missing or counted twice: %+v", done)
		}
		next, _ := m.observe(done.Observed.Add(time.Minute), "current", false)
		if next.advanced() || next.Prechecked == nil || !next.Prechecked.Equal(done.Observed) {
			t.Fatalf("precheck replay: %+v", next)
		}
	})

	t.Run("out of order and observation gap", func(t *testing.T) {
		var m convergence
		start := time.Now()
		m.observe(start, "initial", false)
		first, _ := m.observe(start.Add(time.Minute), "candidate", false)
		if first.Changed == nil {
			t.Fatal("missed new candidate")
		}
		for _, at := range []time.Time{start, first.Observed} {
			got, transition := m.observe(at, "old", true)
			if transition || !got.Observed.Equal(first.Observed) || got.Tests != 0 {
				t.Fatalf("late sample replaced latest: %+v", got)
			}
		}
		m.check("a", "test", "started")
		m.check("a", "test", "failed")
		m.observe(start.Add(2*time.Minute), "", false)
		m.observe(start.Add(20*time.Minute), "candidate", false)
		m.check("b", "test", "started")
		m.check("b", "test", "completed")
		got, _ := m.observe(start.Add(21*time.Minute), "candidate", false)
		if got.advanced() || got.Recovered != nil || got.Unchanged != 60 || !got.Changed.Equal(*first.Changed) {
			t.Fatalf("gap or old candidate credited: %+v", got)
		}
	})

	t.Run("repair feedback remains advisory across resume", func(t *testing.T) {
		f := &supervisorFixture{binding: ports.RunBinding{RunID: "resumed", Attempt: 2}}
		r := execution{engine: &Executor{Runs: f}, binding: f.binding, stage: "implement", started: time.Now()}
		r.retry.MaxNoProgress = 2
		b := ports.Finding{Severity: "blocker", Title: "same", Evidence: "first"}
		r.retry.reviewFailure([]ports.Finding{b})
		r.retry.restoreRepairFailures(ports.ReviewContinuation{RepairFailures: 2, RepairSignature: "prior", RepairStreak: 1})
		if r.retry.Progress || r.retry.Streak != 1 || r.retry.ReviewDelta != nil {
			t.Fatalf("restoration credited as repair: %+v", r.retry.retryStage)
		}
		r.retry.passed("execution_failure")
		for i := 1; i <= 2; i++ {
			b.Evidence = fmt.Sprint(i)
			r.retry.reviewFailure([]ports.Finding{b})
			var m convergence
			m.observe(time.Now().Add(-time.Minute), "base", false)
			sample, _ := m.observe(time.Now(), "edited", false)
			r.saveConvergence(t.Context(), sample, false)
			var stage retryStage
			if json.Unmarshal(f.stage(), &stage) != nil || stage.ReviewDelta == nil || stage.ReviewDelta.EvidenceChanged != 1 ||
				stage.ReviewDelta.Repeated != 1 || stage.Streak != i || stage.Progress || r.retry.repeatedLimit() != (i == 2) {
				t.Fatalf("candidate edit overrode the repeated finding: %s", f.stage())
			}
		}
	})
}

func testLateCheckSuccess(t *testing.T) {
	var m convergence
	start := time.Now()
	m.observe(start, "A", false)
	m.check("old", "K", "started")
	changed, _ := m.observe(start.Add(time.Minute), "B", false)
	if changed.Tests != 1 || !changed.advanced() {
		t.Fatalf("lost live call or edit: %+v", changed)
	}
	m.check("failure", "K", "started")
	m.check("failure", "K", "failed")
	m.check("old", "K", "completed")
	idle, _ := m.observe(start.Add(2*time.Minute), "B", false)
	if idle.Tests != 0 || idle.advanced() || idle.Repeats != 0 || m.guidance() != "" {
		t.Fatalf("old completion affected B: %+v", idle)
	}
	m.check("repair", "K", "started")
	m.check("repair", "K", "completed")
	done, _ := m.observe(start.Add(3*time.Minute), "B", false)
	if done.Recovered == nil || !done.Recovered.Equal(done.Observed) || done.Repeats != 0 || m.guidance() != "" {
		t.Fatalf("lost B recovery: %+v", done)
	}
	heartbeat, _ := m.observe(start.Add(4*time.Minute), "B", false)
	if heartbeat.advanced() || heartbeat.Recovered == nil || !heartbeat.Recovered.Equal(done.Observed) || heartbeat.Unchanged != 60 {
		t.Fatalf("heartbeat replayed recovery: %+v", heartbeat)
	}
}

func testMissingCheckSnapshot(t *testing.T) {
	for _, scenario := range []string{"both ends in gap", "failure in gap", "success across gap", "start in gap"} {
		t.Run(scenario, func(t *testing.T) {
			var m convergence
			start := time.Now()
			m.observe(start, "A", false)
			if scenario == "success across gap" {
				m.check("late", "K", "started")
			}
			m.observe(start.Add(time.Minute), "", false)
			if scenario == "start in gap" {
				m.check("late", "K", "started")
			}
			if scenario == "both ends in gap" || scenario == "failure in gap" {
				m.check("unbound", "K", "started")
				m.check("unbound", "K", "failed")
			}
			if scenario == "both ends in gap" {
				m.check("unbound-retry", "K", "started")
				m.check("unbound-retry", "K", "completed")
			}
			base, _ := m.observe(start.Add(5*time.Minute), "A", false)
			if base.advanced() || base.Recovered != nil || base.Unchanged != 0 {
				t.Fatalf("gap produced progress on resume: %+v", base)
			}
			if scenario == "success across gap" || scenario == "start in gap" {
				m.check("late", "K", "completed")
			}
			m.check("current", "K", "started")
			m.check("current", "K", "completed")
			first, _ := m.observe(start.Add(6*time.Minute), "A", false)
			if first.advanced() || first.Recovered != nil || first.Repeats != 0 || m.guidance() != "" {
				t.Fatalf("first current check reused unbound evidence: %+v", first)
			}
			m.check("failure", "next", "started")
			m.check("failure", "next", "failed")
			m.check("retry", "next", "started")
			m.check("retry", "next", "completed")
			fixed, _ := m.observe(start.Add(7*time.Minute), "A", false)
			if fixed.Recovered == nil || !fixed.advanced() || !fixed.Recovered.Equal(fixed.Observed) {
				t.Fatalf("lost a complete post-gap repair: %+v", fixed)
			}
		})
	}
}

func testCheckFrameOrder(t *testing.T) {
	for _, phase := range []string{"completed", "failed"} {
		t.Run(phase, func(t *testing.T) {
			var m convergence
			start := time.Now()
			m.observe(start, "source", false)
			m.check("finished", "K", phase)
			m.check("finished", "K", "started")
			m.check("other", "K", "started")
			busy, _ := m.observe(start.Add(10*time.Minute), "source", false)
			if busy.Action != "waiting_test" || busy.Tests != 1 || m.guidance() != "" {
				t.Errorf("wrong set of live calls: %+v", busy)
			}
			m.check("other", "K", "completed")
			for i, action := range []string{"report_requested", "handoff_requested", "takeover_requested"} {
				s, _ := m.observe(start.Add(time.Duration(i+1)*10*time.Minute+time.Second), "source", false)
				if s.Tests != 0 || s.Action != action || s.Recovered != nil || s.Repeats != 0 || m.guidance() == "" {
					t.Fatalf("late start suppressed %s: %+v", action, s)
				}
			}
		})
	}
}

type reviewBaselineFixture struct {
	ports.LocalRunTx
	ports.LocalControlTx
	ports.Worktrees
	ports.TaskMaterialTx
	ports.ProofReader
	outcome ports.RunOutcome
	finding ports.Finding
}

func (f *reviewBaselineFixture) Verify(_ context.Context, wt ports.Worktree) (ports.Worktree, error) {
	return wt, nil
}

func (f *reviewBaselineFixture) FreezeInputs(context.Context, ports.RunBinding) (ports.InputSnapshot, error) {
	return ports.InputSnapshot{}, nil
}

func (f *reviewBaselineFixture) ReworkReview(context.Context, ports.TaskID, ports.RunID, ports.ProductID, ports.SHA256, int64) (ports.ReviewRepair, error) {
	return ports.ReviewRepair{Findings: []ports.Finding{f.finding}}, nil
}

func (f *reviewBaselineFixture) SaveProgress(context.Context, ports.RunProgress) error { return nil }

func (f *reviewBaselineFixture) SettleRun(_ context.Context, out ports.RunOutcome) (ports.RunRecord, error) {
	f.outcome = out
	return ports.RunRecord{}, nil
}

func (f *reviewBaselineFixture) OpenQuestion(_ context.Context, q ports.Question, _ *ports.Notification) (ports.Question, error) {
	q.ID = "clarify"
	return q, nil
}

func testReviewBaselineSettlement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		grant  int
		state  ports.TaskState
		reason ports.ErrorCode
	}{
		{"limit", 0, "blocked", "REVIEW_CHANGES_REQUESTED"},
		{"worker blocked", 2, "blocked", "WORKER_BLOCKED"},
		{"worker needs input", 2, "waiting_input", "NEEDS_INPUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &reviewBaselineFixture{finding: ports.Finding{Severity: "blocker", Title: "previous finding"}}
			r := execution{engine: &Executor{Rows: publicationRows{}, Runs: f, Control: f, Worktrees: f,
				Material: f, Proof: f, Redact: func(s string) string { return s }},
				task:               ports.TaskRecord{Reviewer: &ports.ReviewerConfig{MaxRounds: 4, AutoReworkLimit: 1}},
				binding:            ports.RunBinding{RunID: "resumed", Task: ports.TaskBinding{ID: "task", Kind: ports.StandaloneTask}},
				reviewContinuation: &ports.ReviewContinuation{RunID: "previous", ProductID: "prior", Used: 1},
				prep:               ports.RunPreparation{Kind: ports.RunResume}, reviewBudget: tc.grant, stage: "implement", started: time.Now()}
			var err error
			if tc.grant == 0 {
				err = r.drive(t.Context())
			} else {
				if err := r.prepareExecution(t.Context()); err != nil {
					t.Fatal(err)
				}
				r.retry.reviewFailure([]ports.Finding{f.finding})
				r.binding.Attempt = 1
				if err := r.progress(t.Context(), "implement"); err != nil {
					t.Fatal(err)
				}
				if tc.state == "blocked" {
					err = r.block(t.Context(), tc.reason, "Missing an input")
				} else {
					err = r.question(t.Context(), ports.WorkerResult{Status: ports.WorkerNeedsInput, Summary: "Which input?"})
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			out := f.outcome
			var stage struct {
				Progress *bool `json:"progress_made"`
				retryStage
			}
			if json.Unmarshal(out.Stage, &stage) != nil || stage.Progress == nil || *stage.Progress ||
				out.State != tc.state || out.Reason == nil || *out.Reason != tc.reason || stage.ReviewReworks != 1 ||
				stage.MaxReviewRounds != 1+tc.grant || stage.Streak != 0 || stage.ExecutionFailures != 0 {
				t.Fatalf("state=%s reason=%v stage=%s", out.State, out.Reason, out.Stage)
			}
			if tc.grant == 0 && (out.Run.Attempt != 0 || out.ReviewQuestion == "") {
				t.Fatalf("missing review decision or unexpected dispatch: %+v", out)
			}
		})
	}
}
