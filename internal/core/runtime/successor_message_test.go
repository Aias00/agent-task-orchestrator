package runtime

import (
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"testing"
)

func TestSuccessorReviewMessageIncludesSelectedEvidence(t *testing.T) {
	evidence := ports.JSONDocument(`[{"Text":"reference","Digest":"fixture"}]`)
	base, err := reviewContextWithSuccessor(`{"frozen":"checks"}`, evidence)
	if err != nil {
		t.Fatal(err)
	}
	for _, detail := range []string{"", "invalid format"} {
		msg := reviewMessage(base, nil, nil, nil, detail, "")
		var v struct {
			Payload struct {
				Context struct {
					Frozen   string
					Selected []struct{ Text string } `json:"successor_evidence"`
				}
			}
		}
		if json.Unmarshal([]byte(msg), &v) != nil || v.Payload.Context.Frozen != "checks" || len(v.Payload.Context.Selected) != 1 || v.Payload.Context.Selected[0].Text != "reference" {
			t.Fatalf("lost review material on %q", detail)
		}
	}
	for _, bad := range []string{"null", "invalid", base} {
		if _, err := reviewContextWithSuccessor(bad, evidence); err == nil {
			t.Fatal("accepted invalid or already populated context")
		}
	}
}
