package cluster

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type RemoteBackend struct {
	Authority ports.ParentAuthority
	Inventory interface {
		NodeInventory(context.Context) ([]ports.NodeObservation, error)
	}
	Nodes          ports.NodeRPC
	Timeout        time.Duration
	Renew          func(context.Context, ports.TaskLease) error
	HostCheckGrant checkGrant
}

var _ ports.ChildBackend = RemoteBackend{}
var _ ports.ParentIntegration = RemoteBackend{}

func (r RemoteBackend) callContext(ctx context.Context, ex ports.ChildExecution) (context.Context, context.CancelFunc, error) {
	if r.Timeout <= 0 {
		return nil, nil, contract.Error(ports.ErrUsage, nil)
	}
	if r.Renew != nil && ex.Control.Owner != "" {
		if err := r.Renew(ctx, ports.TaskLease{TaskID: ex.Parent, Owner: ex.Control.Owner, Epoch: ex.Control.Fence}); err != nil {
			return nil, nil, err
		}
	}
	c, cancel := context.WithTimeout(ctx, r.Timeout)
	return c, cancel, nil
}

func (r RemoteBackend) placement(ctx context.Context, ex ports.ChildExecution, integration bool) (ports.ParentSnapshot, ports.NodeBinding, error) {
	p, err := r.Authority.Parent(ctx, ex.Parent)
	if err != nil {
		return p, ports.NodeBinding{}, err
	}
	ch, err := childSnapshot(p, ex.Child.Task.ChildName)
	if err != nil {
		return p, ports.NodeBinding{}, err
	}
	if p.Epoch != ex.Control.ControlEpoch || ch.Generation != ex.Child.Generation || ch.Task.ID != ex.Child.Task.ID ||
		!record.Equal(ch.RunID, ex.Child.RunID) || (ch.Manifest == nil) != (ex.Child.Manifest == nil) ||
		ch.Manifest != nil && ch.Manifest.Digest != ex.Manifest.Digest {
		return p, ports.NodeBinding{}, contract.Error(ports.ErrStaleRequest, &p.Task.ID)
	}
	id, err := site(p, ch.Task.ChildName, integration)
	if err != nil {
		return p, ports.NodeBinding{}, err
	}
	node, err := r.node(ctx, id)
	return p, node.Binding, err
}

func (r RemoteBackend) node(ctx context.Context, id ports.NodeID) (ports.NodeObservation, error) {
	nodes, err := r.Inventory.NodeInventory(ctx)
	if err != nil {
		return ports.NodeObservation{}, err
	}
	for _, n := range nodes {
		if n.Binding.Node == id && n.Binding.Instance != "" {
			if n.Error != nil && *n.Error == ports.ErrUnsupportedVersion {
				return ports.NodeObservation{}, contract.Error(*n.Error, nil)
			}
			return n, nil
		}
	}
	return ports.NodeObservation{}, contract.Error(ports.ErrNodeUnavailable, nil)
}

func (r RemoteBackend) PrepareChild(ctx context.Context, ex ports.ChildExecution) (ports.IntegrationManifest, error) {
	return r.Integrate(ctx, ex)
}

func (r RemoteBackend) LaunchChild(ctx context.Context, ex ports.ChildExecution, kind ports.RunKind) (ports.RunID, error) {
	p, node, err := r.placement(ctx, ex, false)
	if err != nil {
		return "", err
	}
	if ex.Child.Task.Kind == ports.FinalTask && p.Definition.Integration != nil && *p.Definition.Integration != node.Node {
		if err = r.transfer(ctx, p, ex, IntegrationSource, node); err != nil {
			return "", err
		}
	}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return "", err
	}
	defer cancel()
	if err := r.trackLifecycleMember(c, ex.Control, node); err != nil {
		return "", err
	}
	if d := parent.LatestMemberHead(p, ex.Child.Task.ChildName); d != nil {
		rpc, ok := r.Nodes.(memberLaunchRPC)
		if !ok || d.Head.Location.Site.Node != node {
			return "", contract.Error(ports.ErrUnsupportedCapability, &ex.Child.Task.ID)
		}
		return rpc.LaunchSuccessorMember(c, node, ex.Control, kind)
	}
	if kind == ports.RunResume || kind == ports.RunRecheck {
		return r.Nodes.ResumeChild(c, node, ex.Control)
	}
	if kind == ports.RunInitial {
		return r.Nodes.SubmitChild(c, node, ex.Control)
	}
	return "", contract.Error(ports.ErrUsage, &ex.Child.Task.ID)
}

