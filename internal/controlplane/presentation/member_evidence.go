package presentation

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// MemberEvidence builds the historical status/manifest and spec envelopes from
// a single authorized parent checkpoint. Bundle transport and host bindings
// are private execution inputs.
func (p *Projector) MemberEvidence(parent *ports.ParentSnapshot, child ports.ChildSnapshot, section ports.EvidenceSection) (ports.EvidenceView, error) {
	view := ports.EvidenceView{Target: child.Task, Section: section}
	var doc map[string]any
	if section == ports.EvidenceSpec {
		frozen := parent.Definition.Spec
		for _, candidate := range parent.Definition.Children {
			if candidate.Name == child.Task.ChildName {
				frozen = candidate.Spec
				break
			}
		}
		return p.SpecEvidence(child.Task, frozen, parent.Definition.Digest)
	} else {
		view.Section = ports.EvidenceManifest
		doc, _ = childSnapshot(p, parent, child, false)
		doc["manifest"] = nil
		if receipt := record.RegisteredProductReceipt(*parent, child); receipt != nil {
			doc["registered_receipt"] = map[string]any{
				"receipt_id": receipt.ID, "at": receipt.At, "task_id": receipt.ChildID,
				"run_id": receipt.RunID, "generation": receipt.Generation, "product_id": receipt.ProductID,
			}
		}
		if child.Manifest != nil {
			manifest := child.Manifest
			type dependency struct {
				Node       string           `json:"node"`
				Task       ports.TaskID     `json:"task_id"`
				Run        ports.RunID      `json:"run_id"`
				Product    ports.ProductID  `json:"product_id"`
				Generation ports.Generation `json:"generation"`
				Commit     ports.GitOID     `json:"commit"`
				Tree       ports.GitOID     `json:"tree"`
			}
			deps := make([]dependency, 0, len(manifest.Dependencies))
			for _, item := range manifest.Dependencies {
				deps = append(deps, dependency{item.ChildName, item.TaskID, item.RunID, item.ProductID, item.Generation, item.Commit, item.Tree})
			}
			doc["manifest"] = map[string]any{
				"parent_spec_sha256": parent.Definition.Digest, "base_commit": manifest.Base,
				"initial_base": parent.Definition.Spec.Base, "input_tree": manifest.InputTree,
				"dependencies": deps, "resolution": manifest.Resolution,
			}
			doc["input_sha256"] = manifest.Digest
		}
	}
	raw, err := json.Marshal(doc)
	view.Document = raw
	return view, err
}

// SpecEvidence exposes the submitted authorization and criteria without the
// execution host's private repository and sandbox bindings.
func (p *Projector) SpecEvidence(task ports.TaskBinding, frozen ports.FrozenSpec, digest ports.SHA256) (ports.EvidenceView, error) {
	fields := publicObject(frozen.Document)
	spec := selectEvidenceFields(fields, "schema_version", "base_ref", "guardrails")
	spec["repo"] = task.Repository.Alias
	worker := publicObject(fields["worker_contract"])
	publicWorker := selectEvidenceFields(worker, "objective", "scope", "authorization", "acceptance", "validation_scope", "quota_recovery")
	publicWorker["agent"] = selectEvidenceFields(publicObject(worker["agent"]), "kind", "model", "transport")
	publicWorker["sandbox"] = selectEvidenceFields(publicObject(worker["sandbox"]), "mode")
	publicWorker["permissions"] = selectEvidenceFields(publicObject(worker["permissions"]), "network_access")
	spec["worker_contract"] = publicWorker
	spec["reviewer"] = nil
	if reviewer := publicObject(fields["reviewer"]); reviewer != nil {
		public := selectEvidenceFields(reviewer, "session_mode", "max_rounds", "cross_review", "assessment_required")
		public["agent"] = selectEvidenceFields(publicObject(reviewer["agent"]), "kind", "model", "transport")
		spec["reviewer"] = public
	}
	raw, err := contract.Encode(map[string]any{"spec_sha256": digest, "spec": spec})
	return ports.EvidenceView{Target: task, Section: ports.EvidenceSpec, Document: raw}, err
}

func selectEvidenceFields(fields map[string]json.RawMessage, keys ...string) map[string]any {
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		if value, ok := fields[key]; ok {
			out[key] = value
		}
	}
	return out
}

// MemberHistory pages DAG evidence retained by the controller independently
// of the node that ran the previous generation.
func MemberHistory(binding ports.TaskBinding, member ports.ChildSnapshot, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	view := ports.EvidenceView{Target: binding, Section: ports.EvidenceHistory}
	fields := record.Get[record.Object](record.Object{"child": member.Document}, "child")
	history := record.Get[[]record.Object](fields, "history")
	cursor, limit := int64(0), 5
	if req.Cursor != nil {
		cursor = *req.Cursor
	}
	if req.Limit != nil {
		limit = *req.Limit
	}
	if cursor < 0 || limit <= 0 {
		return view, contract.Error(ports.ErrUsage, &binding.ID)
	}
	start := int(min(cursor, int64(len(history))))
	end := start + min(limit, len(history)-start)
	var next *int
	if end < len(history) {
		next = &end
	}
	items := make([]record.Object, 0, end-start)
	for _, item := range history[start:end] {
		repairs := record.Get[map[string]record.ConflictRepair](item, "conflict_repairs")
		delete(item, "conflict_repairs")
		if len(repairs) > 0 {
			public := make([]ports.ConflictRepairEvidence, 0, len(repairs))
			for _, key := range slices.Sorted(maps.Keys(repairs)) {
				r := repairs[key]
				public = append(public, ports.ConflictRepairEvidence{
					State: r.State, Reason: r.Reason, Program: r.Program, Commit: r.Commit, Checks: r.Checks,
				})
			}
			if err := item.Set("conflict_repairs", public); err != nil {
				return view, err
			}
		}
		if manifest := publicObject(item["manifest"]); manifest != nil {
			if err := item.Set("manifest", selectEvidenceFields(manifest, "base_commit", "initial_base", "input_tree", "dependencies", "resolution")); err != nil {
				return view, err
			}
		}
		items = append(items, item)
	}
	var err error
	view.Document, err = contract.Encode(map[string]any{"items": items, "next_cursor": next})
	return view, err
}
