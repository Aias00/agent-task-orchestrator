package cluster

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// HeartbeatAuthority is implemented by the existing PostgreSQL store. Initial
// registration additionally proves the configured controller token digest.
type HeartbeatAuthority interface {
	RecordNodeHeartbeat(context.Context, ports.NodeObservation) error
	BindNodeHeartbeat(context.Context, ports.NodeObservation, []ports.Repository, ports.SHA256) error
}

// NodeObserver combines recorded runtime facts and explicitly collected local
// diagnostics. Health does not call a provider or run a diagnostic probe.
type NodeObserver struct {
	Binding      ports.NodeBinding
	Aliases      []ports.RepoAlias
	Capacity     int
	Runtime      func(context.Context) (ports.RuntimeInstance, error)
	Capabilities func(context.Context) (ports.DoctorReport, error)
}

func (o NodeObserver) Observe(ctx context.Context) (ports.NodeObservation, error) {
	v := ports.NodeObservation{Binding: o.Binding, Capacity: o.Capacity, Repositories: slices.Clone(o.Aliases), State: ports.ObservationUnknown}
	r, err := o.Runtime(ctx)
	if err != nil {
		return v, err
	}
	if r.Binding == nil || *r.Binding != o.Binding {
		return v, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	if r.Declaration.Policy != ports.ObserverOnly || r.Declaration.Handover != ports.RuntimeHandoverVersion {
		return v, contract.Error(ports.ErrRuntimeHandoverIncompatible, nil)
	}
	report, err := o.Capabilities(ctx)
	if err != nil {
		return v, err
	}
	v.Capabilities.Declarations = append(v.Capabilities.Declarations, report.Declarations...)
	for _, d := range report.Diagnostics {
		// Installation paths and free-form diagnostic details stay on the node.
		d.Path = nil
		d.Detail = ""
		v.Capabilities.Diagnostics = append(v.Capabilities.Diagnostics, d)
	}
	for _, w := range report.Witnesses {
		if w.Node == nil || *w.Node != o.Binding || w.Binding.Task.Node == nil || *w.Binding.Task.Node != o.Binding ||
			w.Binding.Task.ID == "" || w.Binding.RunID == "" || w.Binding.Attempt < 1 || w.Ref.TaskID != w.Binding.Task.ID ||
			w.Ref.RunID == nil || *w.Ref.RunID != w.Binding.RunID || w.Ref.SourceInstance != o.Binding.Instance ||
			w.Declaration.Protocol == "" || w.At.IsZero() || w.State != ports.ObservationWitnessed {
			continue
		}
		// Native thread and turn identifiers are retained in the execution-host
		// evidence path. The heartbeat carries only the associated run and event.
		w.Native = nil
		v.Capabilities.Witnesses = append(v.Capabilities.Witnesses, w)
	}
	now := time.Now().UTC()
	v.ObservedAt, v.Runtime, v.Current = &now, &r, r.Current
	v.Ready = r.Current && r.State == ports.ObservationWitnessed
	v.State = r.State
	return v, nil
}

func (o NodeObserver) Bind(ctx context.Context, a HeartbeatAuthority, repos map[ports.RepoAlias]ports.Repository, token string) error {
	if token == "" {
		return contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	v, err := o.Observe(ctx)
	if err != nil {
		return err
	}
	bindings := make([]ports.Repository, 0, len(v.Repositories))
	for _, alias := range v.Repositories {
		repo, ok := repos[alias]
		if !ok || repo.Alias != alias {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
		bindings = append(bindings, repo)
	}
	return a.BindNodeHeartbeat(ctx, v, bindings, contract.SHA256([]byte(token)))
}

func (o NodeObserver) Heartbeat(ctx context.Context, a HeartbeatAuthority) error {
	v, err := o.Observe(ctx)
	if err != nil {
		return err
	}
	return a.RecordNodeHeartbeat(ctx, v)
}