func (r RemoteBackend) QueryChild(ctx context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	_, node, err := r.placement(ctx, ex, false)
	if err != nil {
		return ports.ChildReport{}, err
	}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return ports.ChildReport{}, err
	}
	defer cancel()
	report, err := r.Nodes.QueryChild(c, node, ex.Control)
	if err != nil || report.Run == nil || report.Run.Reason == nil || *report.Run.Reason != ports.ErrHostCheckHandoffPending {
		return report, err
	}
	rpc, ok := r.Nodes.(hostCheckRPC)
	if !ok {
		return report, nil
	}
	out, err := rpc.HostCheck(c, node, hostCheckRequest{Operation: "inspect", Fence: &hostCheckFence{Member: &ex.Control}})
	if err != nil || out.Recovery == "" || out.Key.Task != ex.Child.Task.ID || out.Key.Run != report.Run.Binding.RunID {
		// A first observation can precede the parent's run checkpoint.
		// HostCheckInput will retry under the newly recorded run fence.
		return report, nil
	}
	fields, err := record.Decode[record.Object](string(report.Document))
	if err != nil || fields == nil {
		return report, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
	}
	reason := ports.ErrExecutionUnknown
	run := *report.Run
	run.Reason = &reason
	report.Run, report.State, report.HostCheck = &run, "blocked", hostCheckRecoveryGuidance(out.Key, out.Recovery)
	if err = fields.Set("error", reason); err != nil {
		return report, err
	}
	if err = fields.Set("next_step", report.HostCheck.Next); err != nil {
		return report, err
	}
	report.Document, err = json.Marshal(fields)
	return report, err
}

func (r RemoteBackend) StopChild(ctx context.Context, ex ports.ChildExecution) error {
	_, node, err := r.placement(ctx, ex, false)
	if err != nil {
		return err
	}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return err
	}
	defer cancel()
	return r.Nodes.StopChild(c, node, ex.Control)
}

func (r RemoteBackend) SyncChildInputs(ctx context.Context, ex ports.ChildExecution) error {
	p, node, err := r.placement(ctx, ex, false)
	if err != nil {
		return err
	}
	// The launch RPC persists the authoritative prefix under the node's
	// launch fence. The live-input RPC requires a current, running member.
	if ex.Child.State == "reserved" || ex.Child.State == "preparing" {
		if ex.Child.Task.Kind == ports.FinalTask && p.Definition.Integration != nil && *p.Definition.Integration != node.Node {
			return r.transfer(ctx, p, ex, IntegrationSource, node)
		}
		return nil
	}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return err
	}
	defer cancel()
	if d := parent.LatestMemberHead(p, ex.Child.Task.ChildName); d != nil {
		rpc, ok := r.Nodes.(memberLaunchRPC)
		if !ok || d.Head.Location.Site.Node != node {
			return contract.Error(ports.ErrUnsupportedCapability, &ex.Child.Task.ID)
		}
		return rpc.SyncSuccessorMember(c, node, ex.Control)
	}
	return r.Nodes.SyncChildInput(c, node, ex.Control)
}

func (r RemoteBackend) Evidence(ctx context.Context, ex ports.ChildExecution, request ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	preview := request.Operation == ports.OpEvidence && request.Evidence != nil && request.Evidence.Section != nil && *request.Evidence.Section == ports.EvidenceMergePreview
	_, node, err := r.placement(ctx, ex, preview)
	if err != nil {
		return ports.NodeEvidence{}, err
	}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return ports.NodeEvidence{}, err
	}
	defer cancel()
	data, err := r.Nodes.ChildEvidence(c, node, ex.Control, request)
	if err == nil {
		filterRunEnvironment(&data, node, ex.Child.Task.ID, &ex.Child.Generation, environmentRun(request, ex.Child.RunID))
	}
	if offlineTimeline(err, request) {
		return timelineUnavailable(ctx, r.Inventory.NodeInventory, ex.Child.Task, node, request), nil
	}
	return data, err
}

func (r RemoteBackend) ExportChild(ctx context.Context, ex ports.ChildExecution) (ports.DependencyProduct, error) {
	_, node, err := r.placement(ctx, ex, false)
	if err != nil {
		return ports.DependencyProduct{}, err
	}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return ports.DependencyProduct{}, err
	}
	defer cancel()
	return r.Nodes.ExportChild(c, node, ex.Control)
}

func (r RemoteBackend) Integrate(ctx context.Context, ex ports.ChildExecution) (ports.IntegrationManifest, error) {
	p, node, err := r.placement(ctx, ex, true)
	if err != nil {
		return ports.IntegrationManifest{}, err
	}
	for _, dep := range ex.Manifest.Dependencies {
		if err = r.transfer(ctx, p, ex, dep.ChildName, node); err != nil {
			return ports.IntegrationManifest{}, err
		}
	}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return ports.IntegrationManifest{}, err
	}
	defer cancel()
	return r.Nodes.IntegrateChild(c, node, ex.Control)
}

type parentCommandIDKey struct{}

func withParentCommand(ctx context.Context, id ports.CommandID) context.Context {
	return context.WithValue(ctx, parentCommandIDKey{}, id)
}

