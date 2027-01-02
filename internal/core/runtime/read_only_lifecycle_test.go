package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
)

// Interpose on the real package builder and Git observations in the isolated
// executor fixture. The panel's third check compares against its first turn.
type lifecyclePackages struct {
	ports.ReviewPackages
	t        *testing.T
	target   int
	fault    string
	starts   int
	checks   int
	shutdown context.CancelFunc
}

func (p *lifecyclePackages) PrepareReview(ctx context.Context, pkg ports.ReviewPackage) (ports.ReviewRequest, ports.MutationWitness, error) {
	p.starts++
	if deadline, ok := ctx.Deadline(); ok {
		p.t.Errorf("review preparation inherited a query deadline %v", deadline)
	}
	req, before, err := p.ReviewPackages.PrepareReview(ctx, pkg)
	if p.fault == "no_baseline" {
		before.Before = ""
	}
	if p.fault == "shutdown_prepare" && p.starts == p.target {
		p.shutdown()
	}
	return req, before, err
}

func (p *lifecyclePackages) VerifyReadOnly(ctx context.Context, wt ports.Worktree, before ports.MutationWitness) (ports.MutationWitness, error) {
	p.checks++
	if deadline, ok := ctx.Deadline(); ok {
		p.t.Errorf("fingerprint %d inherited a query deadline %v", p.checks, deadline)
	}
	if p.checks != p.target {
		return p.ReviewPackages.VerifyReadOnly(ctx, wt, before)
	}
	switch p.fault {
	case "slow":
		slowReviewScan(p.t, ctx)
	case "shutdown_verify":
		p.shutdown()
		if !errors.Is(ctx.Err(), context.Canceled) {
			p.t.Fatal("verification missed executor shutdown")
		}
		return p.ReviewPackages.VerifyReadOnly(ctx, wt, before)
	case "changed":
		fingerprintMust(p.t, os.WriteFile(filepath.Join(wt.Path, "unexpected.txt"), []byte("mutation"), 0600))
	case "canceled", "deadline":
		var cancel context.CancelFunc
		if p.fault == "canceled" {
			ctx, cancel = context.WithCancel(ctx)
		} else {
			ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
		}
		cancel()
		w, err := p.ReviewPackages.VerifyReadOnly(ctx, wt, before)
		if !errors.Is(err, ctx.Err()) || w.State != ports.ObservationUnknown || w.After != nil {
			p.t.Fatalf("interrupted observation %+v, error %v, want %v", w, err, ctx.Err())
		}
		return w, err
	}
	w, err := p.ReviewPackages.VerifyReadOnly(ctx, wt, before)
	if err != nil {
		return w, err
	}
	switch p.fault {
	case "read_error":
		// Even a matching pair cannot authorize success alongside a read error.
		return w, errors.New("private fixture read failure")
	case "missing_before":
		w.Before = ""
	case "missing_after":
		w.After = nil
	case "wrong_baseline":
		w.Before = contract.SHA256([]byte("different baseline"))
	}
	return w, nil
}

func slowReviewScan(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-time.After(5100 * time.Millisecond):
	case <-ctx.Done():
		t.Fatalf("slow fingerprint interrupted: %v", ctx.Err())
	}
}

// Observe only products requested by the executor during review. The package
// builder and the check runner continue to use their own Git repository.
type lifecycleProducts struct {
	ports.Products
	ports.FullProductDiff
	f     *fingerprintFixture
	p     *lifecyclePackages
	scans int
}

func (s *lifecycleProducts) inReview() bool {
	run, err := s.f.store.Run(s.p.t.Context(), s.f.prep.RunID)
	fingerprintMust(s.p.t, err)
	var stage struct {
		ID string `json:"stage_id"`
	}
	fingerprintMust(s.p.t, json.Unmarshal(run.Stage, &stage))
	return stage.ID == "review"
}

func (s *lifecycleProducts) Snapshot(ctx context.Context, wt ports.Worktree) (ports.Product, error) {
	if !s.inReview() {
		return s.Products.Snapshot(ctx, wt)
	}
	s.scans++
	if s.scans != s.p.target {
		return s.Products.Snapshot(ctx, wt)
	}
	switch s.p.fault {
	case "slow_snapshot":
		slowReviewScan(s.p.t, ctx)
	case "shutdown_snapshot":
		s.p.shutdown()
		return ports.Product{}, ctx.Err()
	case "late_snapshot":
		// The final file read has already succeeded when the owner exits.
		product, err := s.Products.Snapshot(ctx, wt)
		fingerprintMust(s.p.t, err)
		s.p.shutdown()
		return product, nil
	}
	return s.Products.Snapshot(ctx, wt)
}

