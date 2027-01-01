package presentation

import (
	"fmt"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type ParentPersonalActions struct {
	State          string                `json:"state"`
	Items          []ParentPersonalItem  `json:"items"`
	MissingSources []ports.ActionItemGap `json:"missing_sources,omitempty"`
	HasMore        bool                  `json:"has_more,omitempty"`
}

type ParentPersonalItem struct {
	Type       ports.ActionItemType `json:"item_type"`
	TaskID     ports.TaskID         `json:"task_id"`
	ID         string               `json:"item_id"`
	Freshness  string               `json:"freshness"`
	ObservedAt *time.Time           `json:"observed_at,omitempty"`
	Occurrence string               `json:"occurrence_id,omitempty"`
	Operation  string               `json:"operation"`
	Path       string               `json:"path"`
}

func PersonalActions(p ports.ParentSnapshot, page *ports.ActionItemsPage, allowed func(ports.ActionHint) bool) *ParentPersonalActions {
	out := &ParentPersonalActions{State: "unavailable", Items: []ParentPersonalItem{}}
	if page == nil || allowed == nil {
		return out
	}
	out.State, out.HasMore = "current", page.HasMore
	members := map[ports.TaskID]ports.ChildSnapshot{}
	for _, m := range parentMembers(p) {
		members[m.Task.ID] = m
	}
	can := func(op ports.Operation, id ports.TaskID) bool {
		return allowed(ports.ActionHint{Operation: op, Target: ports.TaskTarget{TaskID: id}})
	}
	gaps := map[ports.TaskID]bool{}
	for _, gap := range page.MissingSources {
		if _, ok := members[gap.TaskID]; ok {
			out.MissingSources = append(out.MissingSources, gap)
			gaps[gap.TaskID] = true
		}
	}
	for _, item := range page.Items {
		member, known := members[item.TaskID]
		if !known || item.ParentID == nil || *item.ParentID != p.Task.ID {
			continue
		}
		if !record.Equal(item.RunID, member.RunID) || !record.Equal(item.Generation, &member.Generation) {
			out.State = "partial"
			continue
		}
		if gaps[item.TaskID] && item.Freshness == "current" {
			item.Freshness = "last_known"
		}
		row := ParentPersonalItem{Type: item.Type, TaskID: item.TaskID, ID: item.ID, ObservedAt: item.ObservedAt,
			Freshness: item.Freshness, Operation: "inspect", Path: TaskWebPath(item.TaskID)}
		switch item.Type {
		case ports.ActionQuestion:
			if p.Stop || !slices.Contains([]string{"waiting_input", "running", "blocked", "unknown"}, member.State) ||
				!can(ports.OpInbox, item.TaskID) {
				continue
			}
			row.Path = TaskQuestionWebPath(item.TaskID, ports.RequestID(item.ID))
			if item.Occurrence == nil && can(ports.OpAnswer, item.TaskID) {
				out.State = "partial"
			}
			if item.Freshness == "current" && member.State != "unknown" && can(ports.OpAnswer, item.TaskID) &&
				item.Occurrence != nil && task.ValidOccurrence(item.Occurrence.ID) && item.Occurrence.Kind == ports.CommandAnswer &&
				item.Occurrence.TaskID == member.Task.ID && record.Equal(item.Occurrence.RunID, member.RunID) &&
				record.Equal(item.Occurrence.Generation, &member.Generation) && string(item.Occurrence.QuestionID) == item.ID {
				row.Occurrence, row.Operation = item.Occurrence.ID, "answer"
			}
		case ports.ActionAcceptance:
			o := task.PendingMemberDecision(p.Stop, member)
			if o == nil || string(o.ProductID) != item.ID || !can(ports.OpStatus, item.TaskID) {
				out.State = "partial"
				continue
			}
			if item.Freshness == "current" && can(ports.OpAccept, item.TaskID) && item.Occurrence != nil && item.Occurrence.ID == o.ID {
				row.Occurrence, row.Operation = o.ID, "accept"
			}
		case ports.ActionProductChanged:
			if !can(ports.OpEvidence, item.TaskID) || !task.ParentProductChanged(p, member) {
				continue
			}
		case ports.ActionReconciliation:
			if !can(ports.OpEvidence, item.TaskID) {
				continue
			}
			row.Operation = "reconcile"
		case ports.ActionNoticeFollowThrough:
			if p.Stop || item.FollowThrough == nil || !item.FollowThrough.Current || !can(ports.OpStatus, item.TaskID) {
				continue
			}
			row.Occurrence = item.FollowThrough.ID
		default:
			continue
		}
		if row.Freshness != "current" {
			out.State = "partial"
			if row.Operation != "reconcile" {
				row.Operation = "inspect"
			}
		}
		out.Items = append(out.Items, row)
	}
	if len(out.MissingSources) > 0 || out.HasMore {
		out.State = "partial"
	}
	return out
}

func PersonalActionsText(actions ParentPersonalActions) string {
	var current, known int
	for _, item := range actions.Items {
		if item.Freshness == "current" && (item.Operation == "answer" || item.Operation == "accept" || item.Operation == "reconcile") {
			current++
		} else {
			known++
		}
	}
	var out string
	if current > 0 {
		out += fmt.Sprintf(" · %d current items for you", current)
	}
	if known > 0 {
		out += fmt.Sprintf(" · %d items to inspect", known)
	}
	if actions.State != "current" {
		out += " · personal actions " + actions.State
	} else if current == 0 && known == 0 {
		out += " · no current personal actions"
	}
	return out
}

// ParentSourceStatus adds known source outages to the summary while retaining
// the authority's original state as a last-known observation.
func ParentSourceStatus(p ports.ParentSnapshot, page *ports.ActionItemsPage) ports.ParentSnapshot {
	if page == nil {
		return p
	}
	p.Children = slices.Clone(p.Children)
	unconfirmed := make(map[ports.TaskID]ports.ActionItemGap)
	for _, gap := range page.MissingSources {
		switch gap.Code {
		case "source_unavailable", "source_binding_unavailable", "checkpoint_stale":
			unconfirmed[gap.TaskID] = gap
		}
	}
	apply := func(m *ports.ChildSnapshot) {
		gap, found := unconfirmed[m.Task.ID]
		if !found || m.State == "unknown" ||
			!(task.HoldsChildSlot(m.State) || m.State == "waiting_input" || m.State == "awaiting_acceptance") {
			return
		}
		doc := record.Get[record.Object](record.Object{"member": m.Document}, "member")
		if doc == nil {
			doc = record.Object{}
		}
		at := checkpointAt(m.Document, "state_at")
		_ = doc.Set("last_known_state", map[string]any{"state": m.State, "at": at, "run_id": m.RunID, "generation": m.Generation})
		reason := ports.ErrNodeUnavailable
		if gap.Code == "checkpoint_stale" {
			reason = ports.ErrExecutionUnknown
		}
		_ = doc.Set("error", reason)
		delete(doc, "state_at")
		raw, err := record.JSON(doc)
		if err == nil {
			m.Document, m.State = record.Document(raw), "unknown"
			m.Observation = nil
		}
	}
	for i := range p.Children {
		apply(&p.Children[i])
	}
	apply(&p.Final)
	return p
}
