package record

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func BoundCapability(w ports.CapabilityWitness, node ports.NodeBinding) bool {
	b := w.Binding
	return node.Instance != "" && w.Node != nil && *w.Node == node && b.Task.Node != nil && *b.Task.Node == node &&
		b.Task.ID != "" && b.Task.Repository.Alias != "" && b.RunID != "" && b.Attempt > 0 && b.Owner != "" &&
		w.Ref.ID > 0 && w.Ref.TaskID == b.Task.ID && w.Ref.RunID != nil && *w.Ref.RunID == b.RunID &&
		w.Ref.SourceInstance != "" && w.Declaration.Name != "" && w.Declaration.Provider != "" &&
		w.Declaration.Role != "" && w.Declaration.Protocol != "" && w.Declaration.Supported &&
		!w.At.IsZero() && w.State == ports.ObservationWitnessed
}

// PublicCapabilities keeps only the bound event reference on cross-node
// records. The execution host retains paths and native session identifiers.
func PublicCapabilities(r ports.DoctorReport, node ports.NodeBinding) ports.DoctorReport {
	out := ports.DoctorReport{Declarations: slices.Clone(r.Declarations), Diagnostics: slices.Clone(r.Diagnostics)}
	builtins := contract.WorkerCapabilities()
	if len(r.WorkerCapabilities) > 0 && len(r.WorkerCapabilities) <= len(builtins) {
		for _, entry := range builtins {
			if slices.Contains(r.WorkerCapabilities, entry) {
				out.WorkerCapabilities = append(out.WorkerCapabilities, entry)
			}
		}
	}
	for i := range out.Diagnostics {
		out.Diagnostics[i].Path = nil
		out.Diagnostics[i].Detail = ""
		out.Diagnostics[i].MissingCodexComponent = ""
		if version := out.Diagnostics[i].Version; version != nil {
			out.Diagnostics[i].Version = nil
			if token := contract.ReportedWorkerVersion(version); token != "" {
				out.Diagnostics[i].Version = &token
			}
		}
	}
	out.WorkerDiagnostics = contract.PublicWorkerDiagnostics(r.WorkerDiagnostics)
	if r.WorktreeStorage != nil && r.WorktreeStorage.Source == ports.WorkerStorageSource {
		f := contract.PublicWorkerFact(*r.WorktreeStorage)
		out.WorktreeStorage = &f
	}
	if node == (ports.NodeBinding{}) && r.RepositoryAccess != nil {
		f := contract.PublicWorkerFact(*r.RepositoryAccess)
		out.RepositoryAccess = &f
	}
	for _, receipt := range r.WorkerReceipts[:min(len(r.WorkerReceipts), ports.WorkerReceiptLimit)] {
		receipt, ok := contract.PublicWorkerReceipt(receipt)
		if !ok {
			continue
		}
		if node == (ports.NodeBinding{}) {
			if receipt.Node != nil || receipt.Repository != "" {
				continue
			}
		} else {
			if receipt.Node == nil || *receipt.Node != node || node.Instance == "" || !contract.ValidAlias(string(receipt.Repository)) {
				continue
			}
			receipt.Node = &node
		}
		if receipt.Generation != nil {
			generation := *receipt.Generation
			receipt.Generation = &generation
		}
		out.WorkerReceipts = append(out.WorkerReceipts, receipt)
	}
	for _, w := range r.Witnesses {
		if !BoundCapability(w, node) {
			continue
		}
		w.Binding.Task.Repository.Root, w.Binding.Task.Repository.Key = "", ""
		w.Native = nil
		out.Witnesses = append(out.Witnesses, w)
	}
	return out
}
