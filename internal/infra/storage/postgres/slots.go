package postgres

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

type childSlot struct {
	name string
	node ports.NodeID
}

func lockParentNodes(ctx context.Context, tx pgx.Tx, placement map[ports.NodeID]ports.Repository) error {
	nodes := make([]ports.NodeID, 0, len(placement))
	for node := range placement {
		nodes = append(nodes, node)
	}
	slices.Sort(nodes)
	for _, node := range nodes {
		var id ports.NodeID
		if e := tx.QueryRow(ctx, "SELECT node_id FROM ato_cluster.nodes WHERE node_id=$1 FOR UPDATE", node).Scan(&id); e != nil {
			return e
		}
	}
	return nil
}

// saveParentSlots is part of the same transaction as the parent state and
// collaboration receipts. The caller already holds all frozen node rows and
// the parent lease row, in that order.
func (s *Store) saveParentSlots(ctx context.Context, tx pgx.Tx, p clusterParent, after record.Parent) error {
	rows, e := tx.Query(ctx, "SELECT name,node_id FROM ato_cluster.workflow_slots WHERE workflow_id=$1", p.Task.ID)
	if e != nil {
		return e
	}
	saved, e := pgx.CollectRows(rows, func(row pgx.CollectableRow) (out childSlot, err error) {
		err = row.Scan(&out.name, &out.node)
		return
	})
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
			if err := requireAdmission(ctx, tx); err != nil {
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
		if _, e = tx.Exec(ctx, "DELETE FROM ato_cluster.workflow_slots WHERE workflow_id=$1 AND name=$2 AND node_id=$3", p.Task.ID, slot.name, slot.node); e != nil {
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
		if _, e = capacity(ctx, tx, slot.node); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, "INSERT INTO ato_cluster.workflow_slots(workflow_id,name,node_id) VALUES($1,$2,$3)", p.Task.ID, slot.name, slot.node); e != nil {
			return e
		}
	}
	return nil
}
