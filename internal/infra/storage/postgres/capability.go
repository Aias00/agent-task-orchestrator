package postgres

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

const nodeProtocol = record.NodeProtocol

type nodeCapabilityDocument = record.NodeCapabilityDocument

func applyNodeCapabilities(o *ports.NodeObservation, raw json.RawMessage) error {
	return record.ApplyNodeCapabilities(o, raw)
}

// CheckNodeProtocol requires an explicit typed-protocol advertisement before dispatch.
func (s *Store) CheckNodeProtocol(ctx context.Context, b ports.NodeBinding) error {
	return s.tx(ctx, true, true, func(tx pgx.Tx) error {
		var instance *ports.InstanceID
		var raw json.RawMessage
		if err := tx.QueryRow(ctx, "SELECT instance_id,capabilities FROM ato_cluster.nodes WHERE node_id=$1", b.Node).
			Scan(&instance, &raw); err != nil {
			return err
		}
		if b.Cluster != s.Cluster || instance == nil || *instance != b.Instance || b.Instance == "" {
			return record.Error(ports.ErrNodeIdentityMismatch)
		}
		var d struct {
			Protocol int `json:"protocol"`
		}
		if len(raw) > 0 && json.Unmarshal(raw, &d) != nil {
			return record.Error(ports.ErrStateCorrupt)
		}
		if d.Protocol != nodeProtocol {
			return record.Error(ports.ErrUnsupportedVersion)
		}
		return nil
	})
}
