package record

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// StripWorkerBlockerDetail keeps legacy finish metadata safe for consumers
// that publish ordinary trace details as received.
func StripWorkerBlockerDetail(raw ports.JSONDocument) ports.JSONDocument {
	var doc Object
	if json.Unmarshal(raw, &doc) != nil || doc["blocker_details"] == nil {
		return raw
	}
	delete(doc, "blocker_details")
	data, _ := json.Marshal(doc)
	return data
}

// StripWorkerBlockersFromTrace also handles trace documents returned by
// older nodes, whose event details were passed through verbatim.
func StripWorkerBlockersFromTrace(raw ports.JSONDocument) ports.JSONDocument {
	var doc Object
	if json.Unmarshal(raw, &doc) != nil {
		return raw
	}
	var events []json.RawMessage
	if json.Unmarshal(doc["events"], &events) != nil || len(events) == 0 {
		return raw
	}
	changed := false
	for i, event := range events {
		var fields Object
		if json.Unmarshal(event, &fields) != nil || Get[string](fields, "kind") != "worker_finished" || fields["detail"] == nil {
			continue
		}
		fields["detail"] = StripWorkerBlockerDetail(fields["detail"])
		events[i], _ = json.Marshal(fields)
		changed = true
	}
	if !changed {
		return raw
	}
	doc["events"], _ = json.Marshal(events)
	out, _ := json.Marshal(doc)
	return out
}

// WorkerBlocker reads the bounded diagnostic from a host-written finish
// event. Older finish events, including ones with no detail, are valid.
func WorkerBlocker(raw string, run ports.RunID, event ports.EventID) *ports.WorkerBlockerReceipt {
	if len(raw) > contract.WorkerBlockerEventMaxBytes {
		return nil
	}
	doc, _ := Decode[Object](raw)
	status := Get[ports.WorkerStatus](doc, "status")
	if !Get[bool](doc, "reported") || status != ports.WorkerBlocked && status != ports.WorkerNeedsInput || len(doc["blocker_details"]) == 0 {
		return nil
	}
	details, _ := contract.DecodeWorkerBlocker(doc["blocker_details"])
	if details == nil {
		return nil
	}
	return &ports.WorkerBlockerReceipt{Source: "worker", Run: run, Event: event, Details: *details}
}
