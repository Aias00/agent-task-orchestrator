package contract

import (
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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

func PublicWorkerVersionReceipt(r ports.WorkerVersionReceipt, secrets []string) (ports.WorkerVersionReceipt, error) {
	bad := Error(ports.ErrInvalidEvidence, nil)
	if !ManagedWorker(r.Provider) || !ExactWorkerVersion(r.Target) || r.At.IsZero() {
		return ports.WorkerVersionReceipt{}, bad
	}
	switch r.Result {
	case "preview", "rejected", "failed", "upgraded", "already_current", "pending":
	default:
		return ports.WorkerVersionReceipt{}, bad
	}
	switch r.Stage {
	case "", "explicit_pin", "source_unconfigured", "source_invalid", "version_unavailable", "remote_disabled",
		"fetch", "digest", "unpack", "staging", "probe", "interrupted", "commit", "rollback_record",
		"candidate_protocol", "candidate_version", "candidate_sandbox", "candidate_probe", "candidate_login_required",
		"candidate_keychain_locked", "candidate_quota_limited",
		"post_switch_protocol", "post_switch_version", "post_switch_sandbox", "post_switch_probe", "post_switch_cancelled",
		"post_switch_login_required", "post_switch_keychain_locked", "post_switch_quota_limited":
	default:
		return ports.WorkerVersionReceipt{}, bad
	}
	if r.Rollback != "" && r.Rollback != "verified" && r.Rollback != "failed" {
		return ports.WorkerVersionReceipt{}, bad
	}
	r.Before, r.After = WorkerVersion(r.Before), WorkerVersion(r.After)
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(r.Target, secret) {
			return ports.WorkerVersionReceipt{}, bad
		}
		if strings.Contains(r.Before, secret) {
			r.Before = ""
		}
		if strings.Contains(r.After, secret) {
			r.After = ""
		}
	}
	return r, nil
}
