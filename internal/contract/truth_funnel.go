package contract

import (
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

var acceptanceTierOrder = []ports.AcceptanceTier{
	ports.AcceptanceTierFast,
	ports.AcceptanceTierStandard,
	ports.AcceptanceTierDeep,
}

// EvaluateTruthFunnel evaluates checks strictly in fast -> standard -> deep
// order, short-circuiting as soon as a cheaper tier fails so expensive deep
// checks are skipped and the root failure surfaces immediately.
func EvaluateTruthFunnel(checks []ports.TieredAcceptanceCheck) ports.TruthFunnelResult {
	byTier := map[ports.AcceptanceTier][]ports.TieredAcceptanceCheck{}
	for _, c := range checks {
		tier := c.Tier
		if tier == "" {
			tier = ports.AcceptanceTierStandard
		}
		byTier[tier] = append(byTier[tier], c)
	}

	res := ports.TruthFunnelResult{Passed: true}
	stopped := false
	for _, tier := range acceptanceTierOrder {
		list := byTier[tier]
		if len(list) == 0 {
			continue
		}
		if stopped {
			for _, c := range list {
				res.SkippedCheckIDs = append(res.SkippedCheckIDs, c.ID)
			}
			continue
		}
		tierFailed := false
		for _, c := range list {
			res.EvaluatedCheckIDs = append(res.EvaluatedCheckIDs, c.ID)
			if !c.Passed {
				tierFailed = true
				res.Passed = false
				res.FailedCheckIDs = append(res.FailedCheckIDs, c.ID)
			}
		}
		if tierFailed {
			stopped = true
			res.StoppedAtTier = tier
		}
	}
	res.ShortCircuited = stopped && len(res.SkippedCheckIDs) > 0
	return res
}

// CheckEvidenceIndependence verifies that high-risk acceptance does not rely on
// homogeneous agreement (same model family or same single data source).
func CheckEvidenceIndependence(records []ports.EvidenceProvenance, requireNonHomologous bool) ports.EvidenceIndependenceReport {
	report := ports.EvidenceIndependenceReport{
		RequireNonHomologous: requireNonHomologous,
		Independent:          true,
	}
	families := map[string]bool{}
	sources := map[string]bool{}
	for _, r := range records {
		if !r.Passed {
			continue
		}
		if f := strings.ToLower(strings.TrimSpace(r.ModelFamily)); f != "" {
			families[f] = true
		}
		if s := strings.ToLower(strings.TrimSpace(r.DataSource)); s != "" {
			sources[s] = true
		}
	}
	for f := range families {
		report.DistinctModelFamilies = append(report.DistinctModelFamilies, f)
	}
	for s := range sources {
		report.DistinctDataSources = append(report.DistinctDataSources, s)
	}
	slices.Sort(report.DistinctModelFamilies)
	slices.Sort(report.DistinctDataSources)

	if requireNonHomologous {
		if len(report.DistinctModelFamilies) < 2 {
			report.Independent = false
			report.FailureReason = "high-risk acceptance requires passing verification from at least two distinct model/verifier families"
			return report
		}
		if len(report.DistinctDataSources) < 2 {
			report.Independent = false
			report.FailureReason = "high-risk acceptance requires passing evidence from at least two independent data sources"
			return report
		}
	}
	return report
}

// ValidateExternalOracleResult ensures an external reality oracle is strictly
// read-only and bound to a valid immutable evidence digest and timestamp.
func ValidateExternalOracleResult(res ports.ExternalOracleResult) error {
	if !res.ReadOnly {
		return Error(ports.ErrForbidden, nil)
	}
	if strings.TrimSpace(res.OracleID) == "" || strings.TrimSpace(res.MetricSummary) == "" || res.ObservedAt.IsZero() {
		return Error(ports.ErrUsage, nil)
	}
	switch res.Kind {
	case "canary_metrics", "benchmark", "blind_eval":
	default:
		return Error(ports.ErrUsage, nil)
	}
	if !ValidSHA(res.EvidenceDigest) {
		return Error(ports.ErrUsage, nil)
	}
	return nil
}
