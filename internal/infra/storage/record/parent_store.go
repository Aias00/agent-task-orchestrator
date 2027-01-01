package record

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ParentTaskIDs returns the parent, final, and child task IDs for collision checks.
func ParentTaskIDs(p Parent) []ports.TaskID {
	ids := make([]ports.TaskID, 0, len(p.Children)+2)
	ids = append(ids, p.Task.ID, p.Final.Task.ID)
	for _, c := range p.Children {
		ids = append(ids, c.Task.ID)
	}
	return ids
}

// NewParentForStore generates a new parent record and its unique task IDs.
func NewParentForStore(codec ports.ContractCodec, a ports.ParentAdmission, backend string, cluster ports.ClusterID) (Parent, []ports.TaskID, error) {
	id, err := ID("task")
	if err != nil {
		return Parent{}, nil, err
	}
	p, err := ParentForCreate(codec, a, ports.TaskID(id), backend, cluster)
	if err != nil {
		return Parent{}, nil, err
	}
	ids := ParentTaskIDs(p)
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	if len(slices.Compact(sorted)) != len(ids) {
		return Parent{}, nil, Error(ports.ErrTaskIDCollision)
	}
	return p, ids, nil
}

// AdmitTrace returns the admission and initial checkpoint lifecycle entries.
func AdmitTrace(p Parent, facts map[string]any) []ports.LifecycleEntry {
	return append([]ports.LifecycleEntry{{
		TaskID: p.Task.ID,
		Kind:   "parent_admitted",
		State:  string(p.Status),
		Facts:  facts,
	}}, ParentTrace(ports.ParentSnapshot{}, p.ParentSnapshot)...)
}

// StopTrace returns the parent_stop_requested lifecycle entry.
func StopTrace(ctx context.Context, id ports.TaskID) []ports.LifecycleEntry {
	return []ports.LifecycleEntry{{TaskID: id, Kind: "parent_stop_requested", Facts: LifecycleAdmission(ctx)}}
}

// PrepareSave captures derived fields and notifications before encoding state.
func (p *Parent) PrepareSave(codec ports.ContractCodec) (string, error) {
	if err := p.Capture(codec); err != nil {
		return "", err
	}
	p.CaptureParentNotifications(codec, time.Now().UTC())
	for id, row := range p.FollowThrough {
		p.FollowThrough[id] = p.resolveFollowThrough(row)
	}
	return p.EncodeState()
}

// Transition validates the parent transition, decodes and prepares the next
// state, carries notifications forward, and tracks task update timestamps.
func (p *Parent) Transition(codec ports.ContractCodec, change ports.ParentTransition, stopErr, epochErr ports.ErrorCode) (Parent, []ports.ChildSnapshot, error) {
	return p.GraphTransition(codec, change, stopErr, epochErr, "")
}

func (p *Parent) GraphTransition(codec ports.ContractCodec, change ports.ParentTransition, stopErr, epochErr ports.ErrorCode, intent ports.SHA256) (Parent, []ports.ChildSnapshot, error) {
	if p.Epoch != change.Before.Epoch || p.Stop != change.Before.Stop {
		return Parent{}, nil, Error(ports.ErrBusy)
	}
	if !p.Stop && change.After.Stop {
		return Parent{}, nil, Error(stopErr)
	}
	if p.Stop && !change.After.Stop && change.After.Epoch != p.Epoch+1 {
		return Parent{}, nil, Error(epochErr)
	}
	same, err := p.SameState(codec, change.Before.Document)
	if err != nil {
		return Parent{}, nil, err
	}
	if !same {
		return Parent{}, nil, Error(ports.ErrBusy)
	}
	state, additions, err := p.DecodeGraphTransition(change, intent)
	if err != nil {
		return Parent{}, nil, err
	}
	if err := state.Prepare(codec); err != nil {
		return Parent{}, nil, err
	}
	state.Notifications = p.Notifications
	state.FollowThrough = p.FollowThrough
	if err := state.TrackTaskTimes(codec, p, state.Updated); err != nil {
		return Parent{}, nil, err
	}
	if p.Stop != change.After.Stop {
		state.MarkTaskUpdated(state.Task.ID, state.Updated)
	}
	return state, additions, nil
}

// ValidateStop checks epoch and terminal status before fencing a parent stop.
func (p *Parent) ValidateStop(epoch ports.Epoch, staleErr ports.ErrorCode) (alreadyStopped bool, err error) {
	if p.Epoch != epoch {
		return false, Error(staleErr)
	}
	if p.Stop {
		return true, nil
	}
	if p.Status == "completed" || p.Status == "notifying" {
		return false, Error(ports.ErrNotResumable)
	}
	return false, nil
}

// ReadInputs returns the target member's stored inputs.
func (p *Parent) ReadInputs(b ports.TaskBinding) ([]ports.InputRecord, error) {
	n, err := p.Target(b)
	if err != nil {
		return nil, err
	}
	return ParentInputs(n)
}
