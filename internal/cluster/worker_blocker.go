package cluster

import (
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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

func protectStatusWorkerBlocker(view *ports.StatusView, protected []string) {
	var fields record.Object
	if json.Unmarshal(view.Document, &fields) != nil || fields["worker_blocker"] == nil {
		return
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
