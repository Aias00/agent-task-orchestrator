package runtime

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewFeedbackExactChecklist(t *testing.T) {
	f := ports.Finding{ID: "R1", Severity: "blocker", Evidence: "must survive", RequiredFix: "item " + strings.Repeat("路径", 4200) + "\noriginal one\nvariant two"}
	findings := []ports.Finding{f}
	var r execution
	if err := r.setReviewRepair("product", findings, []string{"frozen"}, 1); err != nil {
		t.Fatal(err)
	}
	items := r.priorReview.items
	if !strings.Contains(r.priorReview.feedback, f.Evidence) || len(r.priorReview.feedback) > 24*1024 || !strings.Contains(r.priorReview.plan, "frozen") ||
		len(items) != 3 || "item "+items[0].Requirement+"\noriginal "+items[1].Requirement+"\nvariant "+items[2].Requirement != f.RequiredFix {
		t.Fatal("lost evidence, requirements or cases")
	}
	bad := slices.Clone(items)
	bad[1].Requirement = "different"
	for _, probe := range [][]ports.RepairItem{nil, items[:2], bad, append(slices.Clone(items), items[0])} {
		if _, err := reviewFeedback(findings, probe); codeOf(err, "") != "REVIEW_FEEDBACK_TOO_LARGE" {
			t.Fatal("accepted lossy checklist")
		}
	}
	if contract.ExactRepairChecklist(append(findings, f), append(slices.Clone(items), items...)) {
		t.Fatal("ambiguous ID")
	}
	for _, text := range []string{"legacy prose", "item trailing space \noriginal one\nvariant two"} {
		other := f
		other.RequiredFix = text
		if contract.ExactRepairChecklist([]ports.Finding{other}, contract.RepairItems([]ports.Finding{other})) {
			t.Fatal("normalized legacy text")
		}
	}
	f.Evidence = strings.Repeat("e", 24*1024)
	if _, err := reviewFeedback([]ports.Finding{f}, items); codeOf(err, "") != "REVIEW_FEEDBACK_TOO_LARGE" {
		t.Fatal("dropped evidence to fit")
	}
}

func TestReviewCopyPreservesPrompt(t *testing.T) {
	for _, structured := range []bool{false, true} {
		prompt := "frozen evidence"
		if structured {
			prompt = reviewMessage(`{"frozen":"evidence"}`, nil, nil, nil, "error", `{"draft":true}`)
		}
		got, ok := withReviewCopy(prompt, structured)
		if !ok || !strings.Contains(got, "$TMPDIR/"+ports.ReviewPromptFile) {
			t.Fatal("missing copy locator")
		}
		if structured {
			var env struct{ Payload map[string]json.RawMessage }
			if err := json.Unmarshal([]byte(got), &env); err != nil {
				t.Fatal(err)
			}
			delete(env.Payload, "attachment")
			got, _ = contract.AgentMessage("review.request", env.Payload)
		} else {
			_, got, _ = strings.Cut(got, "\n")
		}
		if got != prompt {
			t.Fatal("changed request")
		}
		full := strings.Repeat("x", promptLimit-100)
		if structured {
			full, _ = contract.AgentMessage("review.request", map[string]string{"context": full})
		}
		if got, ok := withReviewCopy(full, structured); ok || got != full {
			t.Fatal("displaced evidence at cap")
		}
	}
}
