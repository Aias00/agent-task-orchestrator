package contract

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func ManagedWorker(kind ports.ProviderKind) bool {
	switch kind {
	case ports.ProviderCodex, ports.ProviderClaude, ports.ProviderCursor, ports.ProviderPi:
		return true
	default:
		return false
	}
}

func ExactWorkerVersion(v string) bool { return v != "" && WorkerVersion(v) == v }

func ValidateWorkerVersionRequest(op ports.Operation, q ports.WorkerVersionRequest) error {
	valid := false
	switch op {
	case ports.OpWorkerVersionPreview:
		valid = ManagedWorker(q.Provider) && ExactWorkerVersion(q.Version) && !q.Confirm && q.Key == ""
	case ports.OpWorkerVersionUpgrade:
		valid = ManagedWorker(q.Provider) && ExactWorkerVersion(q.Version) && q.Confirm && ValidRequestKey(string(q.Key))
	case ports.OpWorkerVersionStatus:
		valid = q.Provider == "" && q.Version == "" && !q.Confirm && ValidRequestKey(string(q.Key))
	}
	if !valid {
		return Error(ports.ErrUsage, nil)
	}
	return nil
}

// WorkerInventory projects only bounded diagnostics and reports the freshness
// at read time without mutating a cached heartbeat.
func WorkerInventory(node ports.NodeBinding, current bool, rows []ports.WorkerDiagnostic, now time.Time) ports.WorkerVersionInventory {
	out := ports.WorkerVersionInventory{Node: node, Current: current, Workers: PublicWorkerDiagnostics(rows)}
	for i := range out.Workers {
		row := &out.Workers[i]
		fact := WorkerFactAt(row.Installation, now)
		if row.VersionProbe == "" && row.MeasuredVersion == "" {
			row.VersionProbe = "not_checked"
		}
		switch {
		case fact.ObservedAt == nil:
			row.Freshness = "unmeasured"
		case !current || fact.State == ports.WorkerExpired:
			row.Freshness = "stale"
		default:
			row.Freshness = "current"
		}
	}
	if len(out.Workers) == 0 {
		out.Workers = []ports.WorkerDiagnostic{}
	}
	return out
}

func PublicWorkerVersionReceipt(r ports.WorkerVersionReceipt) (ports.WorkerVersionReceipt, error) {
	bad := Error(ports.ErrInvalidEvidence, nil)
	if !ManagedWorker(r.Provider) || !ExactWorkerVersion(r.Target) || r.At.IsZero() {
		return ports.WorkerVersionReceipt{}, bad
	}
	switch r.Result {
	case "preview", "rejected", "failed", "upgraded", "already_current", "pending":
	default:
		return ports.WorkerVersionReceipt{}, bad
	}
	r.Stage = diagnosticCode(r.Stage)
	if r.Rollback != "" && r.Rollback != "verified" && r.Rollback != "failed" {
		return ports.WorkerVersionReceipt{}, bad
	}
	r.Before, r.After = WorkerVersion(r.Before), WorkerVersion(r.After)
	return r, nil
}
