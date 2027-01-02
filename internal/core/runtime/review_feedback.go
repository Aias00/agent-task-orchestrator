package runtime

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const reviewFeedbackLimit = 24 << 10

// Both worker protocols send the checklist as a required section. Keep the
// ledger intact and compact only the redundant copy in oversize feedback.
func checklistFeedback(blockers []ports.Finding, items []ports.RepairItem) (string, error) {
	tooLarge := reviewCapacity("REVIEW_FEEDBACK_TOO_LARGE", "Repair feedback exceeds 24576 bytes and the checklist cannot reproduce the frozen required_fix exactly. Check item lines and both scenario labels before retrying.")
	if !contract.ExactRepairChecklist(blockers, items) {
		return "", tooLarge
	}
	raw, err := document(contract.ReviewFindingsFields(blockers))
	if err != nil {
		return "", err
	}
	var rows []map[string]json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || len(rows) != len(blockers) {
		return "", tooLarge
	}
	for i, row := range rows {
		var id, fix string
		if json.Unmarshal(row["id"], &id) != nil || id != blockers[i].ID ||
			json.Unmarshal(row["required_fix"], &fix) != nil || fix != blockers[i].RequiredFix {
			return "", tooLarge
		}
		delete(row, "required_fix")
	}
	body, err := document(rows)
	if err != nil {
		return "", err
	}
	const header = "Reviewer requested changes. Each blocker's required_fix is in the repair checklist. ID:n is item n, ID:original and ID:variant are the frozen cases. Verify every entry.\n"
	if len(header)+len(body) > reviewFeedbackLimit {
		return "", reviewCapacity("REVIEW_FEEDBACK_TOO_LARGE", fmt.Sprintf("Repair feedback needs %d bytes after exact checklist deduplication (limit %d). Shorten repeated descriptions in titles and evidence while retaining all blockers and references.", len(header)+len(body), reviewFeedbackLimit))
	}
	return header + string(body), nil
}

// Keep the stage's existing settlement code and surface an actionable, bounded
// next step through the same path as a review protocol diagnostic.
func reviewCapacity(code ports.ErrorCode, detail string) error {
	return &reviewFormatError{cause: invalid(code), detail: detail}
}

// Both protocols persist a four-line check per finding. V2 expands the item
// references and frozen names back into that same string. Measure the shortest
// successful replay, using one character per observation, never invented facts
// for dispatch. This is a character limit, unlike the inline byte budgets.
func checkRecheckResults(blockers []ports.Finding, structured bool) error {
	const checkChars = 8192
	const maxRows = 128
	if len(blockers) > maxRows {
		return reviewCapacity("REVIEW_PROMPT_TOO_LARGE", fmt.Sprintf("Recheck needs %d checked_items (limit %d). Group related paths by root cause and preserve each obligation.", len(blockers), maxRows))
	}
	for _, f := range blockers {
		items := contract.RepairItems([]ports.Finding{f})
		n := len(items)
		a, b := "x", "x"
		if n >= 3 && items[n-2].ID == f.ID+":original" && items[n-1].ID == f.ID+":variant" {
			a, b = items[n-2].Requirement+" | x", items[n-1].Requirement+" | x"
			items = items[:n-2]
		}
		if structured && len(items) > maxRows {
			return reviewCapacity("REVIEW_PROMPT_TOO_LARGE", fmt.Sprintf("V2 recheck %s requires %d numbered results (limit %d per finding). Separate independent root causes and preserve all item IDs.", f.ID, len(items), maxRows))
		}
		rows := make([]string, len(items))
		for i, row := range contract.RepairAssignments(items) {
			target := "legacy"
			if row["target"] != nil {
				// The compatibility projection uses the exact encoded cells.
				text := items[i].Requirement
				target = text[:strings.LastIndex(text, " | ")]
			}
			rows[i] = fmt.Sprintf("%d pass | %s | x", i+1, target)
		}
		check := fmt.Sprintf("recheck %s resolved\nrule %s\noriginal %s\nvariant %s", f.ID, strings.Join(rows, " || "), a, b)
		if size := utf8.RuneCountInString(check); size > checkChars {
			return reviewCapacity("REVIEW_PROMPT_TOO_LARGE", fmt.Sprintf("Recheck %s needs at least %d characters in one checked_items entry (limit %d) for %d numbered results and both cases. Use shorter conditions and operation labels on a new first review. Preserve every path and both case names.", f.ID, size, checkChars, len(items)))
		}
	}
	return nil
}
