package github

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestEvidenceParity(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/parity/github_evidence.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cancellations []struct {
			Job         actionJob
			Annotations []annotation
			Expected    string
		}
		Reviews []struct {
			Name                       string
			States                     []string
			Expected                   string
			Blocked, Stale, Incomplete bool
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cancellations) < 4 || len(fixture.Reviews) < 8 {
		t.Fatal("missing parity cases")
	}
	for _, tc := range fixture.Cancellations {
		t.Run(fmt.Sprintf("%d_%s", tc.Job.ID, tc.Expected), func(t *testing.T) {
			execution, ref := execution(tc.Job, tc.Annotations)
			c := Check{Kind: "check_run", Status: "COMPLETED", Conclusion: "CANCELLED", Execution: execution, EvidenceRef: ref}
			if got := c.result(); got != tc.Expected {
				t.Fatalf("got %s want %s", got, tc.Expected)
			}
		})
	}
	for _, tc := range fixture.Reviews {
		t.Run(tc.Name, func(t *testing.T) {
			e := PREvidence{EvidenceSummary: EvidenceSummary{HeadSHA: "H", Complete: !tc.Incomplete}}
			for i, line := range tc.States {
				fields := strings.Fields(line)
				r := Review{ID: fmt.Sprint(i), AuthorID: fields[0], State: fields[1], CommitSHA: fields[2], SubmittedAt: fmt.Sprintf("2026-12-28T12:%02d:00Z", i)}
				e.Reviews = append([]Review{r}, e.Reviews...)
			}
			e.evaluate()
			if e.ReviewStatus != tc.Expected || e.ChangesRequested != tc.Blocked || e.Stale != tc.Stale {
				t.Fatalf("%+v", e)
			}
		})
	}
}

func TestChecksCurrentAndObserved(t *testing.T) {
	one, two := 1, 2
	failed := Check{Kind: "check_run", ID: "A", CommitSHA: "H", SourceID: "app", WorkflowID: "workflow", RunID: "run", LogicalKey: "job/1", Name: "test", Status: "COMPLETED", Conclusion: "FAILURE", Attempt: &one, CompletedAt: "2026-12-28T16:00:00Z"}
	other := failed
	other.ID = "B"
	other.Attempt = &two
	other.Conclusion = "SUCCESS"
	evaluate := func(a, b Check) PREvidence {
		e := PREvidence{EvidenceSummary: EvidenceSummary{Complete: true, HeadSHA: "H"}, Checks: []Check{b, a}}
		e.evaluate()
		return e
	}
	for _, state := range []string{"QUEUED", "IN_PROGRESS", "COMPLETED"} {
		now := other
		now.Status = state
		now.StartedAt = "2026-12-28T15:00:00Z"
		expected := "passed"
		if state != "COMPLETED" {
			now.Conclusion = ""
			expected = "running"
		}
		e := evaluate(failed, now)
		if !e.Complete || e.CheckStatus != expected || e.HistoryComplete || e.Checks[0].Latest == nil || !*e.Checks[0].Latest || *e.Checks[1].Latest {
			t.Fatalf("%+v", e)
		}
	}
	for _, change := range []func(*Check){
		func(c *Check) { c.SourceID = "app2" }, func(c *Check) { c.WorkflowID = "another" },
		func(c *Check) { c.RunID = "another" }, func(c *Check) { c.LogicalKey = "job/2" },
		func(c *Check) { c.LogicalKey = "" }, func(c *Check) { c.Attempt = nil },
		func(c *Check) { c.Attempt = &one }, func(c *Check) { c.CommitSHA = "other" },
	} {
		now := other
		change(&now)
		e := evaluate(failed, now)
		if e.CheckStatus == "passed" || e.Checks[1].Latest != nil && !*e.Checks[1].Latest {
			t.Fatalf("lost failure %+v", e)
		}
		if (now.Attempt == nil || now.Attempt == &one) && (e.Checks[1].Latest != nil || e.Complete) {
			t.Fatalf("unverified order %+v", e)
		}
	}
	for state, expected := range map[string]string{"SUCCESS": "passed", "ERROR": "failed", "FAILURE": "failed", "PENDING": "pending", "": "unknown"} {
		c := Check{Kind: "status_context", Status: state}
		if c.result() != expected || c.Attempt != nil {
			t.Fatal(c)
		}
	}
	for state, expected := range map[string]string{"TIMED_OUT": "failed", "NEUTRAL": "neutral", "SKIPPED": "skipped", "ACTION_REQUIRED": "action_required", "STALE": "stale", "": "unknown"} {
		c := Check{Kind: "check_run", Status: "COMPLETED", Conclusion: state}
		if c.result() != expected {
			t.Fatal(c)
		}
	}
}

func TestUnverifiableEvidence(t *testing.T) {
	r := Review{AuthorID: "a", ID: "r1", State: "APPROVED", SubmittedAt: "2026-12-28T01:00:00Z", CommitSHA: "H"}
	for _, change := range []func(*PREvidence){
		func(e *PREvidence) { e.Reviews[0].AuthorID = "" },
		func(e *PREvidence) { e.Reviews[0].SubmittedAt = "" },
		func(e *PREvidence) {
			r2 := r
			r2.ID = "r2"
			r2.State = "CHANGES_REQUESTED"
			e.Reviews = append(e.Reviews, r2)
		},
		func(e *PREvidence) { e.Checks[0].Status = "IN_PROGRESS" },
		func(e *PREvidence) { e.HeadSHA = "" },
		func(e *PREvidence) { e.Checks[0].SourceID = "" },
	} {
		e := PREvidence{EvidenceSummary: EvidenceSummary{Complete: true, HeadSHA: "H"}, Reviews: []Review{r},
			Checks: []Check{{Kind: "check_run", CommitSHA: "H", ID: "a", SourceID: "app", Status: "COMPLETED", Conclusion: "SUCCESS"}}}
		change(&e)
		e.evaluate()
		if e.Complete || e.ReviewStatus != "unknown_incomplete" || e.CheckStatus != "unknown_incomplete" || e.Reason == "" {
			t.Fatalf("%+v", e)
		}
	}
}
