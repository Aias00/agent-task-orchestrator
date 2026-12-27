package verification

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// VerifyHostCheckReceipt validates the original authority's receipt and all
// referenced objects before importing remotely produced evidence as input.
func VerifyHostCheckReceipt(ctx context.Context, h ports.HostCheckHandoff, read func(context.Context, ports.HostCheckObjectRef) ([]byte, error)) error {
	if h.Plan == nil || h.Receipt == nil || len(h.Leases) == 0 {
		return contract.Error(ports.ErrInvalidEvidence, nil)
	}
	r := h.Receipt
	lease := h.Leases[len(h.Leases)-1]
	if r.Executor != h.Plan.Execute.Executor || r.Executor != lease.Executor || r.Report.Lease != lease.Event.ID {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	doc, err := record.JSON(r.Report)
	if err != nil || record.Digest([]byte(doc)) != r.Digest {
		return contract.Error(ports.ErrInvalidEvidence, nil)
	}
	if err = task.ValidateHostCheckReport(r.Report, h, lease); err != nil {
		return err
	}
	var refs []ports.HostCheckObjectRef
	for _, command := range r.Report.Commands {
		refs = append(refs, command.Artifacts...)
		refs = append(refs, command.Logs...)
	}
	if r.Report.Equivalence != nil {
		for _, artifacts := range r.Report.Equivalence.Artifacts {
			refs = append(refs, artifacts...)
		}
	}
	seen := make(map[ports.HostCheckObjectRef]bool, len(refs))
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		if read == nil {
			return contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		data, err := read(ctx, ref)
		if err != nil {
			return err
		}
		if contract.SHA256(data) != ref.SHA256 {
			return contract.Error(ports.ErrInvalidEvidence, nil)
		}
		seen[ref] = true
	}
	return nil
}
