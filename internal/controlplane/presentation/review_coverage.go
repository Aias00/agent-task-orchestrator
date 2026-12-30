package presentation

import (
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Interpret only the current page of already redacted checked items. These
// statements belong to the reviewer and never confer acceptance or close a finding.
type reportedCheck struct {
	MemberID string `json:"member_id,omitempty"`
	contract.ReviewCheck
	Cases []reportedCase `json:"cases,omitempty"`
}

type reportedCase struct {
	Kind      string `json:"kind"`
	Outcome   string `json:"outcome"`
	Condition string `json:"condition"`
	Path      string `json:"path"`
	Evidence  string `json:"evidence"`
}

// The optional case notation is presentation only. Never show a partial
// matrix if a row is ambiguous. The original four lines remain available.
func reportedCases(check contract.ReviewCheck) []reportedCase {
	if check.CriterionID == "" || !strings.HasPrefix(check.Original, "case ") || strings.Contains(check.Original, " || ") {
		return nil
	}
	var cases []reportedCase
	kind := "original"
	for _, line := range append([]string{check.Original}, strings.Split(check.Variant, " || ")...) {
		text, ok := strings.CutPrefix(strings.TrimSpace(line), "case ")
		fields := strings.Split(text, " | ")
		if !ok || len(fields) != 4 {
			return nil
		}
		for i := range fields {
			fields[i] = strings.TrimSpace(fields[i])
			if fields[i] == "" {
				return nil
			}
		}
		switch fields[0] {
		case "pass", "fail", "unverified", "not_applicable":
			cases = append(cases, reportedCase{Kind: kind, Outcome: fields[0], Condition: fields[1], Path: fields[2], Evidence: fields[3]})
		default:
			return nil
		}
		kind = "variant"
	}
	return cases
}

func reportedCoverage(page ports.ReviewPage, req ports.ReviewsRequest) []reportedCheck {
	if page.Section != ports.ReviewCheckedItems && page.Section != "revised_checked_items" {
		return nil
	}
	var checks []reportedCheck
	for _, raw := range page.Items {
		var row struct {
			MemberID string `json:"member_id"`
			Text     string `json:"text"`
		}
		if req.GroupID != nil && req.MemberID == nil {
			if json.Unmarshal(raw, &row) != nil || row.MemberID == "" {
				continue
			}
		} else if json.Unmarshal(raw, &row.Text) != nil {
			continue
		} else if req.MemberID != nil {
			row.MemberID = *req.MemberID
		}
		if check, ok := contract.ParseReviewCheck(row.Text); ok {
			checks = append(checks, reportedCheck{MemberID: row.MemberID, ReviewCheck: check, Cases: reportedCases(check)})
		}
	}
	return checks
}
