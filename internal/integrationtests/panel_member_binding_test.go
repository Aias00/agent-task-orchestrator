package integrationtests

import (
	"context"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"slices"
	"strings"
	"testing"
)

func regressionGroup(cross bool) map[string]any {
	a := "codex"
	if cross {
		a = "agy"
	}
	return map[string]any{"cross_review": cross, "checklist": []string{"shared review obligation"}, "members": []map[string]any{
		{"id": "first", "agent": map[string]any{"kind": a}, "checklist": []string{"first private obligation"}},
		{"id": "second", "agent": map[string]any{"kind": "codex"}, "checklist": []string{"second private obligation"}},
	}}
}

func TestReviewExecutorPanelBlockCollectsOtherMember(t *testing.T) {
	r := newReviewRegression(t, regressionGroup(false), nil)
	var calls []string
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls = append(calls, *req.Binding.MemberID)
		id := *req.Binding.MemberID
		other := "second"
		if id == "second" {
			other = "first"
		}
		if strings.Count(req.Prompt, "shared review obligation") != 1 || strings.Count(req.Prompt, id+" private obligation") != 1 || strings.Contains(req.Prompt, other+" private obligation") {
			t.Fatalf("incorrect shared/member checklist for %s", id)
		}
		if len(calls) == 1 {
			return regressionVerdict("blocked")
		}
		return regressionVerdict("request_changes", regressionFinding("F"))
	}
	r.run(t, "blocked", "REVIEW_BLOCKED")
	group, err := r.store.ReadReviewGroup(r.ctx, taskOne, nil)
	must(t, err)
	if !slices.Equal(calls, []string{"first", "second"}) || r.workerCalls != 1 || group.State != "completed" || group.Verdict.Verdict != "blocked" {
		t.Fatalf("calls=%v workers=%d panel=%+v", calls, r.workerCalls, group)
	}
}

func TestReviewExecutorRequireResumeSkipsResponseWithoutSession(t *testing.T) {
	cfg := regressionGroup(true)
	cfg["members"].([]map[string]any)[0]["session_mode"] = "require_resume"
	r := newReviewRegression(t, cfg, nil)
	var phases []ports.ReviewPhase
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		phases = append(phases, req.Binding.Phase)
		return regressionVerdict("approve")
	}
	r.run(t, "blocked", "SESSION_MISMATCH")
	if !slices.Equal(phases, []ports.ReviewPhase{ports.ReviewInitial, ports.ReviewInitial}) {
		t.Fatalf("response launched without session: %v", phases)
	}
}

func TestReviewExecutorCrossPanelBindsAllFourTurns(t *testing.T) {
	r := newReviewRegression(t, regressionGroup(true), nil)
	type turn struct {
		member string
		phase  ports.ReviewPhase
	}
	var turns []turn
	bindings := make(map[string]ports.SHA256)
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		id := *req.Binding.MemberID
		turns = append(turns, turn{id, req.Binding.Phase})
		if req.Binding.Phase == ports.ReviewInitial {
			bindings[id] = req.Binding.ConfigSHA
		} else if bindings[id] != req.Binding.ConfigSHA {
			t.Fatalf("response digest differs from initial for %s", id)
		}
		return regressionVerdict("approve")
	}
	row := r.run(t, "completed", "")
	want := []turn{{"first", ports.ReviewInitial}, {"second", ports.ReviewInitial}, {"first", ports.ReviewResponse}, {"second", ports.ReviewResponse}}
	group, err := r.store.ReadReviewGroup(r.ctx, taskOne, nil)
	must(t, err)
	if !slices.Equal(turns, want) || bindings["first"] == bindings["second"] || group == nil || group.State != "completed" || group.Verdict == nil || group.Verdict.Verdict != "approve" {
		t.Fatalf("turns=%v bindings=%v group=%+v", turns, bindings, group)
	}
	for _, member := range row.Reviewer.Members {
		if member.ConfigSHA != bindings[member.ID] {
			t.Fatalf("persisted config differs from receipt for %s", member.ID)
		}
	}
}

type stalePanelMemberDigest struct{ ports.VerificationTx }

func (v stalePanelMemberDigest) BeginReviewGroup(ctx context.Context, input ports.ReviewGroup) (ports.ReviewGroup, error) {
	group, err := v.VerificationTx.BeginReviewGroup(ctx, input)
	if err == nil && len(group.Members) > 0 {
		group.Members[0].Binding.ConfigSHA = input.Binding.ConfigSHA
	}
	return group, err
}

func TestReviewExecutorRejectsPanelDigestInPlaceOfMemberDigest(t *testing.T) {
	r := newReviewRegression(t, regressionGroup(false), nil)
	*fixtureExecutorFields(r.engine).Verify = stalePanelMemberDigest{r.store}
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		t.Fatal("unbound member reached reviewer")
		return ports.ReviewResult{}
	}
	r.run(t, "blocked", ports.ErrBindingChanged)
	group, err := r.store.ReadReviewGroup(r.ctx, taskOne, nil)
	must(t, err)
	if group == nil || group.State != "incomplete" || group.Verdict != nil {
		t.Fatalf("unbound review group published a verdict: %+v", group)
	}
}
