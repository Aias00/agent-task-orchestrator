package gateway

import (
	"bytes"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type workerBlockerPolicy interface {
	RejectWorkerBlockerDetails(ports.JSONDocument) bool
}

// Recheck the receipts after all reads, including the detail surface's Inbox
// and the issue task view's final authorization. The projected document can
// contain copies of a receipt in multiple rows or in an exact timeline event.
func (g *Gateway) protectPublicWorkerBlockers(op ports.Operation, result *envelope.Result) {
	switch op {
	case ports.OpTaskSurface, ports.OpStatus, ports.OpTrace, ports.OpEvidence, catalog.IssueTaskRead:
	default:
		return
	}
	if !result.OK || !mayContainWorkerBlockerKey(result.Data) {
		return
	}
	policy, _ := g.Backend.coreQueries().(workerBlockerPolicy)
	decoder := json.NewDecoder(bytes.NewReader(result.Data))
	decoder.UseNumber()
	var doc any
	if decoder.Decode(&doc) != nil {
		*result = envelope.Fail(ports.ErrInternal, "", nil)
		return
	}
	stripRejectedWorkerBlockers(doc, policy)
	// Serialize the inspected tree so pre-encoded documents cannot retain a
	// shadowed copy of a receipt under a duplicate JSON key.
	result.Data, _ = json.Marshal(doc)
}

func mayContainWorkerBlockerKey(data []byte) bool {
	if bytes.Contains(data, []byte(`"worker_blocker"`)) {
		return true
	}
	for i := 0; ; {
		n := bytes.Index(data[i:], []byte(`\u`))
		if n < 0 {
			return false
		}
		pos := i + n + 2
		if pos+4 > len(data) {
			return true
		}
		switch string(bytes.ToLower(data[pos : pos+4])) {
		// Only \uXXXX escapes that can spell characters in "worker_blocker"
		// (w,o,r,k,e,_,b,l,c) require full JSON unmarshal inspection.
		case "0077", "006f", "0072", "006b", "0065", "005f", "0062", "006c", "0063":
			return true
		default:
			i = pos + 4
		}
	}
}

func stripRejectedWorkerBlockers(doc any, policy workerBlockerPolicy) {
	switch fields := doc.(type) {
	case map[string]any:
		if receipt, ok := fields["worker_blocker"]; ok && !allowsPublicWorkerBlocker(receipt, policy) {
			delete(fields, "worker_blocker")
		}
		for _, value := range fields {
			stripRejectedWorkerBlockers(value, policy)
		}
	case []any:
		for _, value := range fields {
			stripRejectedWorkerBlockers(value, policy)
		}
	}
}

func allowsPublicWorkerBlocker(value any, policy workerBlockerPolicy) bool {
	receipt, ok := value.(map[string]any)
	if policy == nil || !ok || len(receipt) != 4 || receipt["source"] != "worker" {
		return false
	}
	if _, ok := receipt["run_id"].(string); !ok {
		return false
	}
	if _, ok := receipt["event_id"].(json.Number); !ok {
		return false
	}
	raw, err := json.Marshal(receipt["details"])
	if err != nil {
		return false
	}
	_, err = contract.DecodeWorkerBlocker(raw)
	return err == nil && !policy.RejectWorkerBlockerDetails(raw)
}
