package cluster

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type checkGrant func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool

// driveHostCheck is called by the original scheduler under its current
// task/member fence. Each poll renews a worker at the check site only after
// verifying the originating placement, run, and current input at the source.
func driveHostCheck(ctx context.Context, rpc hostCheckRPC, inventory []ports.NodeObservation, grant checkGrant,
	source ports.NodeBinding, owner ports.PrincipalID, repo ports.RepoAlias, f hostCheckFence) (hostCheckResponse, error) {
	out, err := rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "inspect", Fence: &f})
	if err != nil {
		return out, err
	}
	authorized := func(site ports.NodeBinding) bool {
		if grant == nil || !grant(owner, site.Node, repo) || site.Cluster != source.Cluster {
			return false
		}
		return slices.ContainsFunc(inventory, func(n ports.NodeObservation) bool {
			return n.Binding == site && n.Current && n.Ready && slices.Contains(n.Repositories, repo)
		})
	}
	switch out.State {
	case ports.HostHandoffReceived, ports.HostHandoffImported:
		if out.Input != nil && (grant == nil || !grant(owner, out.Key.Site.Node, repo)) {
			return out, contract.Error(ports.ErrForbidden, &out.Key.Task)
		}
	case ports.HostHandoffPending:
		var sites []ports.NodeBinding
		if authorized(source) {
			sites = append(sites, source)
		}
		for _, node := range inventory {
			if node.Binding != source && authorized(node.Binding) {
				sites = append(sites, node.Binding)
			}
		}
		for _, node := range sites {
			reply, err := rpc.HostCheck(ctx, node, hostCheckRequest{Operation: "probe", Repo: repo, Base: out.Base})
			if err != nil || reply.Probe == nil || reply.Probe.State != ports.ObservationWitnessed {
				continue
			}
			next, err := rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "prepare", Fence: &f, Key: out.Key, Site: node, Probe: reply.Probe})
			if err != nil {
				return out, err
			}
			if next.Transfer == nil || next.Key != next.Transfer.Key || next.Key.Source != source || next.Key.Site != node ||
				next.Key.Task != out.Key.Task || next.Key.Run != out.Key.Run || next.Key.Open != out.Key.Open || next.Transfer.Repo != repo {
				return out, contract.Error(ports.ErrBindingChanged, &out.Key.Task)
			}
			return next, startHostCheck(ctx, rpc, next.Transfer)
		}
	case ports.HostHandoffClaimed:
		if !authorized(out.Key.Site) {
			return out, contract.Error(ports.ErrHostCheckCapabilityMissing, &out.Key.Task)
		}
		reply, err := rpc.HostCheck(ctx, out.Key.Site, hostCheckRequest{Operation: "poll", Key: out.Key})
		if errorCode(err) == ports.ErrNotFound {
			// The source claim was durable, but no destination dispatch
			// reservation exists. Retry transport under the same lease.
			next, err := rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "prepare", Fence: &f, Key: out.Key, Site: out.Key.Site})
			if err != nil {
				return out, err
			}
			if next.Key != out.Key || next.Transfer == nil || next.Transfer.Key != out.Key {
				return out, contract.Error(ports.ErrBindingChanged, &out.Key.Task)
			}
			return out, startHostCheck(ctx, rpc, next.Transfer)
		}
		if err != nil || reply.Report == nil {
			return out, err
		}
		if reply.Key != out.Key {
			return out, contract.Error(ports.ErrBindingChanged, &out.Key.Task)
		}
		_, err = rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "receive", Fence: &f, Key: out.Key, Report: reply.Report})
		if err != nil {
			return out, err
		}
		return rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "inspect", Fence: &f})
	}
	return out, nil
}

func (s *Scheduler) advanceStandaloneHostCheck(ctx context.Context, t ports.ClusterTask, l ports.TaskLease) error {
	rpc, ok := s.Nodes.(hostCheckRPC)
	if !ok || s.HostCheckGrant == nil {
		return contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
	}
	nodes, err := s.Authority.NodeInventory(ctx)
	if err != nil {
		return err
	}
	// Standalone authority rows carry a scheduler lease owner. The first
	// durable command identifies the principal who authorized this task.
	owner := t.Task.Owner
	if owner == "" {
		limit := 1
		history, err := s.Authority.CommandHistory(ctx, t.Task.ID, ports.InputPage{Limit: &limit})
		if err != nil {
			return err
		}
		if len(history.Items) != 1 || history.Items[0].Kind != ports.CommandSubmit || history.Items[0].TaskID != t.Task.ID ||
			history.Items[0].Sequence != 1 || history.Items[0].Principal == "" {
			return contract.Error(ports.ErrInvalidEvidence, &t.Task.ID)
		}
		owner = history.Items[0].Principal
	}
	f := hostCheckFence{Task: &l}
	out, err := driveHostCheck(ctx, rpc, nodes, s.HostCheckGrant, t.Placement.Node, owner, t.Placement.Repo, f)
	if err != nil {
		return err
	}
	if out.State == ports.HostHandoffContinued {
		_, err := rpc.HostCheck(ctx, t.Placement.Node, hostCheckRequest{Operation: "continue", Fence: &f, Key: out.Key})
		return err
	}
	if out.Input == nil {
		return nil
	}
	in := *out.Input
	if out.Key.Task != t.Task.ID || in.Request.Key == nil {
		return contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	in.Request.HostCheckRevision = &in.Revision
	raw, err := canonicalStruct(in.Request)
	if err != nil {
		return err
	}
	intent := ports.RequestIntent{Operation: ports.OpInputAdd, TaskID: &t.Task.ID, Key: *in.Request.Key, Digest: contract.SHA256(raw),
		Arguments: raw, Caller: ports.Caller{Principal: in.Actor, Authority: ports.ClusterAuthority, Origin: ports.Origin("host_check")}}
	if _, err = s.Authority.AppendClusterInput(ctx, t.Task, intent, in.Request); err != nil {
		return err
	}
	_, err = rpc.HostCheck(ctx, t.Placement.Node, hostCheckRequest{Operation: "continue", Fence: &f, Key: out.Key})
	return err
}

func startHostCheck(ctx context.Context, rpc hostCheckRPC, t *checkTransfer) error {
	doc, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if len(doc) <= BundleChunkBytes {
		_, err := rpc.HostCheck(ctx, t.Key.Site, hostCheckRequest{Operation: "start", Transfer: t})
		return err
	}
	upload := checkUpload{Bytes: int64(len(doc)), Digest: contract.SHA256(doc)}
	for start := 0; start < len(doc); {
		end := min(start+BundleChunkBytes, len(doc))
		chunk := ports.BundleChunk{Offset: int64(start), Data: doc[start:end], Digest: contract.SHA256(doc[start:end])}
		if end < len(doc) {
			next := int64(end)
			chunk.NextOffset = &next
		}
		upload.Chunk = &chunk
		if _, err := rpc.HostCheck(ctx, t.Key.Site, hostCheckRequest{Operation: "upload", Key: t.Key, Upload: &upload}); err != nil {
			return err
		}
		start = end
	}
	upload.Chunk = nil
	_, err = rpc.HostCheck(ctx, t.Key.Site, hostCheckRequest{Operation: "start-upload", Key: t.Key, Upload: &upload})
	return err
}
