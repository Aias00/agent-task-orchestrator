package sqlite

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type childSlot struct {
	name string
	node ports.NodeID
}

// Reservations and the checkpoint share the same writer lock.
func (s *Controller) saveParentSlots(ctx context.Context, tx controllerTx, p clusterParent, after record.Parent) error {
	saved, e := readRows(ctx, tx.Tx, func(row scanner) (slot childSlot, err error) {
		err = row.Scan(&slot.name, &slot.node)
		return
	}, "SELECT name,node_id FROM workflow_slots WHERE workflow_id=?", p.Task.ID)
	if e != nil {
		return e
	}
	old := make(map[childSlot]bool, len(saved))
	for _, slot := range saved {
		old[slot] = true
	}
	desired := map[childSlot]bool{}
	for name, n := range after.Nodes {
		state := record.Get[string](n, "state")
		// Gate only a new reservation or dispatch checkpoint. Observation,
		// uncertainty and STOP transitions must still persist during drain.
		if state != record.Get[string](p.Nodes[name], "state") &&
			(state == "reserved" || state == "launching" || state == "resuming") {
			if err := tx.requireAdmission(); err != nil {
				return err
			}
		}
		switch state {
		case "reserved", "preparing", "launching", "running", "unknown", "resuming", "invalidating", "resetting":
		default:
			continue
		}
		targets := []bool{false}
		if name == record.Final {
			targets = append(targets, true)
		}
		for _, integration := range targets {
			node, e := parentPlacement(p, name, integration)
			if e != nil {
				return e
			}
			if _, known := p.Definition.NodeRepositories[node]; !known {
				return record.Error(ports.ErrBindingChanged)
			}
			slot := childSlot{name: name, node: node}
			artifact := record.Get[record.Object](n, "artifact")
			if old[slot] || (state != "invalidating" && state != "resetting" && (state != "unknown" || artifact == nil)) {
				desired[slot] = true
			}
		}
	}
	// Capacity counts the slots visible in this transaction, including our own.
	for _, slot := range saved {
		if desired[slot] {
			continue
		}
		if _, e = tx.ExecContext(ctx, "DELETE FROM workflow_slots WHERE workflow_id=?1 AND name=?2 AND node_id=?3", p.Task.ID, slot.name, slot.node); e != nil {
			return e
		}
	}
	ordered := slices.SortedFunc(maps.Keys(desired), func(a, b childSlot) int {
		if a.node != b.node {
			return cmp.Compare(a.node, b.node)
		}
		return cmp.Compare(a.name, b.name)
	})
	for _, slot := range ordered {
		if old[slot] {
			continue
		}
		n, err := s.node(tx, slot.node)
		if err != nil {
			return err
		}
		if _, e = s.capacity(tx, n.Binding); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO workflow_slots(workflow_id,name,node_id) VALUES(?1,?2,?3)", p.Task.ID, slot.name, slot.node); e != nil {
			return e
		}
	}
	return nil
}
