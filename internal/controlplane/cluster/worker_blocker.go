package cluster

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func allowsWorkerBlocker(receipt *ports.WorkerBlockerReceipt, protected []string) bool {
	if receipt == nil {
		return false
	}
	raw, err := json.Marshal(receipt.Details)
	if err != nil {
		return false
	}
	if _, err := contract.DecodeWorkerBlocker(raw); err != nil {
		return false
	}
	return !rejectWorkerBlockerDetails(raw, protected)
}

// RejectWorkerBlockerDetails applies the controller's live credential policy to
// a public diagnostic after transport composition has finished.
func (s Service) RejectWorkerBlockerDetails(raw ports.JSONDocument) bool {
	return rejectWorkerBlockerDetails(raw, s.protectedValues())
}

func rejectWorkerBlockerDetails(raw ports.JSONDocument, protected []string) bool {
	return slices.ContainsFunc(protected, func(value string) bool {
		return value != "" && documentHas(raw, value)
	})
}

func protectStatusDocument(view *ports.StatusView, protected []string) {
	var fields record.Object
	if json.Unmarshal(view.Document, &fields) != nil || fields == nil {
		return
	}
	safe := func(s string) bool {
		return presentation.PublicStatusText(s) && !slices.ContainsFunc(protected, func(v string) bool {
			return v != "" && strings.Contains(s, v)
		})
	}
	if next := record.Get[string](fields, "next_step"); view.Task.State != "blocked" || len(next) > 8192 || !safe(next) {
		delete(fields, "next_step")
	}
	if host := record.Get[record.Object](fields, "host_finalization"); fields["host_finalization"] != nil {
		public := record.Object{}
		for _, key := range []string{"state", "run_id", "product_id", "commit", "candidate_commit", "error_code", "branch", "target_ref", "target_commit", "push", "push_state", "conflict"} {
			if value := record.Get[string](host, key); safe(value) {
				public[key] = host[key]
			}
		}
		if conflict := record.Get[record.Object](host, "conflict"); conflict != nil {
			out := record.Object{}
			for _, key := range []string{"category", "frozen_base", "candidate", "target_ref", "target_head", "recovery"} {
				if value := record.Get[string](conflict, key); safe(value) {
					out[key] = conflict[key]
				}
			}
			if paths := record.Get[[]string](conflict, "paths"); len(paths) <= 128 {
				valid := true
				for _, path := range paths {
					if len(path) > 4096 || !safe(path) {
						valid = false
						break
					}
				}
				if valid && len(paths) > 0 {
					out["paths"], _ = json.Marshal(paths)
				}
			}
			if receipt := record.Get[record.Object](conflict, "landing_receipt"); receipt != nil {
				publicReceipt := record.Object{}
				for _, key := range []string{"target_ref", "target_commit", "push", "non_fast_forward", "intent"} {
					if key == "non_fast_forward" {
						var flag bool
						if raw, ok := receipt[key]; ok && json.Unmarshal(raw, &flag) == nil {
							publicReceipt[key], _ = json.Marshal(flag)
						}
					} else if value := record.Get[string](receipt, key); safe(value) {
						publicReceipt[key] = receipt[key]
					}
				}
				if len(publicReceipt) > 0 {
					out["landing_receipt"], _ = json.Marshal(publicReceipt)
				}
			}
			if len(out) > 0 {
				public["conflict"], _ = json.Marshal(out)
			}
		}
		delete(fields, "host_finalization")
		if len(public) > 0 {
			if public["push_state"] == nil && public["push"] != nil {
				public["push_state"] = public["push"]
			}
			_ = fields.Set("host_finalization", public)
		}
	}
	if fields["product"] != nil {
		product := record.Get[record.Object](fields, "product")
		public := record.Object{}
		for _, key := range []string{"product_id", "run_id", "commit", "tree", "checks_sha256"} {
			if raw := product[key]; string(raw) == "null" || safe(record.Get[string](product, key)) {
				public[key] = raw
			}
		}
		input := record.Get[record.Object](product, "task_input")
		if revision := record.Get[*ports.Revision](input, "revision"); revision != nil && *revision >= 0 {
			if digest := record.Get[ports.SHA256](input, "sha256"); contract.ValidSHA(digest) && safe(string(digest)) {
				_ = public.Set("task_input", map[string]any{"revision": *revision, "sha256": digest})
			}
		}
		delete(fields, "product")
		if len(public) > 0 {
			_ = fields.Set("product", public)
		}
	}
	receipt := presentation.WorkerBlocker(*view)
	delete(fields, "worker_blocker")
	if allowsWorkerBlocker(receipt, protected) {
		fields["worker_blocker"], _ = json.Marshal(receipt)
	}
	view.Document, _ = json.Marshal(fields)
}

func (s Service) protectTimelineWorkerBlockers(page *ports.TimelinePage) *ports.TimelinePage {
	protected := s.protectedValues()
	out := *page
	out.Events = slices.Clone(page.Events)
	for i := range out.Events {
		if !allowsWorkerBlocker(out.Events[i].WorkerBlocker, protected) {
			out.Events[i].WorkerBlocker = nil
		}
	}
	if page.Event != nil {
		event := *page.Event
		if !allowsWorkerBlocker(event.WorkerBlocker, protected) {
			event.WorkerBlocker = nil
		}
		out.Event = &event
	}
	return &out
}

func publicEvidenceDocument(view ports.EvidenceView) ports.JSONDocument {
	doc := view.Document
	if view.Section == ports.EvidenceTrace {
		doc = record.StripWorkerBlockersFromTrace(doc)
	}
	return publicDocument(doc)
}
