package task

import (
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// HostCheckInputRequest produces the same input content at the task authority
// and at its execution node. The ordinary input key deduplicates both writes.
func HostCheckInputRequest(id ports.TaskID, h ports.HostCheckHandoff) ports.InputAddRequest {
	var passed, failed, skipped int
	for _, result := range h.Receipt.Report.Commands {
		switch result.Result {
		case ports.HostCheckPassed:
			passed++
		case ports.HostCheckFailed:
			failed++
		case ports.HostCheckSkipped:
			skipped++
		}
	}
	key := ports.RequestKey(fmt.Sprintf("host-check:%s:%d", id, h.Open.ID))
	msg := fmt.Sprintf("Host check receipt %d for handoff %d and original run %s attempt %d. Commands passed %d, failed %d, skipped %d. Verify receipt SHA256 %s and its candidate applicability before continuing.",
		h.Receipt.Event.ID, h.Open.ID, *h.Open.RunID, h.Plan.Attempt, passed, failed, skipped, h.Receipt.Digest)
	return ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: msg, HostCheckRevision: &h.Plan.InputRevision,
		SourceRef: &ports.SourceRef{Version: 1, System: "ato", Project: string(id), Scope: "host_check",
			Locator: fmt.Sprint(h.Receipt.Event.ID), Checksum: string(h.Receipt.Digest), Witness: string(h.Receipt.Executor.Node.Instance),
			Applicability: string(h.PlanSHA), ExcerptSHA256: contract.SHA256([]byte(msg))}}
}
