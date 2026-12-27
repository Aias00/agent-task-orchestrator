package record_test

import (
	"bytes"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestStoredReviewerUsesHistoricalEffectiveMemberDigests(t *testing.T) {
	// The reference digests were produced by ato.joint_review.effective_member
	// and digest from an already normalized Python panel.
	const raw = `{"policy":"all","max_review_rounds":3,"checklist":["共同 <规则>"],
        "design_docs":[{"path":"docs/requirements.md","sha256":"9999999999999999999999999999999999999999999999999999999999999999"}],
        "members":[
            {"id":"a","agent":{"kind":"agy"},"allowed_kinds":["agy"],"session_mode":"fresh_only","checklist":["A"],"timeout_seconds":30},
            {"id":"b","agent":{"kind":"codex"},"allowed_kinds":["codex"],"session_mode":"fresh_only","checklist":[]}
        ]}`
	const panelSHA ports.SHA256 = "b94958c8a9edea6fe3d63c887b299d6dd2cacd55bafb68a1a1e1c65aba71ac4b"
	want := []ports.SHA256{"1332cef037bf6cb8f607fb7cb3550221600799d26128d544fd3e78bfebab311c", "d05190fff85a424dc9c67368f84076fda68a6a37b02edf668837ab4b4cec2878"}
	stored, err := record.Reviewer(contract.Codec{}, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := contract.ReadFrozenReviewer([]byte(raw), panelSHA)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Digest != panelSHA || !bytes.Equal(stored.Document, []byte(raw)) || len(stored.Members) != len(want) || len(frozen.Members) != len(want) {
		t.Fatalf("historical panel changed: %+v", stored)
	}
	for i, sha := range want {
		if stored.Members[i].ConfigSHA != sha || frozen.Members[i].ConfigSHA != sha {
			t.Fatalf("member %d storage=%s frozen=%s want=%s", i, stored.Members[i].ConfigSHA, frozen.Members[i].ConfigSHA, sha)
		}
	}
}
