package cluster

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

// HeartbeatAuthority is implemented by the existing PostgreSQL store. Initial
// registration additionally proves the configured controller token digest.
type HeartbeatAuthority interface {
	RecordNodeHeartbeat(context.Context, ports.NodeObservation) error
	BindNodeHeartbeat(context.Context, ports.NodeObservation, []ports.Repository, ports.SHA256) error
}

// NodeObserver combines recorded runtime facts and explicitly collected local
// diagnostics. Health does not call a provider or run a diagnostic probe.
type CapabilityStore interface {
	CapabilityWitnesses(context.Context, ports.NodeBinding) ([]ports.CapabilityWitness, error)
}

type NodeObserver struct {
	RepositoryStates func(context.Context) []ports.RepositoryState
	Binding          ports.NodeBinding
	Aliases          []ports.RepoAlias
	Capacity         int
	Runtime          func(context.Context) (ports.RuntimeInstance, error)
	Capabilities     func(context.Context) (ports.DoctorReport, error)
	Witnesses        CapabilityStore
	WorkerReceipts   func(context.Context, ports.NodeBinding) ([]ports.WorkerDiagnosticReceipt, error)
}

func (o NodeObserver) Observe(ctx context.Context) (ports.NodeObservation, error) {
	v := ports.NodeObservation{Binding: o.Binding, Capacity: o.Capacity, Repositories: slices.Clone(o.Aliases), State: ports.ObservationUnknown}
	if o.Runtime == nil || o.Capabilities == nil {
		return v, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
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
	if o.Witnesses != nil {
		report.Witnesses, err = o.Witnesses.CapabilityWitnesses(ctx, o.Binding)
		if err != nil {
			return v, err
		}
	}
	if o.WorkerReceipts != nil {
		readCtx, cancel := context.WithTimeout(ctx, time.Second)
		receipts, readErr := o.WorkerReceipts(readCtx, o.Binding)
		cancel()
		if readErr == nil {
			report.WorkerReceipts = receipts
		}
	}
	v.Capabilities = record.PublicCapabilities(report, o.Binding)
	if o.RepositoryStates != nil {
		v.RepositoryStates = o.RepositoryStates(ctx)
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

// RecordHeartbeat publishes the same sanitized, durable observation that
// serves node health. Registration still uses the configured token binding.
func (n *Node) RecordHeartbeat(ctx context.Context, authority HeartbeatAuthority) error {
	view, err := n.Health(ctx, n.Binding)
	if err != nil {
		return err
	}
	if n.BoardObservations == nil {
		return authority.RecordNodeHeartbeat(ctx, view)
	}
	// Keep the heartbeat usable if reading a local summary fails. Retry the
	// same page on the next tick after either kind of error.
	n.boardMu.Lock()
	defer n.boardMu.Unlock()
	samples, readErr := n.BoardObservations(ctx, n.boardAfter)
	if readErr == nil {
		view.Board = samples
	}
	if err = authority.RecordNodeHeartbeat(ctx, view); err != nil {
		return err
	}
	if readErr == nil {
		n.boardAfter = ""
		if len(samples) == ports.BoardObservationBatchSize {
			n.boardAfter = samples[len(samples)-1].TaskID
		}
	}
	return readErr
}
