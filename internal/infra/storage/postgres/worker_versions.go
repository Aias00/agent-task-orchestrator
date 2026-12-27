package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

type workerVersionRequestRecord struct {
	Node    ports.NodeBinding           `json:"node"`
	Receipt *ports.WorkerVersionReceipt `json:"receipt,omitempty"`
}

func (s *Store) workerVersionGrant(ctx context.Context, tx pgx.Tx, i ports.RequestIntent, b ports.NodeBinding) error {
	if i.Caller.Authority != ports.ClusterAuthority || i.Operation != ports.OpWorkerVersionUpgrade || b.Cluster != s.Cluster || b.Node == "" {
		return record.Error(ports.ErrInvalidEvidence)
	}
	var granted bool
	err := tx.QueryRow(ctx, `SELECT COALESCE(
		(policy->'principals'->$1::text->'worker_maintenance_nodes'->>$2::text)='true'
		AND (policy->'principals'->$1::text->'scopes') ? 'maintain', false)
		FROM ato_cluster.meta WHERE singleton`, i.Caller.Principal, b.Node).Scan(&granted)
	if err == nil && !granted {
		err = record.Error(ports.ErrForbidden)
	}
	return err
}

func (s *Store) ReserveWorkerVersion(ctx context.Context, i ports.RequestIntent, b ports.NodeBinding) (out *ports.WorkerVersionReceipt, err error) {
	if b.Instance == "" {
		return nil, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if err := s.workerVersionGrant(ctx, tx, i, b); err != nil {
			return err
		}
		if err := s.requestLock(ctx, tx, i); err != nil {
			return err
		}
		raw, err := s.request(ctx, tx, i)
		if err != nil {
			return err
		}
		if raw != nil {
			var prior workerVersionRequestRecord
			if json.Unmarshal(raw, &prior) != nil || prior.Node.Node != b.Node || prior.Node.Cluster != b.Cluster {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if prior.Receipt == nil && prior.Node != b {
				return record.Error(ports.ErrBindingChanged)
			}
			out = prior.Receipt
			return nil
		}
		// Reserve the request and generation before contacting the node. This
		// survives controller cancellation or a lost response without allowing
		// the request to be replayed at a different node or generation.
		var current bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.nodes
			WHERE node_id=$1 AND instance_id=$2 AND heartbeat>clock_timestamp()-interval '90 seconds')`, b.Node, b.Instance).Scan(&current)
		if err != nil {
			return err
		}
		if !current {
			return record.Error(ports.ErrNodeUnavailable)
		}
		data, err := record.JSON(workerVersionRequestRecord{Node: b})
		if err != nil {
			return err
		}
		return s.saveRequest(ctx, tx, i, data)
	})
	return
}

func (s *Store) FinishWorkerVersion(ctx context.Context, i ports.RequestIntent, r ports.WorkerVersionReceipt) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if err := s.workerVersionGrant(ctx, tx, i, r.Node); err != nil {
			return err
		}
		if err := s.requestLock(ctx, tx, i); err != nil {
			return err
		}
		raw, err := s.request(ctx, tx, i)
		if err != nil {
			return err
		}
		var prior workerVersionRequestRecord
		if json.Unmarshal(raw, &prior) != nil || prior.Node != r.Node {
			return record.Error(ports.ErrBindingChanged)
		}
		if prior.Receipt != nil {
			if !record.Equal(prior.Receipt, &r) {
				return record.Error(ports.ErrRequestConflict)
			}
			return nil
		}
		prior.Receipt = &r
		data, err := record.JSON(prior)
		if err != nil {
			return err
		}
		return changed(ctx, tx, ports.ErrRequestConflict, `UPDATE ato_cluster.requests SET receipt=$5::jsonb
			WHERE cluster_id=$1 AND principal=$2 AND operation=$3 AND request_id=$4`,
			s.Cluster, i.Caller.Principal, i.Operation, i.Key, data)
	})
}

func (s *Store) ReadWorkerVersion(ctx context.Context, caller ports.Caller, node ports.NodeID, key ports.RequestKey) (out *ports.WorkerVersionReceipt, err error) {
	i := ports.RequestIntent{Caller: caller, Operation: ports.OpWorkerVersionUpgrade, Key: key}
	binding := ports.NodeBinding{Cluster: s.Cluster, Node: node}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		if err := s.workerVersionGrant(ctx, tx, i, binding); err != nil {
			return err
		}
		var raw json.RawMessage
		err := tx.QueryRow(ctx, `SELECT receipt FROM ato_cluster.requests
			WHERE cluster_id=$1 AND principal=$2 AND operation=$3 AND request_id=$4`,
			s.Cluster, caller.Principal, i.Operation, key).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var prior workerVersionRequestRecord
		if json.Unmarshal(raw, &prior) != nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if prior.Node.Cluster == s.Cluster && prior.Node.Node == node {
			out = prior.Receipt
		}
		return nil
	})
	return
}

// Shared capacity locks cover standalone and workflow reservations. The
// exclusive maintenance lock does not hold a node row lock across RPC, so
// heartbeat records and reads can proceed throughout an installation.
func lockWorkerCapacity(ctx context.Context, tx pgx.Tx, node ports.NodeID, exclusive bool) error {
	function := "pg_try_advisory_xact_lock_shared"
	if exclusive {
		function = "pg_try_advisory_xact_lock"
	}
	var locked bool
	if err := tx.QueryRow(ctx, "SELECT "+function+"($1, hashtext($2::text))", projectsql.PostgresWorkerCapacityNamespace, node).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return record.Error(ports.ErrBusy)
	}
	return nil
}

func (s *Store) WithWorkerVersionMaintenance(ctx context.Context, i ports.RequestIntent, b ports.NodeBinding, dispatch func(context.Context) error) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if err := s.workerVersionGrant(ctx, tx, i, b); err != nil {
			return err
		}
		if err := lockWorkerCapacity(ctx, tx, b.Node, true); err != nil {
			return err
		}
		var current, busy bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.nodes
			WHERE node_id=$1 AND instance_id=$2 AND heartbeat>clock_timestamp()-interval '90 seconds'),
			EXISTS(SELECT 1 FROM ato_cluster.tasks WHERE node_id=$1 AND reserved) OR
			EXISTS(SELECT 1 FROM ato_cluster.workflow_slots WHERE node_id=$1)`, b.Node, b.Instance).Scan(&current, &busy)
		if err != nil {
			return err
		}
		if !current {
			return record.Error(ports.ErrNodeUnavailable)
		}
		if busy {
			return record.Error(ports.ErrBusy)
		}
		return dispatch(ctx)
	})
}
