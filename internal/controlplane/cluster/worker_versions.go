package cluster

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type nodeWorkerVersions interface {
	Cached() ports.DoctorReport
	Refresh(context.Context) (ports.DoctorReport, error)
	Preview(context.Context, ports.NodeBinding, ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error)
	Upgrade(context.Context, ports.NodeBinding, ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error)
	Status(ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error)
	RemoteEnabled() bool
}

type workerVersionRPC interface {
	RefreshWorkerVersions(context.Context, ports.NodeBinding) (ports.WorkerVersionInventory, error)
	ManageWorkerVersion(context.Context, ports.NodeBinding, ports.Operation, ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error)
}

type workerRequestAuthority interface {
	ReserveWorkerVersion(context.Context, ports.RequestIntent, ports.NodeBinding) (*ports.WorkerVersionReceipt, error)
	FinishWorkerVersion(context.Context, ports.RequestIntent, ports.WorkerVersionReceipt) error
	ReadWorkerVersion(context.Context, ports.Caller, ports.NodeID, ports.RequestKey) (*ports.WorkerVersionReceipt, error)
	WithWorkerVersionMaintenance(context.Context, ports.RequestIntent, ports.NodeBinding, func(context.Context) error) error
}

type workerRefresh struct {
	done   chan struct{}
	report ports.DoctorReport
	err    error
}

func (n *Node) workerEvidenceExpired() bool {
	if n.WorkerVersions == nil {
		return false
	}
	report := n.WorkerVersions.Cached()
	now := time.Now()
	expired := func(f ports.WorkerDiagnosticFact) bool { return f.ExpiresAt != nil && !now.Before(*f.ExpiresAt) }
	if report.WorktreeStorage != nil && expired(*report.WorktreeStorage) {
		return true
	}
	for _, worker := range report.WorkerDiagnostics {
		if expired(worker.Installation) || expired(worker.Preflight) {
			return true
		}
		for _, mode := range worker.Sandbox {
			if expired(mode.Fact) {
				return true
			}
		}
	}
	return false
}

// Only a caller with a bound, authorized command may initiate a dispatch
// refresh. Never wait on the probe while holding an authority transaction.
func (n *Node) refreshWorkers(ctx context.Context, onlyExpired bool) (ports.DoctorReport, error) {
	if err := ctx.Err(); err != nil {
		return ports.DoctorReport{}, err
	}
	n.workerRefreshMu.Lock()
	if pending := n.workerRefresh; pending != nil {
		n.workerRefreshMu.Unlock()
		select {
		case <-ctx.Done():
			return ports.DoctorReport{}, ctx.Err()
		case <-pending.done:
			return pending.report, pending.err
		}
	}
	if onlyExpired && !n.workerEvidenceExpired() {
		n.workerRefreshMu.Unlock()
		return ports.DoctorReport{}, nil
	}
	pending := &workerRefresh{done: make(chan struct{})}
	n.workerRefresh = pending
	n.workerRefreshMu.Unlock()
	call, cancel := context.WithTimeout(ctx, ports.WorkerVersionProbeTimeout)
	defer cancel()
	pending.report, pending.err = n.WorkerVersions.Refresh(call)
	n.workerRefreshMu.Lock()
	n.workerRefresh = nil
	close(pending.done)
	n.workerRefreshMu.Unlock()
	return pending.report, pending.err
}

// The inventory is advisory. A failed probe leaves previous evidence expired.
// Existing placement and launch checks remain authoritative.
func (n *Node) refreshBeforeDispatch(ctx context.Context) error {
	if n.workerEvidenceExpired() {
		_, _ = n.refreshWorkers(ctx, true)
	}
	return ctx.Err()
}

