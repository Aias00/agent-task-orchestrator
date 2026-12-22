package record

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

// ScanIngress reads the common row layout with database-specific time targets.
func ScanIngress(row interface{ Scan(...any) error }, a *ports.IngressAttempt, start, finish any) error {
	return row.Scan(&a.Cursor, &a.ID, &a.Transport, &a.Operation, &a.Principal, &a.Authority, &a.Repository, &a.TaskID,
		&a.RunID, &a.CommandID, &a.LogicalID, &a.Outcome, &a.Reason, &a.Duplicate, start, finish)
}
