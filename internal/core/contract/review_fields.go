package contract

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

func ReviewFindingsFields(rows []ports.Finding) []any {
	findings := make([]any, 0, len(rows))
	for _, f := range rows {
		if len(f.Document) > 0 {
			findings = append(findings, f.Document)
			continue
		}
		findings = append(findings, map[string]string{"id": f.ID, "severity": f.Severity, "category": f.Category, "file": f.File,
			"lines": f.Lines, "title": f.Title, "evidence": f.Evidence, "required_fix": f.RequiredFix})
	}
	return findings
}

func ReviewVerdictFields(v *ports.ReviewVerdict) map[string]any {
	if v == nil {
		return nil
	}
	verdict := map[string]any{"verdict": v.Verdict, "summary": v.Summary, "findings": ReviewFindingsFields(v.Findings),
		"checked_items": append([]string{}, v.CheckedItems...), "residual_risks": append([]string{}, v.Risks...)}
	if v.Assessments != nil {
		a := v.Assessments
		verdict["assessments"] = map[string]any{"requirements": map[string]string{"conclusion": a.Requirements.Conclusion, "summary": a.Requirements.Summary},
			"code_quality": map[string]string{"conclusion": a.CodeQuality.Conclusion, "summary": a.CodeQuality.Summary}, "missing_evidence": append([]string{}, a.MissingEvidence...)}
	}
	return verdict
}