func (n *Node) RefreshWorkerVersions(ctx context.Context, binding ports.NodeBinding, _ struct{}) (ports.WorkerVersionInventory, error) {
	if err := n.verifyBinding(binding, false); err != nil {
		return ports.WorkerVersionInventory{}, err
	}
	if n.WorkerVersions == nil {
		return ports.WorkerVersionInventory{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	ctx, cancel := context.WithTimeout(ctx, ports.WorkerVersionProbeTimeout)
	defer cancel()
	report, err := n.refreshWorkers(ctx, false)
	return contract.WorkerInventory(binding, true, report.WorkerDiagnostics, time.Now()), err
}

func (n *Node) manageWorkerVersion(ctx context.Context, b ports.NodeBinding, op ports.Operation, q ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error) {
	var out ports.WorkerVersionReceipt
	if err := n.verifyBinding(b, false); err != nil {
		return out, err
	}
	if err := contract.ValidateWorkerVersionRequest(op, q); err != nil {
		return out, err
	}
	if !contract.ValidAlias(string(q.Owner)) {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if n.WorkerVersions == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	switch op {
	case ports.OpWorkerVersionPreview:
		call, cancel := context.WithTimeout(ctx, ports.WorkerVersionPreviewTimeout)
		defer cancel()
		out, err := n.WorkerVersions.Preview(call, b, q)
		if err == nil && out.Result == "preview" && !n.WorkerVersions.RemoteEnabled() {
			out.Result, out.Stage = "rejected", "remote_disabled"
		}
		return out, err
	case ports.OpWorkerVersionUpgrade:
		if !n.WorkerVersions.RemoteEnabled() {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		call, cancel := context.WithTimeout(ctx, ports.WorkerVersionWorkTimeout)
		defer cancel()
		return n.WorkerVersions.Upgrade(call, b, q)
	default:
		return n.WorkerVersions.Status(q)
	}
}

func (c RPCClient) RefreshWorkerVersions(ctx context.Context, b ports.NodeBinding) (ports.WorkerVersionInventory, error) {
	return callRPC[ports.WorkerVersionInventory](c, ctx, b, "worker_versions", struct{}{})
}

func (c RPCClient) ManageWorkerVersion(ctx context.Context, b ports.NodeBinding, op ports.Operation, q ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error) {
	return callRPC[ports.WorkerVersionReceipt](c, ctx, b, string(op), q)
}

func (s Service) WorkerVersions(ctx context.Context, caller ports.Caller, node ports.NodeID, refresh bool) ([]ports.WorkerVersionInventory, error) {
	const op = ports.OpWorkerVersions
	if _, err := s.authorize(ctx, caller, op, nil, nil, nil); err != nil {
		return nil, err
	}
	if (node != "" && !contract.ValidAlias(string(node))) || refresh && node == "" {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	if refresh {
		if _, err := s.authorize(ctx, caller, op, nil, nil, &node); err != nil {
			return nil, err
		}
		rpc, ok := s.NodesRPC.(workerVersionRPC)
		if !ok {
			return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		row, err := (RemoteBackend{Inventory: s.Authority}).node(ctx, node)
		if err != nil {
			return nil, err
		}
		if !row.Current {
			return nil, contract.Error(ports.ErrNodeUnavailable, nil)
		}
		call, cancel := context.WithTimeout(ctx, ports.WorkerVersionProbeTimeout)
		defer cancel()
		view, err := rpc.RefreshWorkerVersions(call, row.Binding)
		if err != nil {
			return nil, err
		}
		if view.Node != row.Binding {
			return nil, contract.Error(ports.ErrNodeIdentityMismatch, nil)
		}
		return []ports.WorkerVersionInventory{contract.WorkerInventory(view.Node, true, view.Workers, time.Now())}, nil
	}
	rows, err := s.Authority.NodeInventory(ctx)
	if err != nil {
		return nil, err
	}
	var visible map[ports.NodeID]bool
	if grants, ok := s.Auth.(Grants); ok {
		visible, err = grants.workerVisibility(ctx, caller.Principal)
		if err != nil {
			return nil, err
		}
	}
	out := []ports.WorkerVersionInventory{}
	for _, row := range rows {
		if node != "" && row.Binding.Node != node {
			continue
		}
		if visible != nil && !visible[row.Binding.Node] {
			continue
		}
		if visible == nil {
			if _, err := s.authorize(ctx, caller, op, nil, nil, &row.Binding.Node); err != nil {
				if missing(err) || errorCode(err) == ports.ErrForbidden {
					continue
				}
				return nil, err
			}
		}
		out = append(out, contract.WorkerInventory(row.Binding, row.Current, row.Capabilities.WorkerDiagnostics, time.Now()))
	}
	if node != "" && len(out) == 0 {
		return nil, contract.Error(ports.ErrNotFound, nil)
	}
	return out, nil
}

func (s Service) ManageWorkerVersion(ctx context.Context, caller ports.Caller, op ports.Operation, id ports.NodeID, q ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error) {
	var out ports.WorkerVersionReceipt
	if !contract.ValidAlias(string(id)) {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if err := contract.ValidateWorkerVersionRequest(op, q); err != nil {
		return out, err
	}
	if _, err := s.authorize(ctx, caller, op, nil, nil, &id); err != nil {
		return out, err
	}
	for _, secret := range s.protectedValues() {
		if secret != "" && (contains(q.Version, secret) || contains(string(q.Key), secret)) {
			return out, contract.Error(ports.ErrUsage, nil)
		}
	}
	if op == ports.OpWorkerVersionStatus {
		if store, ok := s.Authority.(workerRequestAuthority); ok {
			prior, err := store.ReadWorkerVersion(ctx, caller, id, q.Key)
			if err != nil {
				return out, err
			}
			if prior != nil {
				return contract.PublicWorkerVersionReceipt(*prior)
			}
		}
	}
	rpc, ok := s.NodesRPC.(workerVersionRPC)
	if !ok {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	node, err := (RemoteBackend{Inventory: s.Authority}).node(ctx, id)
	if err != nil {
		return out, err
	}
	q.Owner = caller.Principal
	timeout := 15 * time.Second
	switch op {
	case ports.OpWorkerVersionPreview:
		timeout = ports.WorkerVersionPreviewTimeout
	case ports.OpWorkerVersionUpgrade:
		timeout = ports.WorkerVersionOperationTimeout
	}
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var store workerRequestAuthority
	var intent ports.RequestIntent
	if op == ports.OpWorkerVersionUpgrade {
		store, ok = s.Authority.(workerRequestAuthority)
		if !ok {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		intent, err = s.request(caller, op, &q.Key, nil, map[string]any{"node": id, "provider": q.Provider, "version": q.Version, "confirm": q.Confirm})
		if err != nil {
			return out, err
		}
		contract.NoteIntent(ctx, intent)
		prior, err := store.ReserveWorkerVersion(call, intent, node.Binding)
		if err != nil {
			return out, err
		}
		if prior != nil {
			return contract.PublicWorkerVersionReceipt(*prior)
		}
	}
	if !node.Current {
		return out, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	dispatch := func(ctx context.Context) error {
		var rpcErr error
		out, rpcErr = rpc.ManageWorkerVersion(ctx, node.Binding, op, q)
		return rpcErr
	}
	if store == nil {
		err = dispatch(call)
	} else {
		err = store.WithWorkerVersionMaintenance(call, intent, node.Binding, dispatch)
	}
	if err != nil {
		return ports.WorkerVersionReceipt{}, err
	}
	if out.Node.Cluster != node.Binding.Cluster || out.Node.Node != id || out.Node.Instance == "" ||
		op != ports.OpWorkerVersionStatus && (out.Node != node.Binding || out.Provider != q.Provider || out.Target != q.Version) {
		return ports.WorkerVersionReceipt{}, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	out, err = contract.PublicWorkerVersionReceipt(out)
	if err != nil {
		return out, err
	}
	if store != nil {
		err = store.FinishWorkerVersion(call, intent, out)
	}
	return out, err
}
