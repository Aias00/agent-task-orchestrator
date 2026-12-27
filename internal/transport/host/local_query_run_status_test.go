package host

import (
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestLandingConflictStatusIncludesBoundedEvidence(t *testing.T) {
	receipt := &ports.LandingReceipt{Target: "refs/heads/main", Head: ports.GitOID("target-head"), Push: "not_sent", NonFastForward: true}
	got := landingConflictStatus(&ports.LandingConflict{
		Category: "text_merge_conflict", Paths: []string{"app.py"}, FrozenBase: "frozen-base", Candidate: "candidate",
		TargetRef: "refs/heads/main", TargetHead: "target-head", Receipt: receipt, Recovery: "landing_repair",
	})
	if got["category"] != "text_merge_conflict" || got["frozen_base"] != ports.GitOID("frozen-base") ||
		got["candidate"] != ports.GitOID("candidate") || got["target_ref"] != "refs/heads/main" ||
		got["target_head"] != ports.GitOID("target-head") || got["recovery"] != "landing_repair" {
		t.Fatalf("missing conflict evidence: %+v", got)
	}
	if len(got["paths"].([]string)) != 1 || got["paths"].([]string)[0] != "app.py" {
		t.Fatalf("missing conflict paths: %+v", got["paths"])
	}
	raw, err := json.Marshal(got["landing_receipt"])
	if err != nil || string(raw) != `{"target_ref":"refs/heads/main","target_commit":"target-head","push":"not_sent","non_fast_forward":true}` {
		t.Fatalf("unexpected landing receipt: %s (%v)", raw, err)
	}
}
