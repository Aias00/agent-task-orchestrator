package contract_test

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestGovernanceConstitutionBlocksRedLineRelaxationAndAuditsOperationalUpdates(t *testing.T) {
	now := time.Date(2026, 4, 2, 14, 0, 0, 0, time.UTC)

	// Attempting to relax or bypass any constitutional red line must fail closed AND produce an audit entry.
	for _, key := range []ports.GovernancePolicyKey{
		ports.RedLineCredentialsIsolation,
		ports.RedLineNoUnapprovedExternalWrite,
		ports.RedLineCheckFilesIntegrity,
		ports.RedLineNoIrreversibleDelete,
		ports.RedLineHardCostCeiling,
	} {
		entry, err := contract.EvaluateGovernanceChange(ports.GovernanceChangeRequest{
			Actor:       "delegated-ops",
			Key:         key,
			Action:      "relax",
			OldValue:    "strict",
			NewValue:    "disabled",
			Reason:      "trying to speed up rollout",
			RequestedAt: now,
		})
		if err == nil {
			t.Fatalf("constitutional red line %s was unexpectedly relaxed!", key)
		}
		if entry.Allowed || entry.Layer != ports.GovernanceConstitutional || entry.Digest == "" {
			t.Fatalf("rejected red line %s must emit immutable audit entry: %+v", key, entry)
		}
	}

	// Tightening a constitutional hard cost ceiling is permitted and audited.
	tight, err := contract.EvaluateGovernanceChange(ports.GovernanceChangeRequest{
		Actor:       "owner-alice",
		Key:         ports.RedLineHardCostCeiling,
		Action:      "tighten",
		OldValue:    "500 USD/day",
		NewValue:    "200 USD/day",
		Reason:      "lower hard daily cap",
		RequestedAt: now,
	})
	if err != nil || !tight.Allowed || tight.Layer != ports.GovernanceConstitutional {
		t.Fatalf("tightening constitutional cap should succeed with audit: %+v, err=%v", tight, err)
	}

	// Delegable operational policy updates succeed and emit deterministic audit records.
	op, err := contract.EvaluateGovernanceChange(ports.GovernanceChangeRequest{
		Actor:       "delegated-ops",
		Key:         ports.OpPolicyReviewRounds,
		Action:      "update",
		OldValue:    "2",
		NewValue:    "3",
		Reason:      "temporarily allow 3 review rounds on auth migration",
		RequestedAt: now,
	})
	if err != nil || !op.Allowed || op.Layer != ports.GovernanceOperational || op.Digest == "" {
		t.Fatalf("delegable operational policy update failed: %+v, err=%v", op, err)
	}
}
