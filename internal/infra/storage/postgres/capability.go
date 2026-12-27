package postgres

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

const nodeProtocol = 2

type nodeCapabilityDocument struct {
	RepositoryStates []ports.RepositoryState `json:"ato_repository_states"`
	Protocol         int                     `json:"protocol"`
	Report           json.RawMessage         `json:"ato_capability_witness_v1"`
	At               *time.Time              `json:"ato_observed_at"`
	Ready            *bool                   `json:"ato_runtime_ready"`
	Runtime          *struct {
		Role     string `json:"role"`
		Version  string `json:"version"`
		Schema   int    `json:"schema_version"`
		Handover int    `json:"handover_protocol"`
		Policy   string `json:"execution_policy"`
	} `json:"runtime"`
}

func applyNodeCapabilities(o *ports.NodeObservation, raw json.RawMessage) error {
	var d nodeCapabilityDocument
	if len(raw) != 0 && json.Unmarshal(raw, &d) != nil {
		return record.Error(ports.ErrStateCorrupt)
	}
	if d.Protocol == nodeProtocol {
		o.RepositoryStates = d.RepositoryStates
	}
	if d.At != nil {
		o.ObservedAt = d.At
	}
	if d.Protocol == nodeProtocol && len(d.Report) != 0 {
		var report ports.DoctorReport
		// A field from another capability version cannot vouch for this wire.
		if json.Unmarshal(d.Report, &report) == nil {
			o.Capabilities = record.PublicCapabilities(report, o.Binding)
		}

	}
	if !o.Current {
		o.Capabilities.Witnesses = nil
	}
	if r := d.Runtime; r != nil {
		b := o.Binding
		o.Runtime = &ports.RuntimeInstance{Binding: &b, ObservedAt: o.ObservedAt, Current: o.Current, State: o.State,
			Declaration: ports.RuntimeDeclaration{Role: r.Role, Version: r.Version, Schema: r.Schema, Handover: r.Handover, Policy: r.Policy}}
	}
	switch {
	case d.Protocol != nodeProtocol:
		reason := ports.ErrUnsupportedVersion
		o.Error = &reason
	case o.Capacity <= 0:
		reason := ports.ErrNodeUnavailable
		o.Error = &reason
	case d.Ready != nil && !*d.Ready:
		o.State = ports.ObservationUnknown
		if o.Runtime != nil {
			o.Runtime.State = o.State
		}
	default:
		o.Ready = o.Current && o.Binding.Instance != "" && o.Capacity > 0
	}
	return nil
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
