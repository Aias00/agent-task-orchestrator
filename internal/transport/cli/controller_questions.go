package cli

import (
	"context"
	"encoding/json"
	"maps"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

// A member checkpoint may still contain a question after the controller
// settled its answer. Query the authorized decision and the execution inbox
// under the same principal. Never project the answer, actor or question body.
func verifyControllerQuestions(ctx context.Context, reader sources.Reader, out *controllerSnapshot) error {
	items := out.Items[:0]
	for _, item := range out.Items {
		if item.Type == ports.ActionQuestion && item.SourceInstance != "" && item.State == "waiting_user" {
			current, err := currentControllerQuestion(ctx, reader, item)
			if ports.Is(err, ports.ErrStaleRequest) {
				return contract.Error(ports.ErrStaleRequest, nil)
			}
			if err != nil {
				item.State, out.Partial = "needs_verification", true
			} else if !current {
				continue
			}
		}
		items = append(items, item)
	}
	// A slow verification on another authority can outlive this observation.
	now := time.Now()
	for i := range items {
		if !items[i].ObservationCurrent(now) {
			items[i].State, items[i].FollowThrough, out.Partial = "needs_verification", nil, true
		}
		if items[i].State == "needs_verification" {
			items[i].Wake = presentation.UnverifiedControllerWake("unverified_observation")
		}
	}
	out.Items = items
	return nil
}

func currentControllerQuestion(ctx context.Context, reader sources.Reader, item presentation.ControllerItem) (bool, error) {
	invalid := contract.Error(ports.ErrInvalidEvidence, nil)
	root := item.TaskID
	if item.ParentID != nil {
		if item.RunID == nil || item.Generation == nil {
			return false, invalid
		}
		root = *item.ParentID
	}
	ref := string(root)
	if item.TaskSource != "" {
		ref = item.TaskSource + ":" + ref
	}
	args := map[string]any{"task_id": ref}
	if root != item.TaskID {
		args["child_task_id"] = string(item.TaskID)
	}
	matches := func(o ports.DecisionOccurrence) bool {
		return o.ID == item.Occurrence && o.Version == 1 && o.Kind == ports.CommandAnswer &&
			o.TaskID == item.TaskID && string(o.QuestionID) == item.ID && ports.Equal(o.RunID, item.RunID) &&
			ports.Equal(o.Generation, item.Generation)
	}
	decision := maps.Clone(args)
	decision["occurrence_id"] = item.Occurrence
	result := reader.Read(ctx, ports.OpDecisionReceipt, decision)
	if result.OK {
		var receipt ports.DecisionReceipt
		if json.Unmarshal(result.Data, &receipt) != nil || receipt.Version != 1 ||
			receipt.State != "recorded" || !matches(receipt.Occurrence) {
			return false, invalid
		}
		return false, nil
	}
	if result.Error == nil {
		return false, invalid
	}
	if result.Error.Code != ports.ErrNotFound {
		return false, result.Error
	}

	// An absent receipt is insufficient proof that a question is open.
	// Keep only the exact occurrence in the member's live paged inbox.
	var cursor int64
	for {
		result = reader.Read(ctx, ports.OpInbox, args)
		if !result.OK && result.Error != nil {
			return false, result.Error
		}
		var page struct {
			TaskID      ports.TaskID             `json:"task_id"`
			Unavailable []ports.InboxUnavailable `json:"unavailable"`
			Next        *int64                   `json:"next_cursor"`
			Requests    []struct {
				ID         string                    `json:"request_id"`
				TaskID     ports.TaskID              `json:"task_id"`
				Occurrence *ports.DecisionOccurrence `json:"occurrence"`
			} `json:"requests"`
		}
		if !result.OK || json.Unmarshal(result.Data, &page) != nil || page.TaskID != root && page.TaskID != item.TaskID ||
			page.Requests == nil || len(page.Unavailable) != 0 {
			return false, invalid
		}
		for _, q := range page.Requests {
			if q.TaskID == item.TaskID && q.ID == item.ID {
				if q.Occurrence == nil || !matches(*q.Occurrence) {
					return false, invalid
				}
				return true, nil
			}
		}
		if page.Next == nil {
			return false, nil
		}
		if *page.Next <= cursor || len(page.Requests) == 0 {
			return false, invalid
		}
		cursor = *page.Next
		args["cursor"] = cursor
	}
}
