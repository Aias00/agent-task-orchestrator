package runtime

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const reviewFeedbackLimit = 24 << 10

// Both worker protocols send the checklist as a required section. Keep the
// ledger intact and compact only the redundant copy in oversize feedback.
func checklistFeedback(blockers []ports.Finding, items []ports.RepairItem) (string, error) {
	tooLarge := invalid("REVIEW_FEEDBACK_TOO_LARGE")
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
		return "", tooLarge
	}
	return header + string(body), nil
}
