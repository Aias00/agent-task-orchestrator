package record

import (
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"slices"
	"time"
)

const NodeProtocol = 2

type NodeCapabilityDocument struct {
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

func ApplyNodeCapabilities(o *ports.NodeObservation, raw json.RawMessage) error {
	var d NodeCapabilityDocument
	if len(raw) != 0 && json.Unmarshal(raw, &d) != nil {
		return Error(ports.ErrStateCorrupt)
	}
	if d.Protocol == NodeProtocol {
		o.RepositoryStates = d.RepositoryStates
	}
	if d.At != nil {
		o.ObservedAt = d.At
	}
	if d.Protocol == NodeProtocol && len(d.Report) != 0 {
		var report ports.DoctorReport
		// A field from another capability version cannot vouch for this wire.
		if json.Unmarshal(d.Report, &report) == nil {
			o.Capabilities = PublicCapabilities(report, o.Binding)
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
	case d.Protocol != NodeProtocol:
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

func HeartbeatDocument(o ports.NodeObservation) (string, error) {
	if o.ObservedAt == nil || o.ObservedAt.IsZero() {
		return "", Error(ports.ErrInvalidEvidence)
	}
	seen := map[ports.RepoAlias]bool{}
	for _, state := range o.RepositoryStates {
		if state.BaseFetch != nil && !state.BaseFetch.ValidAt(state.ObservedAt) || seen[state.Alias] || !slices.Contains(o.Repositories, state.Alias) ||
			state.HeadCommit != "" && !contract.ValidOID(state.HeadCommit) ||
			state.RemoteHeadCommit != "" && !contract.ValidOID(state.RemoteHeadCommit) ||
			state.Error != "" && state.Error != ports.ErrBaseCommitUnavailable && state.Error != ports.ErrInvalidRepo ||
			state.ObservedAt.IsZero() || state.ObservedAt.After(*o.ObservedAt) {
			return "", Error(ports.ErrInvalidEvidence)
		}
		seen[state.Alias] = true
	}
	for _, w := range o.Capabilities.Witnesses {
		if !BoundCapability(w, o.Binding) || !slices.Contains(o.Repositories, w.Binding.Task.Repository.Alias) || w.At.After(*o.ObservedAt) {
			return "", Error(ports.ErrBindingChanged)
		}
	}
	object := map[string]any{"protocol": NodeProtocol, "ato_capability_witness_v1": PublicCapabilities(o.Capabilities, o.Binding),
		"ato_repository_states": o.RepositoryStates, "ato_runtime_ready": nil, "runtime": nil}
	if o.Runtime != nil {
		if o.Runtime.Binding == nil || *o.Runtime.Binding != o.Binding {
			return "", Error(ports.ErrBindingChanged)
		}
		object["ato_runtime_ready"] = o.Ready && o.Current
		r := o.Runtime.Declaration
		object["runtime"] = map[string]any{"role": r.Role, "version": r.Version, "schema_version": r.Schema, "handover_protocol": r.Handover,
			"execution_policy": r.Policy}
	}
	return JSON(object)
}
