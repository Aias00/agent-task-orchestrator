package presentation

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

func timelineFields(p ports.TimelinePage) map[string]any {
	out := map[string]any{
		"trace_version": p.Version, "task_id": p.TaskID, "run_id": p.RunID,
		"source": p.Source, "source_instance": p.SourceInstance, "observed_at": p.ObservedAt,
		"high_watermark": p.HighWatermark, "events": p.Events, "has_more": p.HasMore,
		"next_cursor": p.NextCursor, "checkpoint_cursor": p.CheckpointCursor, "gap": p.Gap,
	}
	if p.Event != nil {
		out["event"] = p.Event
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
