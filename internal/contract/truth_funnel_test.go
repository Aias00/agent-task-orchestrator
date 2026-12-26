package contract_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestTruthFunnelShortCircuitsAndNonHomologousEvidenceCheck(t *testing.T) {
	// Fast tier failure short-circuits standard and deep tiers.
	funnel := contract.EvaluateTruthFunnel([]ports.TieredAcceptanceCheck{
		{ID: "deep-e2e", Tier: ports.AcceptanceTierDeep, Passed: true},
		{ID: "fast-compile", Tier: ports.AcceptanceTierFast, Passed: false},
		{ID: "std-unit", Tier: ports.AcceptanceTierStandard, Passed: true},
	})
	if funnel.Passed || !funnel.ShortCircuited || funnel.StoppedAtTier != ports.AcceptanceTierFast {
		t.Fatalf("expected short-circuit at fast tier, got %+v", funnel)
	}
	if !slices.Equal(funnel.SkippedCheckIDs, []string{"std-unit", "deep-e2e"}) {
		t.Fatalf("skipped = %v, want [std-unit deep-e2e]", funnel.SkippedCheckIDs)
	}

	// Homogeneous agreement (same model family + same source) fails high-risk independence check.
	homog := contract.CheckEvidenceIndependence([]ports.EvidenceProvenance{
		{ReceiptID: "r1", ModelFamily: "gpt", DataSource: "diff_review", Passed: true},
		{ReceiptID: "r2", ModelFamily: "gpt", DataSource: "diff_review", Passed: true},
	}, true)
	if homog.Independent {
		t.Fatalf("homogeneous consensus must not satisfy high-risk independence: %+v", homog)
	}

	// Cross-family + distinct data source passes independence check.
	indep := contract.CheckEvidenceIndependence([]ports.EvidenceProvenance{
		{ReceiptID: "r1", ModelFamily: "gpt", DataSource: "diff_review", Passed: true},
		{ReceiptID: "r2", ModelFamily: "host_deterministic", DataSource: "canary_metrics", Passed: true},
	}, true)
	if !indep.Independent {
		t.Fatalf("expected non-homologous evidence to pass, got %+v", indep)
	}

	// Read-only external oracle bound to immutable digest passes; mutating oracle is forbidden.
	oracle := ports.ExternalOracleResult{
		OracleID:       "oracle-canary-1",
		Kind:           "canary_metrics",
		ReadOnly:       true,
		Passed:         true,
		MetricSummary:  "p99 latency 42ms (<50ms), error rate 0.01%",
		EvidenceDigest: ports.SHA256(strings.Repeat("a", 64)),
		ObservedAt:     time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC),
	}
	if err := contract.ValidateExternalOracleResult(oracle); err != nil {
		t.Fatalf("valid read-only oracle rejected: %v", err)
	}
	oracle.ReadOnly = false
	if err := contract.ValidateExternalOracleResult(oracle); err == nil {
		t.Fatal("expected non-read-only oracle to be forbidden")
	}
}
