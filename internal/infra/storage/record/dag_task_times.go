package record

import (
	"bytes"
	"maps"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const dagTaskTimesField = "go_dag_task_lifecycle_times"

// TrackTaskTimes records admission and durable task changes in the same
// transaction as the DAG checkpoint.
func (p *Parent) TrackTaskTimes(codec ports.ContractCodec, before *Parent, at time.Time) error {
	p.TaskTimes = make(map[ports.TaskID]ports.TaskLifecycleTimes)
	rootChanged := true
	if before != nil {
		var err error
		rootChanged, err = taskStateChanged(codec, before.State, p.State, "nodes", "receipt_outbox")
		if err != nil {
			return err
		}
	}
	for name, node := range p.Nodes {
		id := Get[ports.TaskID](node, "task_id")
		if id == "" {
			continue
		}
		var prior Object
		var times ports.TaskLifecycleTimes
		if before != nil {
			prior = before.Nodes[name]
			times = before.TaskTimes[id]
		}
		if Get[ports.TaskID](prior, "task_id") != id {
			times = ports.TaskLifecycleTimes{CreatedAt: &at, UpdatedAt: &at}
			rootChanged = true
		} else {
			changed, err := taskStateChanged(codec, prior, node, "worker_activity", "action_items")
			if err != nil {
				return err
			}
			if changed {
				times.UpdatedAt = &at
				rootChanged = true
			}
		}
		if times.CreatedAt != nil || times.UpdatedAt != nil {
			p.TaskTimes[id] = times
		}
	}
	if before != nil && !rootChanged {
		p.TaskTimes[p.Task.ID] = ports.TaskLifecycleTimes{UpdatedAt: before.LifecycleUpdatedAt()}
	} else {
		p.MarkTaskUpdated(p.Task.ID, at)
	}
	return nil
}

func taskStateChanged(codec ports.ContractCodec, before, after Object, excluded ...string) (bool, error) {
	without := func(state Object) (string, error) {
		state = maps.Clone(state)
		for _, field := range excluded {
			delete(state, field)
		}
		return JSON(state)
	}
	previous, err := without(before)
	if err != nil {
		return false, err
	}
	next, err := without(after)
	if err != nil || previous == next {
		return false, err
	}
	old, err := codec.CanonicalJSON(Document(previous))
	if err != nil {
		return false, err
	}
	current, err := codec.CanonicalJSON(Document(next))
	return !bytes.Equal(old, current), err
}

func (p *Parent) MarkTaskUpdated(id ports.TaskID, at time.Time) {
	if p.TaskTimes == nil {
		p.TaskTimes = make(map[ports.TaskID]ports.TaskLifecycleTimes)
	}
	times := p.TaskTimes[id]
	times.UpdatedAt = &at
	p.TaskTimes[id] = times
}
