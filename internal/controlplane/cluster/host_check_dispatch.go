package cluster

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type checkGrant func(ports.PrincipalID, ports.NodeID, ports.RepoAlias) bool

type hostCheckClaimRecorder interface {
	RecordHostCheckClaim(context.Context, *ports.TaskLease, *ports.ParentFence, ports.NodeBinding, ports.TaskID, ports.RunID, ports.SHA256, time.Time) error
}

// driveHostCheck is called by the original scheduler under its current
// task/member fence. Each poll renews a worker at the check site only after
// verifying the originating placement, run, and current input at the source.
func driveHostCheck(ctx context.Context, rpc hostCheckRPC, inventory []ports.NodeObservation, grant checkGrant,
	source ports.NodeBinding, owner ports.PrincipalID, target hostCheckTarget, f hostCheckFence, claims hostCheckClaimRecorder) (hostCheckResponse, error) {
	repo := target.Spec.Repo.Alias
	out, err := rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "inspect", Fence: &f})
	if err != nil {
		return out, err
	}
	switch out.State {
	case ports.HostHandoffPending, ports.HostHandoffClaimed, ports.HostHandoffExpired, ports.HostHandoffReceived, ports.HostHandoffImported:
		if out.Key.Source != source || out.Key.Task != target.Task || out.Key.Run != target.Run || out.Base != target.Spec.Base {
			return hostCheckResponse{}, contract.Error(ports.ErrBindingChanged, &target.Task)
		}
	}
	if out.Recovery != "" {
		if !validHostCheckRecovery(out.Recovery) {
			return hostCheckResponse{}, contract.Error(ports.ErrBindingChanged, &target.Task)
		}
		return out, hostCheckRecoveryError(out.Key, out.Recovery)
	}
	fail := func(state hostCheckResponse, err error) (hostCheckResponse, error) {
		code := errorCode(err)
		if !validHostCheckRecovery(code) {
			return state, err
		}
		failed, saveErr := rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "fail", Fence: &f, Key: state.Key, Recovery: code})
		if saveErr != nil {
			return state, saveErr
		}
		if failed.Key != state.Key || !validHostCheckRecovery(failed.Recovery) {
			return state, contract.Error(ports.ErrBindingChanged, &state.Key.Task)
		}
		return failed, hostCheckRecoveryError(state.Key, failed.Recovery)
	}
	recordClaim := func(key hostCheckKey, expires time.Time) error {
		if claims == nil {
			return contract.Error(ports.ErrUnsupportedCapability, &key.Task)
		}
		return claims.RecordHostCheckClaim(ctx, f.Task, f.Member, source, key.Task, key.Run, key.claimDigest(), expires)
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
				next.Key.Task != out.Key.Task || next.Key.Run != out.Key.Run || next.Key.Open != out.Key.Open ||
				next.Transfer.matches(target) != nil {
				return out, contract.Error(ports.ErrBindingChanged, &out.Key.Task)
			}
			// Read the source ledger under the same fence before
			// checkpointing the claim. A transfer only carries a copy.
			claim, err := rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "inspect", Fence: &f})
			if err != nil {
				return out, err
			}
			if claim.State != ports.HostHandoffClaimed || claim.Key != next.Key || claim.Base != out.Base ||
				claim.Expires == nil || !claim.Expires.Equal(next.Transfer.Lease.ExpiresAt) {
				return out, contract.Error(ports.ErrBindingChanged, &out.Key.Task)
			}
			if err := recordClaim(claim.Key, *claim.Expires); err != nil {
				return out, err
			}
			return fail(next, startHostCheck(ctx, rpc, f, next.Transfer))
		}
	case ports.HostHandoffClaimed:
		if !authorized(out.Key.Site) {
			return fail(out, contract.Error(ports.ErrExecutionUnknown, &out.Key.Task))
		}
		if out.Expires == nil {
			return out, contract.Error(ports.ErrBindingChanged, &out.Key.Task)
		}
		if err := recordClaim(out.Key, *out.Expires); err != nil {
			return out, err
		}
		reply, err := rpc.HostCheck(ctx, out.Key.Site, hostCheckRequest{Operation: "poll", Fence: &f, Key: out.Key})
		if errorCode(err) == ports.ErrNotFound {
			// The source claim was durable, but no destination dispatch
			// reservation exists. Retry transport under the same lease.
			next, err := rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "prepare", Fence: &f, Key: out.Key, Site: out.Key.Site})
			if err != nil {
				return out, err
			}
			if next.Key != out.Key || next.Transfer == nil || next.Transfer.Key != out.Key ||
				!next.Transfer.Lease.ExpiresAt.Equal(*out.Expires) || next.Transfer.matches(target) != nil {
				return out, contract.Error(ports.ErrBindingChanged, &out.Key.Task)
			}
			return fail(out, startHostCheck(ctx, rpc, f, next.Transfer))
		}
		if err != nil || reply.Report == nil {
			switch errorCode(err) {
			case ports.ErrForbidden, ports.ErrNodeIdentityMismatch:
				err = contract.Error(ports.ErrExecutionUnknown, &target.Task)
			case ports.ErrUnsupportedVersion:
				err = contract.Error(ports.ErrUnsupportedCapability, &target.Task)
			}
			return fail(out, err)
		}
		if reply.Key != out.Key {
			return out, contract.Error(ports.ErrBindingChanged, &out.Key.Task)
		}
		_, err = rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "receive", Fence: &f, Key: out.Key, Report: reply.Report})
		if err != nil {
			return out, err
		}
		return rpc.HostCheck(ctx, source, hostCheckRequest{Operation: "inspect", Fence: &f})
	case ports.HostHandoffExpired:
		return fail(out, contract.Error(ports.ErrExecutionUnknown, &out.Key.Task))
	}
	return out, nil
}