func (r RemoteBackend) ResolveIntegration(ctx context.Context, ex ports.ChildExecution, _ ports.GitOID) (ports.IntegrationManifest, error) {
	id, _ := ctx.Value(parentCommandIDKey{}).(ports.CommandID)
	if id == "" {
		return ports.IntegrationManifest{}, contract.Error(ports.ErrRequestUnresolved, &ex.Child.Task.ID)
	}
	_, node, err := r.placement(ctx, ex, true)
	if err != nil {
		return ports.IntegrationManifest{}, err
	}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return ports.IntegrationManifest{}, err
	}
	defer cancel()
	return r.Nodes.ResolveChild(c, node, ex.Control, id)
}

func (r RemoteBackend) transfer(ctx context.Context, p ports.ParentSnapshot, ex ports.ChildExecution, source string, destination ports.NodeBinding) error {
	b, sourceID, err := expectedBundle(p, ex, source)
	if err != nil {
		return err
	}
	if sourceID == destination.Node {
		return nil
	}
	sourceNode, err := r.node(ctx, sourceID)
	if err != nil {
		return err
	}
	req := ports.BundleReadRequest{Fence: ex.Control, Source: source, BundleID: b.ID}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return err
	}
	status, err := r.Nodes.BundleStatus(c, destination, req)
	cancel()
	if err != nil {
		return err
	}
	if status.Published {
		return nil
	}
	if status.NextOffset == nil || *status.NextOffset < 0 || *status.NextOffset > b.Bytes {
		return invalidBundle()
	}
	offset := *status.NextOffset
	for offset < b.Bytes || b.Bytes == 0 {
		req.Offset = offset
		c, cancel, err = r.callContext(ctx, ex)
		if err != nil {
			return err
		}
		part, err := r.Nodes.ReadBundle(c, sourceNode.Binding, req)
		cancel()
		if err != nil {
			return err
		}
		next := offset + int64(len(part.Data))
		if part.Offset != offset || len(part.Data) > BundleChunkBytes || next > b.Bytes || contract.SHA256(part.Data) != part.Digest ||
			next < b.Bytes && (part.NextOffset == nil || *part.NextOffset != next || next == offset) ||
			next == b.Bytes && part.NextOffset != nil {
			return invalidBundle()
		}
		c, cancel, err = r.callContext(ctx, ex)
		if err != nil {
			return err
		}
		got, err := r.Nodes.ReceiveBundle(c, destination, ports.BundleReceiveRequest{BundleReadRequest: req, Chunk: part})
		cancel()
		if err != nil {
			return err
		}
		if got.Published {
			return nil
		}
		if got.NextOffset == nil || *got.NextOffset < next || *got.NextOffset > b.Bytes {
			return invalidBundle()
		}
		offset = *got.NextOffset
		if offset == b.Bytes {
			break
		}
	}
	c, cancel, err = r.callContext(ctx, ex)
	if err != nil {
		return err
	}
	defer cancel()
	status, err = r.Nodes.PublishBundle(c, destination, req)
	if err != nil {
		return err
	}
	if !status.Published {
		return invalidBundle()
	}
	return nil
}

func (r RemoteBackend) HostCheckInput(ctx context.Context, ex ports.ChildExecution) (*ports.HostCheckInputDraft, error) {
	rpc, ok := r.Nodes.(hostCheckRPC)
	if !ok || r.HostCheckGrant == nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, &ex.Child.Task.ID)
	}
	p, source, err := r.placement(ctx, ex, false)
	if err != nil {
		return nil, err
	}
	if p.Stop {
		return nil, contract.Error(ports.ErrStopped, &ex.Child.Task.ID)
	}
	c, cancel, err := r.callContext(ctx, ex)
	if err != nil {
		return nil, err
	}
	defer cancel()
	nodes, err := r.Inventory.NodeInventory(c)
	if err != nil {
		return nil, err
	}
	grant := func(owner ports.PrincipalID, node ports.NodeID, repo ports.RepoAlias) bool {
		frozen, exists := p.Definition.NodeRepositories[node]
		return exists && frozen.Alias == repo && r.HostCheckGrant(owner, node, repo)
	}
	if ex.Child.RunID == nil {
		return nil, contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	target := hostCheckTarget{Spec: ex.Frozen, Task: ex.Child.Task.ID, Run: *ex.Child.RunID,
		Generation: &ex.Control.Generation, ControlEpoch: &ex.Control.ControlEpoch}
	claims, _ := r.Authority.(hostCheckClaimRecorder)
	out, err := driveHostCheck(c, rpc, nodes, grant, source, p.Task.Owner, target, hostCheckFence{Member: &ex.Control}, claims)
	if err == nil && out.Input != nil && (out.Key.Task != ex.Child.Task.ID || ex.Child.RunID == nil || out.Key.Run != *ex.Child.RunID) {
		return nil, contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	return out.Input, err
}
