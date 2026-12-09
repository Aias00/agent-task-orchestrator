package presentation

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type DispatchAssemblyProjection struct {
	EventID            ports.EventID                    `json:"event_id"`
	RunID              ports.RunID                      `json:"run_id"`
	Attempt            ports.Attempt                    `json:"attempt"`
	CreatedAt          time.Time                        `json:"created_at"`
	PromptSHA256       *ports.SHA256                    `json:"prompt_sha256"`
	InputRevision      *ports.Revision                  `json:"input_revision"`
	InputSHA256        *ports.SHA256                    `json:"input_sha256"`
	PromptLimitBytes   int                              `json:"prompt_limit_bytes"`
	AssemblyStatus     string                           `json:"assembly_status"`
	Items              []DispatchAssemblyItemProjection `json:"items"`
	RawPromptAvailable bool                             `json:"raw_prompt_available"`
	RawPromptNotice    string                           `json:"raw_prompt_notice"`
}

type DispatchAssemblyItemProjection struct {
	Kind     string             `json:"kind"`
	Required bool               `json:"required"`
	Included bool               `json:"included"`
	Digest   *ports.SHA256      `json:"digest"`
	Ref      *ports.TimelineRef `json:"ref"`
	Bytes    *int               `json:"bytes"`
	Reason   string             `json:"reason"`
}

// ProjectDispatchAssembly exposes summary metadata. Following a section's
// evidence reference requires full task read access.
func ProjectDispatchAssembly(view ports.DispatchAssemblyView, allowFullTaskRead bool) DispatchAssemblyProjection {
	out := DispatchAssemblyProjection{
		EventID: view.EventID, RunID: view.RunID, Attempt: view.Attempt, CreatedAt: view.CreatedAt,
		PromptSHA256: view.PromptSHA256, InputRevision: view.InputRevision, InputSHA256: view.InputSHA256,
		PromptLimitBytes: view.PromptLimitBytes, AssemblyStatus: "not_recorded",
		Items: []DispatchAssemblyItemProjection{}, RawPromptAvailable: false, RawPromptNotice: "summary_and_assembly_only",
	}
	if view.Assembly == nil || view.Assembly.Items == nil {
		return out
	}
	out.AssemblyStatus = "recorded"
	for _, item := range view.Assembly.Items {
		row := DispatchAssemblyItemProjection{
			Kind: item.Kind, Required: item.Required, Included: item.Included, Digest: item.Digest, Bytes: item.Bytes, Reason: item.Reason,
		}
		if ref := item.Ref; allowFullTaskRead && ref != nil {
			row.Ref = &ports.TimelineRef{SourceInstance: ref.SourceInstance, TaskID: ref.TaskID, RunID: ref.RunID, EventID: ref.ID}
		}
		out.Items = append(out.Items, row)
	}
	return out
}
