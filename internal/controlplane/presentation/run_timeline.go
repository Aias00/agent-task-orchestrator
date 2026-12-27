package presentation

import (
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func timelineFields(p ports.TimelinePage) map[string]any {
	events := slices.Clone(p.Events)
	for i := range events {
		events[i] = publicTimelineEvent(events[i])
	}
	out := map[string]any{
		"trace_version": p.Version, "task_id": p.TaskID, "run_id": p.RunID,
		"source": p.Source, "source_instance": p.SourceInstance, "observed_at": p.ObservedAt,
		"high_watermark": p.HighWatermark, "events": events, "has_more": p.HasMore,
		"next_cursor": p.NextCursor, "checkpoint_cursor": p.CheckpointCursor, "gap": p.Gap,
	}
	if p.Event != nil {
		out["event"] = publicTimelineEvent(*p.Event)
	}
	if p.Lifecycle != nil {
		out["lifecycle"] = p.Lifecycle
	}
	if p.Environment != nil {
		out["execution_environment_ref"] = p.Environment
	}
	if p.Generation != nil {
		out["generation"] = p.Generation
	}
	if p.ResyncRequired {
		out["resync_required"] = true
	}
	return out
}

func publicTimelineEvent(event ports.TimelineEvent) ports.TimelineEvent {
	if fact := event.WorkerActivity; fact != nil && (event.Kind != ports.WorkerProtocolActivityEvent ||
		event.RunID == nil || event.Ref.RunID == nil || *event.RunID != *event.Ref.RunID ||
		event.Ref.TaskID == "" || event.Ref.EventID != event.ID || !fact.Valid() || fact.Dispatch >= event.ID) {
		event.WorkerActivity = nil
	}
	receipt := event.WorkerBlocker
	if receipt == nil {
		return event
	}
	if event.Kind != "worker_finished" || event.RunID == nil ||
		receipt.Source != "worker" || receipt.Event != event.ID || receipt.Run != *event.RunID {
		event.WorkerBlocker = nil
		return event
	}
	// The node RPC can also return receipts produced by an older version.
	raw, encodeErr := json.Marshal(receipt.Details)
	if _, err := contract.DecodeWorkerBlocker(raw); encodeErr != nil || err != nil {
		event.WorkerBlocker = nil
	}
	return event
}
