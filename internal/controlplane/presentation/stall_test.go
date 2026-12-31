package presentation

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestStallPublicParityAndParticipants(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/parity/stall_diagnosis.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		ID     string
		Facts  task.StallFacts
		Expect struct {
			Category string
			Action   string `json:"recommended_action"`
		}
	}
	if err = json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.ID, func(t *testing.T) {
			output, err := StallView(ports.TaskBinding{ID: tc.Facts.Binding.Task}, task.StallObservation{Facts: tc.Facts}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var view struct {
				Diagnosis  task.StallDiagnosis `json:"stall_diagnosis"`
				Brief      json.RawMessage     `json:"takeover_brief"`
				Text       string              `json:"takeover_text"`
				Exportable bool                `json:"exportable"`
			}
			if err = json.Unmarshal(output.Document, &view); err != nil {
				t.Fatal(err)
			}
			if view.Diagnosis.Category != tc.Expect.Category || !tc.Facts.Historical && view.Diagnosis.RecommendedAction != tc.Expect.Action {
				t.Fatalf("domain parity %s %s, want %s %s", view.Diagnosis.Category, view.Diagnosis.RecommendedAction, tc.Expect.Category, tc.Expect.Action)
			}
			if bytes.Contains(output.Document, []byte("recusal_notice")) || bytes.Contains(output.Document, []byte("independent_review_required_if_reviewer_takes_over")) {
				t.Fatal("obsolete reviewer restriction in diagnosis or handoff")
			}
			if view.Exportable {
				var result bytes.Buffer
				if json.Compact(&result, []byte(view.Text)) != nil || !bytes.Equal(result.Bytes(), view.Brief) {
					t.Fatal("text differs from authorized brief")
				}
			} else if view.Text != "" || len(view.Brief) != 0 {
				t.Fatal("unbound export")
			}
		})
	}
}

func TestStallPublicRedaction(t *testing.T) {
	o := task.StallObservation{Goal: "run /private/fixture/omitted"}
	rev := ports.Revision(3)
	o.Facts.Binding = task.StallBinding{Task: "task", Revision: &rev, Run: "run"}
	o.Facts.State = "blocked"
	o.Facts.Question = &task.StallQuestion{ID: "request-1", Text: "omitted", Options: []string{"omitted"}, Ref: task.StallEvidenceRef{StallBinding: o.Facts.Binding}}
	o.Facts.Diagnostic = &ports.CheckDiagnostic{FailureIDs: []string{"omitted"}}
	o.Facts.Reviews = []task.StallReview{{Blockers: []task.StallBlocker{{File: "/private/omitted", Title: "password=omitted"}}}}
	o.Checks = []task.StallCheck{{Command: "sh -c omitted"}}
	view, err := StallView(ports.TaskBinding{ID: "task"}, o, nil)
	if err != nil || bytes.Contains(view.Document, []byte("omitted")) || bytes.Contains(view.Document, []byte("/private/")) {
		t.Fatalf("unsafe projection %v", err)
	}
	for _, gap := range []task.StallGap{
		{Scope: "binding", Reason: "producer_unconfirmed", Critical: true},
		{Scope: "binding", Reason: "active_dispatch_missing", Critical: true},
		{Scope: "checks", Reason: "criterion_receipt_missing", Criterion: "lint", Critical: true},
	} {
		o.Facts.Missing = []task.StallGap{gap}
		view, err = StallView(ports.TaskBinding{ID: "task"}, o, nil)
		if err != nil || bytes.Contains(view.Document, []byte("takeover_")) || !bytes.Contains(view.Document, []byte(`"exportable":false`)) ||
			!bytes.Contains(view.Document, []byte(gap.Reason)) || gap.Criterion != "" && !bytes.Contains(view.Document, []byte(`"criterion_id":"lint"`)) {
			t.Fatalf("bad projection for %s: %s", gap.Reason, view.Document)
		}
	}
	o.Facts.Missing = nil
	o.Facts.Binding.Revision = nil
	view, err = StallView(ports.TaskBinding{ID: "task"}, o, nil)
	if err != nil || bytes.Contains(view.Document, []byte("takeover_text")) || !bytes.Contains(view.Document, []byte(`"exportable":false`)) {
		t.Fatal("exported without revision")
	}
}
