package contract

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

func ValidInputAmendment(request ports.InputAddRequest) bool {
	if request.Withdraws != "" {
		return ValidID(request.Withdraws, "input") && request.Supersedes == "" &&
			request.Text == "" && len(request.Materials) == 0 && request.SourceRef == nil
	}
	return request.Supersedes == "" || ValidID(request.Supersedes, "input")
}

func ValidateInputTarget(records []ports.InputRecord, withdraws, supersedes string) (ports.Revision, error) {
	target := withdraws
	if target == "" {
		target = supersedes
	}
	if target == "" {
		return 0, nil
	}
	for _, row := range ports.ActiveInputs(records) {
		if row.ID == target {
			return row.Revision, nil
		}
	}
	return 0, Error(ports.ErrStaleRequest, nil)
}

// AcceptanceInputReference reserves this scope for task-owned acceptance material.
func AcceptanceInputReference(ref *ports.SourceRef) bool {
	return ref != nil && ref.System == "ato" && ref.Scope == "acceptance"
}

func ValidRepairInputSource(ref *ports.RepairInputSource) bool {
	return ref == nil || ValidID(string(ref.Task), "task") &&
		(ref.Run == "" || ValidID(string(ref.Run), "run")) &&
		(ref.Product == "" || ValidProduct(ref.Product)) &&
		(ref.Generation == nil || *ref.Generation >= 0)
}
