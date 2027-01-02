package presentation

import (
	"reflect"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// ControllerItem contains inspection coordinates only. No command or permission
// is inferred from a delivery, a receipt, or a previous handling phase.
type ControllerItem struct {
	ports.ExecutionBinding
	ParentID       *ports.TaskID              `json:"parent_task_id,omitempty"`
	TaskSource     string                     `json:"task_source,omitempty"`
	Source         string                     `json:"source"`
	SourceInstance ports.InstanceID           `json:"source_instance,omitempty"`
	Type           ports.ActionItemType       `json:"item_type"`
	ID             string                     `json:"item_id"`
	Occurrence     string                     `json:"occurrence_id,omitempty"`
	State          string                     `json:"state"`
	ExecutionState string                     `json:"execution_state,omitempty"`
	Freshness      string                     `json:"freshness"`
	ObservedAt     *time.Time                 `json:"observed_at"`
	FollowThrough  *ports.NoticeFollowThrough `json:"follow_through,omitempty"`
	Wake           *ControllerWakeView        `json:"controller_wake,omitempty"`
	Inspect        []string                   `json:"inspect"`
}

type ControllerAction struct {
	ports.ActionItem
	TaskSource string `json:"task_source,omitempty"`
}

type ControllerGap struct {
	ports.ActionItemGap
	Wake       *ControllerWakeView `json:"controller_wake,omitempty"`
	TaskSource string              `json:"task_source,omitempty"`
	State      string              `json:"state"`
	Inspect    []string            `json:"inspect,omitempty"`
}

type controllerSource struct {
	authority, source string
	task              ports.TaskID
}

func (a ControllerAction) source() controllerSource {
	return controllerSource{a.TaskSource, a.Source, a.TaskID}
}

// ControllerItems projects a complete authorized action-items view. Historical
// parent receipts are deliberately absent from the set of live occurrences.
func ControllerItems(rows []ControllerAction, gaps []ControllerGap, configured bool, now time.Time) []ControllerItem {
	missing := make(map[controllerSource]bool)
	for _, g := range gaps {
		missing[controllerSource{g.TaskSource, g.Source, g.TaskID}] = true
	}
	type key struct {
		controllerSource
		instance   ports.InstanceID
		occurrence string
	}
	seen := map[key]int{}
	items := []ControllerItem{}
	for _, a := range rows {
		item := ControllerItem{
			ExecutionBinding: ports.ExecutionBinding{TaskID: a.TaskID, RunID: a.RunID, Generation: a.Generation},
			ParentID:         a.ParentID, TaskSource: a.TaskSource, Source: a.Source, SourceInstance: a.SourceInstance,
			Type: a.Type, ID: a.ID, Freshness: a.Freshness, ObservedAt: a.ObservedAt,
			Inspect: ControllerStatus(a.TaskSource, a.TaskID, a.ParentID, configured),
		}
		if a.Type == ports.ActionReconciliation {
			item.ExecutionState = "needs_verification"
		}
		if a.FollowThrough != nil {
			item.Occurrence, item.FollowThrough = a.FollowThrough.ID, a.FollowThrough
		} else if a.Occurrence != nil {
			item.Occurrence = a.Occurrence.ID
		}
		item.State = controllerState(a.ActionItem)
		if item.State == "" {
			continue
		}
		if !item.ObservationCurrent(now) || missing[a.source()] {
			item.State = "needs_verification"
		}
		if item.State == "needs_verification" {
			item.FollowThrough = nil
		}
		identity := item.Occurrence
		if identity == "" {
			// Older authorities may only know a question or product reference.
			identity = string(a.Type) + ":" + a.ID
		}
		k := key{a.source(), a.SourceInstance, identity}
		if i, ok := seen[k]; ok {
			prior := &items[i]
			if prior.State != item.State || !ports.Equal(prior.RunID, item.RunID) ||
				!ports.Equal(prior.Generation, item.Generation) || !ports.Equal(prior.ParentID, item.ParentID) ||
				prior.Type != item.Type || prior.ID != item.ID || !reflect.DeepEqual(prior.FollowThrough, item.FollowThrough) {
				prior.State, prior.FollowThrough = "needs_verification", nil
			}
			continue
		}
		seen[k] = len(items)
		items = append(items, item)
	}
	for i := range items {
		item := &items[i]
		if item.FollowThrough != nil {
			item.Wake = new(ControllerWake(*item.FollowThrough))
		} else if item.State == "needs_verification" {
			item.Wake = UnverifiedControllerWake("unverified_observation")
		} else if item.State == "waiting_user" {
			item.Wake = UnverifiedControllerWake("decision_occurrence")
			item.Wake.Responsible = ports.ResponsibleHuman
			item.Wake.Stage, item.Wake.NextStep = "waiting_user", "verify_decision"
		}
	}
	return items
}

// ObservationCurrent checks the worker checkpoint again after any slow reads.
// A handling receipt's since-time belongs to the controller's own ledger.
func (a ControllerItem) ObservationCurrent(now time.Time) bool {
	if a.Freshness != "current" || a.Source == "" || a.TaskID == "" {
		return false
	}
	if a.Type != ports.ActionQuestion && a.Type != ports.ActionAcceptance {
		return true
	}
	if a.SourceInstance == "" {
		return a.Source == "local"
	}
	if a.ObservedAt == nil {
		return false
	}
	age := now.Sub(*a.ObservedAt)
	return age >= -time.Second && age <= task.ActionObservationTTL
}

func controllerNoticeBinding(a ports.ActionItem, f *ports.NoticeFollowThrough) bool {
	if !contract.ValidSHA(ports.SHA256(f.ID)) || f.TaskID != a.TaskID || !ports.Equal(f.RunID, a.RunID) ||
		!ports.Equal(f.Generation, a.Generation) {
		return false
	}
	switch a.Type {
	case ports.ActionReconciliation:
		// A standalone unknown-effect row identifies the run (or task).
		// The handling occurrence has its own immutable ID.
		id := string(a.TaskID)
		if a.RunID != nil {
			id = string(*a.RunID)
		}
		return a.ID == id && a.ParentID == nil && f.ParentID == nil && a.Generation == nil &&
			a.Source == "local" && a.SourceInstance == ""
	case ports.ActionNoticeFollowThrough:
		// A workflow-wide notice names its own root in the handling ledger.
		parent := ports.Equal(f.ParentID, a.ParentID) || a.ParentID == nil && f.ParentID != nil && *f.ParentID == a.TaskID
		return parent && f.ID == a.ID
	}
	return false
}

func controllerState(a ports.ActionItem) string {
	if f := a.FollowThrough; f != nil {
		if !f.Current || f.State == ports.FollowResolved || f.State == ports.FollowSuperseded {
			return ""
		}
		if !controllerNoticeBinding(a, f) {
			return "needs_verification"
		}
		if f.State == ports.FollowWaiting {
			return "waiting_user"
		}
		if f.Responsible != ports.ResponsibleController {
			return "needs_verification"
		}
		switch f.State {
		case ports.FollowPending:
			return "unclaimed"
		case ports.FollowClaimed:
			return "claimed_waiting_progress"
		case ports.FollowDiagnosing:
			return "diagnosing"
		}
	}
	o := a.Occurrence
	if o == nil || o.Version != 1 || !task.ValidOccurrence(o.ID) || o.TaskID != a.TaskID ||
		!ports.Equal(o.RunID, a.RunID) || !ports.Equal(o.Generation, a.Generation) {
		return "needs_verification"
	}
	if a.Type == ports.ActionQuestion && o.Kind == ports.CommandAnswer && string(o.QuestionID) == a.ID ||
		a.Type == ports.ActionAcceptance && o.Kind == ports.CommandAccept && string(o.ProductID) == a.ID &&
			(a.InputSHA == nil || *a.InputSHA == o.InputSHA256) {
		return "waiting_user"
	}
	return "needs_verification"
}

// ControllerStatus never redirects a configured cluster ID to the local store.
// The caller supplies its original controller file, which is kept out of JSON.
func ControllerStatus(source string, id ports.TaskID, parent *ports.TaskID, configured bool) []string {
	if id == "" {
		return nil
	}
	root := id
	if parent != nil {
		root = *parent
	}
	ref := string(root)
	if source != "" {
		ref = source + ":" + ref
	}
	args := []string{"ato", "status", ref}
	if configured {
		args = []string{"ato", "cluster", "status", "--config", "FILE", "--task-id", ref}
	}
	if root != id {
		args = append(args, "--child-task-id", string(id))
	}
	return args
}