func (s *Scheduler) advanceStandaloneHostCheck(ctx context.Context, t ports.ClusterTask, l ports.TaskLease, snapshot ports.StatusView) (hostCheckResponse, error) {
	var empty hostCheckResponse
	rpc, ok := s.Nodes.(hostCheckRPC)
	if !ok || s.HostCheckGrant == nil {
		return empty, contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
	}
	nodes, err := s.Authority.NodeInventory(ctx)
	if err != nil {
		return empty, err
	}
	owner, err := hostCheckOwner(ctx, s.Authority, t)
	if err != nil {
		return empty, err
	}
	// Preparing a transfer consumes a source lease. A single-host
	// authority must exclude other sites before probing or preparing.
	if scope, ok := s.Authority.(interface {
		hostCheckSiteAuthority
		StandaloneChecksOnSourceOnly() bool
	}); ok && scope.StandaloneChecksOnSourceOnly() {
		source := t.Placement.Node
		repo, e := scope.VerifyHostCheckSite(ctx, source, source, owner, t.Placement.Repo)
		if e != nil {
			return empty, e
		}
		if repo != t.Spec.Repo {
			return empty, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		nodes = slices.DeleteFunc(slices.Clone(nodes), func(n ports.NodeObservation) bool { return n.Binding != source })
	}
	target := hostCheckTarget{Spec: t.Spec, Task: t.Placement.LocalTaskID}
	if snapshot.Run != nil {
		target.Run = snapshot.Run.Binding.RunID
		target.Generation = snapshot.Run.Binding.Task.Generation
		target.ControlEpoch = snapshot.Run.Binding.Task.ControlEpoch
	}
	f := hostCheckFence{Task: &l}
	claims, _ := s.Authority.(hostCheckClaimRecorder)
	out, err := driveHostCheck(ctx, rpc, nodes, s.HostCheckGrant, t.Placement.Node, owner, target, f, claims)
	if err != nil {
		return out, err
	}
	if out.State == ports.HostHandoffContinued {
		_, err := rpc.HostCheck(ctx, t.Placement.Node, hostCheckRequest{Operation: "continue", Fence: &f, Key: out.Key})
		return out, err
	}
	if out.Input == nil {
		return out, nil
	}
	in := *out.Input
	if out.Key.Task != target.Task || in.Request.Key == nil {
		return out, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	in.Request.HostCheckRevision = &in.Revision
	raw, err := canonicalStruct(in.Request)
	if err != nil {
		return out, err
	}
	intent := ports.RequestIntent{Operation: ports.OpInputAdd, TaskID: &t.Task.ID, Key: *in.Request.Key, Digest: contract.SHA256(raw),
		Arguments: raw, Caller: ports.Caller{Principal: in.Actor, Authority: ports.ClusterAuthority, Origin: ports.Origin("host_check")}}
	if _, err = s.Authority.AppendClusterInput(ctx, t.Task, intent, in.Request); err != nil {
		if errorCode(err) == ports.ErrInputPending {
			return driveHostCheck(ctx, rpc, nodes, s.HostCheckGrant, t.Placement.Node, owner, target, f, claims)
		}
		return out, err
	}
	_, err = rpc.HostCheck(ctx, t.Placement.Node, hostCheckRequest{Operation: "continue", Fence: &f, Key: out.Key})
	if errorCode(err) == ports.ErrInputPending {
		return driveHostCheck(ctx, rpc, nodes, s.HostCheckGrant, t.Placement.Node, owner, target, f, claims)
	}
	return out, err
}

func startHostCheck(ctx context.Context, rpc hostCheckRPC, f hostCheckFence, t *checkTransfer) error {
	doc, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if len(doc) <= BundleChunkBytes {
		_, err := rpc.HostCheck(ctx, t.Key.Site, hostCheckRequest{Operation: "start", Fence: &f, Transfer: t})
		return err
	}
	doc, err = json.Marshal(t.Bytes)
	if err != nil {
		return err
	}
	upload := checkUpload{Bytes: int64(len(doc)), Digest: contract.SHA256(doc), TransferHash: t.Hash}
	for start := 0; start < len(doc); {
		end := min(start+BundleChunkBytes, len(doc))
		chunk := ports.BundleChunk{Offset: int64(start), Data: doc[start:end], Digest: contract.SHA256(doc[start:end])}
		if end < len(doc) {
			next := int64(end)
			chunk.NextOffset = &next
		}
		upload.Chunk = &chunk
		if _, err := rpc.HostCheck(ctx, t.Key.Site, hostCheckRequest{Operation: "upload", Fence: &f, Key: t.Key, Manifest: &t.checkTransferManifest, Upload: &upload}); err != nil {
			return err
		}
		start = end
	}
	upload.Chunk = nil
	_, err = rpc.HostCheck(ctx, t.Key.Site, hostCheckRequest{Operation: "start-upload", Fence: &f, Key: t.Key, Manifest: &t.checkTransferManifest, Upload: &upload})
	return err
}

// The scheduler lease epoch changes at every claim. The handoff instead
// binds the control epoch of the original run.
type hostCheckTarget struct {
	Spec         ports.FrozenSpec
	Task         ports.TaskID
	Run          ports.RunID
	Generation   *ports.Generation
	ControlEpoch *ports.Epoch
}

func (m checkTransferManifest) matches(t hostCheckTarget) error {
	if m.Key.Task != t.Task || m.Key.Run != t.Run || m.Repo != t.Spec.Repo.Alias ||
		m.Commit != t.Spec.Contract.CommitOnCompletion || m.Push != t.Spec.PushEnabled() || !slices.Equal(m.Links, t.Spec.SharedEnvironmentLinks) ||
		!record.Equal(m.Plan.Generation, t.Generation) || !record.Equal(m.Plan.ControlEpoch, t.ControlEpoch) ||
		task.ValidateHostCheckPlan(m.Plan, t.Spec) != nil || task.ValidateMarkedHostChecks(m.Plan, t.Spec) != nil {
		return contract.Error(ports.ErrBindingChanged, &t.Task)
	}
	return nil
}

func hostCheckOwner(ctx context.Context, a interface {
	CommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.CommandRecord], error)
}, t ports.ClusterTask) (ports.PrincipalID, error) {
	if t.Task.Owner != "" {
		return t.Task.Owner, nil
	}
	limit := 1
	history, err := a.CommandHistory(ctx, t.Task.ID, ports.InputPage{Limit: &limit})
	if err != nil {
		return "", err
	}
	if len(history.Items) != 1 || history.Items[0].Kind != ports.CommandSubmit || history.Items[0].TaskID != t.Task.ID ||
		history.Items[0].Sequence < 1 || history.Items[0].Principal == "" {
		return "", contract.Error(ports.ErrInvalidEvidence, &t.Task.ID)
	}
	return history.Items[0].Principal, nil
}

func hostCheckRecoveryError(key hostCheckKey, code ports.ErrorCode) error {
	return contract.ErrorDetail(ports.ErrExecutionUnknown, &key.Task, hostCheckRecoveryNext(key, code))
}

func hostCheckRecoveryNext(key hostCheckKey, code ports.ErrorCode) string {
	if code == ports.ErrInputPending {
		return "An input changed the revision reserved for the host check receipt. Review the current inputs before retrying."
	}
	return "Host check ended with " + string(code) + ". Verify cleanup on check node " + string(key.Site.Node) + " before retrying."
}

func hostCheckRecoveryGuidance(key hostCheckKey, code ports.ErrorCode) *ports.HostCheckGuidance {
	return &ports.HostCheckGuidance{State: ports.HostHandoffInactive, Phase: "host_check_recovery_required",
		Open: key.Open, OriginRun: &key.Run, Assignee: &key.Site, Owner: ports.ProcessExecutor, Next: hostCheckRecoveryNext(key, code)}
}