func (s *lifecycleProducts) Diff(ctx context.Context, wt ports.Worktree, patch bool) (ports.DiffView, error) {
	if s.p.fault == "shutdown_diff" && s.inReview() {
		s.p.shutdown()
		return ports.DiffView{}, ctx.Err()
	}
	return s.Products.Diff(ctx, wt, patch)
}

func newLifecycleFixture(t *testing.T, panel, cross bool, reviews *int) *fingerprintFixture {
	t.Helper()
	f := newFingerprintFixture(t, 1, "", fingerprintCheck(func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
		return processResult(0, ""), nil
	}), func(spec, _ map[string]any) {
		agent := map[string]string{"kind": "codex"}
		cfg := map[string]any{"agent": agent}
		if panel {
			other := agent
			if cross {
				other = map[string]string{"kind": "agy"}
			}
			cfg = map[string]any{"cross_review": cross, "members": []map[string]any{
				{"id": "first", "agent": agent}, {"id": "second", "agent": other},
			}}
		}
		spec["reviewer"] = cfg
	})
	reviewer := fingerprintReview(func() ports.ReviewResult {
		*reviews++
		return ports.ReviewResult{OK: true, Code: "OK", Verdict: &ports.ReviewVerdict{
			Verdict: "approve", Summary: "fixture",
			CheckedItems: []string{"criterion behavior\nrule behavior\noriginal case pass | empty | example.txt#change | passed\nvariant case pass | absent | example.txt | passed"},
			Assessments: &ports.ReviewAssessments{Requirements: ports.Assessment{Conclusion: "pass", Summary: "fixture"},
				CodeQuality: ports.Assessment{Conclusion: "pass", Summary: "fixture"}},
		}}
	})
	f.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderCodex: reviewer, ports.ProviderAGY: reviewer}
	return f
}

func TestReadOnlyVerificationLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, fault   string
		panel         bool
		target        int
		phase, reason string
		pending       bool
	}{
		{"single_slow", "slow", false, 1, "", "", false},
		{"panel_slow", "slow", true, 3, "", "", false},
		{"single_read_error", "read_error", false, 1, "review", "verification_error", true},
		{"member_deadline", "deadline", true, 2, "review", "verification_error", true},
		{"single_canceled", "canceled", false, 1, "review", "verification_error", true},
		{"panel_canceled", "canceled", true, 3, "panel", "verification_error", false},
		{"single_no_baseline", "no_baseline", false, 0, "", "", false},
		{"single_unbound", "missing_before", false, 1, "review", "missing_witness", true},
		{"member_no_witness", "missing_after", true, 1, "review", "missing_witness", true},
		{"panel_unbound", "wrong_baseline", true, 3, "panel", "baseline_mismatch", false},
		{"single_changed", "changed", false, 1, "review", "fingerprint_changed", true},
		{"member_changed", "changed", true, 2, "review", "fingerprint_changed", false},
		{"panel_changed", "changed", true, 3, "panel", "fingerprint_changed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviews := 0
			f := newLifecycleFixture(t, tc.panel, false, &reviews)
			p := &lifecyclePackages{ReviewPackages: f.executor.Packages, t: t, target: tc.target, fault: tc.fault}
			f.executor.Packages = p
			state, code := ports.TaskState("blocked"), ports.ErrorCode("MUTATION_VIOLATION")
			if tc.fault == "slow" {
				state, code = "completed", ""
			} else if tc.fault == "no_baseline" {
				code = ports.ErrInvalidEvidence
			}
			row := f.run(t, state, code)
			if p.checks != tc.target || reviews != min(tc.target, 2) || p.starts != max(1, reviews) {
				t.Fatalf("preparations=%d reviews=%d observations=%d", p.starts, reviews, p.checks)
			}
			run, err := f.store.Run(t.Context(), f.prep.RunID)
			fingerprintMust(t, err)
			if got := notice.RunFacts(&run, row.Summary.Blocker).ReadOnlyFailure; got != tc.reason {
				t.Fatalf("settled failure %q, want %q", got, tc.reason)
			}
			events, err := f.store.Events(t.Context(), f.prep.Task.ID, nil, 200)
			fingerprintMust(t, err)
			failures := 0
			for _, event := range events {
				if event.Kind != "reviewer_mutation" {
					continue
				}
				failures++
				var detail map[string]any
				fingerprintMust(t, json.Unmarshal(event.Detail, &detail))
				if detail["phase"] != tc.phase || detail["read_only_failure"] != tc.reason {
					t.Fatalf("wrong failure evidence: %s", event.Detail)
				}
			}
			if (tc.reason == "" && failures != 0) || (tc.reason != "" && failures != 1) {
				t.Fatalf("mutation events=%d for %q", failures, tc.reason)
			}
			if tc.panel {
				group, err := f.store.ReadReviewGroup(t.Context(), f.prep.Task.ID, nil)
				fingerprintMust(t, err)
				if group == nil || (group.Verdict != nil) != (code == "") || code != "" && group.State != "incomplete" {
					t.Fatalf("unexpected panel settlement: %+v", group)
				}
			}
			dispatch, _, err := f.store.PendingVerification(t.Context(), run.Binding)
			fingerprintMust(t, err)
			if (dispatch != nil) != tc.pending {
				t.Fatalf("pending dispatch=%v, want pending=%v", dispatch, tc.pending)
			}
			if tc.pending {
				prep := f.prep
				id, err := contract.NewID("run")
				fingerprintMust(t, err)
				prep.RunID, prep.Kind, prep.ExpectedRowRevision = ports.RunID(id), ports.RunRecheck, row.Revision
				_, err = f.store.PrepareRun(t.Context(), prep)
				var api *ports.APIError
				if !errors.As(err, &api) || api.Code != ports.ErrExecutionUnknown {
					t.Fatalf("unreconciled review allowed recheck: %v", err)
				}
			}
		})
	}

	for _, tc := range []struct {
		name, mode, fault string
		target, calls     int
		pending           bool
	}{
		{"single_pre_slow", "single", "slow_snapshot", 1, 1, false},
		{"member_pre_slow", "panel", "slow_snapshot", 2, 2, false},
		{"response_pre_slow", "cross", "slow_snapshot", 3, 4, false},
		{"single_shutdown", "single", "shutdown_verify", 1, 1, true},
		{"member_shutdown", "panel", "shutdown_verify", 2, 2, true},
		{"panel_shutdown", "panel", "shutdown_verify", 3, 2, false},
		{"pre_snapshot_shutdown", "panel", "shutdown_snapshot", 1, 0, false},
		{"diff_shutdown", "panel", "shutdown_diff", 1, 0, false},
		{"prepare_shutdown", "panel", "shutdown_prepare", 1, 0, false},
		{"final_snapshot_shutdown", "panel", "shutdown_snapshot", 3, 2, false},
		{"panel_late_snapshot", "panel", "late_snapshot", 3, 2, false},
		{"cross_late_snapshot", "cross", "late_snapshot", 5, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviews := 0
			f := newLifecycleFixture(t, tc.mode != "single", tc.mode == "cross", &reviews)
			owner, shutdown := context.WithCancel(t.Context())
			defer shutdown()
			p := &lifecyclePackages{ReviewPackages: f.executor.Packages, t: t, target: tc.target, fault: tc.fault, shutdown: shutdown}
			products := &lifecycleProducts{Products: f.executor.Products, FullProductDiff: f.executor.Products.(ports.FullProductDiff), f: f, p: p}
			f.executor.Products, f.executor.Packages = products, p
			fingerprintMust(t, f.executor.Execute(runtime.WithExecutorShutdownForTest(owner), f.prep))
			run, err := f.store.Run(t.Context(), f.prep.RunID)
			fingerprintMust(t, err)
			row, err := f.store.Task(t.Context(), f.prep.Task.ID)
			fingerprintMust(t, err)
			if reviews != tc.calls || run.State != ports.RunSettled {
				t.Fatalf("reviews=%d, want %d, run=%s, task=%s, blocker=%v", reviews, tc.calls, run.State, row.Summary.State, row.Summary.Blocker)
			}
			if tc.fault == "slow_snapshot" {
				if products.scans < tc.target || row.Summary.State != "completed" || run.Stop {
					t.Fatalf("slow scan %d: scans=%d state=%s stop=%v", tc.target, products.scans, row.Summary.State, run.Stop)
				}
				return
			}
			state, code := ports.TaskState("stopped"), ports.ErrStopped
			if tc.pending {
				state, code = "blocked", ports.ErrExecutionUnknown
			}
			if owner.Err() == nil || !run.Stop || row.Summary.State != state || row.Summary.Blocker == nil || *row.Summary.Blocker != code {
				t.Fatalf("owner=%v stop=%v state=%s blocker=%v, want %s/%s", owner.Err(), run.Stop, row.Summary.State, row.Summary.Blocker, state, code)
			}
			dispatch, _, err := f.store.PendingVerification(t.Context(), run.Binding)
			fingerprintMust(t, err)
			if (dispatch != nil) != tc.pending {
				t.Fatalf("dispatch=%v, want pending=%v", dispatch, tc.pending)
			}
			if tc.mode != "single" {
				group, err := f.store.ReadReviewGroup(t.Context(), f.prep.Task.ID, nil)
				fingerprintMust(t, err)
				if group == nil || group.State != "incomplete" || group.Verdict != nil {
					t.Fatalf("shutdown panel: %+v", group)
				}
			}
			events, err := f.store.Events(t.Context(), f.prep.Task.ID, nil, 200)
			fingerprintMust(t, err)
			for _, event := range events {
				if event.Kind == "review_result_recorded" {
					t.Fatal("review verdict persisted after shutdown")
				}
			}
		})
	}
}
