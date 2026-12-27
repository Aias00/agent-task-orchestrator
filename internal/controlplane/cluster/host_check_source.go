package cluster

import (
	"context"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

func (n *Node) HostCheck(ctx context.Context, node ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
	var out hostCheckResponse
	if err := n.verifyBinding(node, false); err != nil {
		return out, err
	}
	h := n.HostChecks
	if h == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if isDestinationCheck(req.Operation) {
		return n.destinationCheck(ctx, req)
	}
	switch req.Operation {
	case "probe":
		repo, lookupErr := n.lookupRepository(ctx, req.Repo)
		if lookupErr != nil || repo.Alias != req.Repo || !contract.ValidOID(req.Base) {
			return out, contract.Error(ports.ErrForbidden, nil)
		}
		if base, err := bundleGitText(ctx, repo.Root, "rev-parse", "--verify", string(req.Base)+"^{commit}"); err != nil || base != string(req.Base) {
			return out, contract.Error(ports.ErrBaseCommitUnavailable, nil)
		}
		p, err := (verification.LocalCheckSite{Identity: checkIdentity(node), Probe: h.Probe}).ProbeLoopback(ctx)
		out.Probe = &p
		return out, err
	case "inspect", "prepare", "receive", "continue", "fail":
		if req.Fence != nil {
			return n.sourceCheck(ctx, req)
		}
	}
	return out, contract.Error(ports.ErrUsage, nil)
}

func (n *Node) sourceCheckBinding(ctx context.Context, f hostCheckFence) (ports.TaskBinding, *ports.RunID, []ports.InputRecord, error) {
	var empty ports.TaskBinding
	if f.Task != nil && f.Member == nil {
		if n.Authority == nil {
			return empty, nil, nil, contract.Error(ports.ErrClusterTaskConfigRequired, &f.Task.TaskID)
		}
		t, err := n.Authority.FenceTask(ctx, *f.Task, &n.Binding)
		if err != nil {
			return empty, nil, nil, err
		}
		if t.Task.ID != f.Task.TaskID {
			return empty, nil, nil, contract.Error(ports.ErrBindingChanged, &f.Task.TaskID)
		}
		if err = n.checkPlacement(ctx, t); err != nil {
			return empty, nil, nil, err
		}
		if t.Desired != "run" {
			return empty, nil, nil, contract.Error(ports.ErrStopped, &t.Task.ID)
		}
		inputs, err := n.Authority.ClusterInputs(ctx, t.Task.ID)
		return localBinding(t), nil, inputs, err
	}
	if f.Member != nil && f.Task == nil {
		_, ex, err := n.childView(ctx, n.Binding, *f.Member, false, false)
		if err != nil {
			return empty, nil, nil, err
		}
		return ex.Child.Task, ex.Child.RunID, ex.Inputs, nil
	}
	return empty, nil, nil, contract.Error(ports.ErrUsage, nil)
}

// The sole input beyond the frozen prefix can be the receipt already
// appended by this handoff's authority before an inspect or continue replay.
func matchingHostCheckInput(owner, localID ports.TaskID, h ports.HostCheckHandoff, inputs []ports.InputRecord) bool {
	switch h.State {
	case ports.HostHandoffReceived, ports.HostHandoffImported, ports.HostHandoffContinued:
	default:
		return false
	}
	revision := h.Plan.InputRevision + 1
	if h.Receipt == nil || len(inputs) == 0 || ports.Revision(len(inputs)) != revision {
		return false
	}
	in := inputs[len(inputs)-1]
	req := task.HostCheckInputRequest(localID, h)
	return in.TaskID == owner && in.Revision == revision && in.Origin == ports.Origin("host_check") &&
		in.Actor == h.Plan.Import.Executor.Principal && in.Key == *req.Key && in.Text == req.Text &&
		record.Equal(in.SourceRef, req.SourceRef) && len(in.Materials) == 0 && in.Repair == nil &&
		in.Withdraws == "" && in.Supersedes == ""
}

func (n *Node) sourceCheck(ctx context.Context, req hostCheckRequest) (hostCheckResponse, error) {
	var out hostCheckResponse
	b, run, inputs, err := n.sourceCheckBinding(ctx, *req.Fence)
	if err != nil {
		return out, err
	}
	service := n.HostChecks
	path, err := runtime.WorktreeLockPath(service.Root, b.ID)
	if err != nil {
		return out, err
	}
	if req.Operation == "prepare" || req.Operation == "receive" {
		lock, err := service.Locks.Acquire(ctx, path, false)
		if err != nil {
			return out, err
		}
		defer lock.Release()
	}
	ref := ports.HostCheckHandoffRef{Task: b.ID}
	h, err := service.Store.ReadHostCheckHandoff(ctx, ref)
	if err != nil || h.Plan == nil || h.Open == nil || h.Open.RunID == nil {
		return out, err
	}
	out.State, out.Base = h.State, h.Plan.Candidate.Base
	if h.State == ports.HostHandoffInactive || h.Plan.Offer.Executor.Node != n.Binding ||
		req.Fence.Member != nil && (!record.Equal(h.Plan.Generation, b.Generation) || !record.Equal(h.Plan.ControlEpoch, b.ControlEpoch)) ||
		run != nil && *run != *h.Open.RunID && (h.Continuation == nil || *run != h.Continuation.Run) {
		return out, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	ref.Open = h.Open.ID
	key := hostCheckKey{Source: n.Binding, Site: h.Plan.Execute.Executor.Node, Task: b.ID,
		Run: *h.Open.RunID, Open: ref.Open, Plan: h.PlanSHA}
	if len(h.Leases) > 0 {
		key.Lease = h.Leases[len(h.Leases)-1].Event.ID
	}
	out.Key = key
	if key.Lease != 0 && h.State != ports.HostHandoffContinued {
		if req.Operation == "fail" && (req.Key != key || !validHostCheckRecovery(req.Recovery) || req.Recovery == ports.ErrInputPending ||
			h.State != ports.HostHandoffClaimed && h.State != ports.HostHandoffExpired) {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		out.Recovery, err = service.checkRecovery(key, req.Operation == "fail", req.Recovery)
		if err != nil || out.Recovery != "" {
			if err == nil && req.Operation != "inspect" && req.Operation != "fail" {
				err = hostCheckRecoveryError(key, out.Recovery)
			}
			return out, err
		}
		// The scheduler needs the expired lease to record terminal recovery.
		// New inputs still fence preparation, receipt recording and continuation.
		if req.Operation == "inspect" && h.State == ports.HostHandoffExpired {
			return out, nil
		}
	}
	inputOwner := b.ID
	if req.Fence.Task != nil {
		inputOwner = req.Fence.Task.TaskID
	}
	replay := (req.Operation == "inspect" || req.Operation == "continue") && matchingHostCheckInput(inputOwner, b.ID, h, inputs)
	if req.Operation == "inspect" && (h.State == ports.HostHandoffReceived || h.State == ports.HostHandoffImported) {
		if err := verification.VerifyHostCheckReceipt(ctx, h, nil); err != nil {
			return out, err
		}
		in := &ports.HostCheckInputDraft{Revision: h.Plan.InputRevision,
			Request: task.HostCheckInputRequest(b.ID, h), Actor: h.Plan.Import.Executor.Principal}
		if len(inputs) > int(in.Revision) && !replay {
			out.Recovery, err = service.checkRecovery(key, true, ports.ErrInputPending)
			return out, err
		}
		out.Input = in
	}
	if ports.Revision(len(inputs)) != h.Plan.InputRevision && !replay {
		return out, contract.Error(ports.ErrInputPending, &b.ID)
	}

	switch req.Operation {
	case "inspect":
		if h.State == ports.HostHandoffClaimed {
			out.Expires = &h.Leases[len(h.Leases)-1].ExpiresAt
		}
		return out, nil
	case "prepare":
		replay := h.State == ports.HostHandoffClaimed && req.Site == key.Site
		if req.Key != key || !replay && (h.State != ports.HostHandoffPending || req.Probe == nil) ||
			req.Site.Cluster != n.Binding.Cluster || req.Site.Instance == "" {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		if replay {
			return service.prepare(ctx, b, h, key, req.Site, h.Leases[len(h.Leases)-1].Claim.Probe)
		}
		if err := verification.ValidateLoopbackWitness(checkIdentity(req.Site), *req.Probe); err != nil {
			return out, err
		}
		return service.prepare(ctx, b, h, key, req.Site, *req.Probe)
	case "receive":
		if req.Key != key || req.Report == nil || key.Lease == 0 {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		_, err := service.Store.RecordHostCheckReceipt(ctx, checkActor(key.Site), ref, *req.Report)
		return out, err
	case "continue":
		if req.Key != key || req.Fence.Task == nil || service.Continue == nil {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		// The original authority holds the cluster input and STOP fence.
		// Local run preparation acquires its own exclusive worktree lock.
		err := n.Authority.WithStandaloneInputs(ctx, *req.Fence.Task, n.Binding,
			func(c context.Context, t ports.ClusterTask, inputs []ports.InputRecord) error {
				if t.Desired != "run" {
					return contract.Error(ports.ErrStopped, &b.ID)
				}
				if !matchingHostCheckInput(t.Task.ID, b.ID, h, inputs) {
					return contract.Error(ports.ErrInputPending, &b.ID)
				}
				if err := n.Runtime.SyncStandalone(c, t, inputs, ports.TaskLease{}); err != nil {
					return err
				}
				a := checkAuthority(n.Binding)
				_, err := service.Continue(c, ref, a, a, nil)
				return err
			})
		return out, err
	}
	return out, contract.Error(ports.ErrUsage, &b.ID)
}

func (s *NodeHostChecks) prepare(ctx context.Context, b ports.TaskBinding, h ports.HostCheckHandoff, key hostCheckKey, site ports.NodeBinding, probe ports.HostCheckProbe) (hostCheckResponse, error) {
	var out hostCheckResponse
	row, err := s.Store.Task(ctx, b.ID)
	if err != nil {
		return out, err
	}
	if row.Worktree == nil || row.Stop || row.Spec.Digest != h.Plan.Spec {
		return out, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	if err := task.ValidateHostCheckPlan(*h.Plan, row.Spec); err != nil {
		return out, err
	}
	if err := task.ValidateMarkedHostChecks(*h.Plan, row.Spec); err != nil {
		return out, err
	}
	wt := runtime.Worktree(*row.Worktree)
	wt.Task.Node = &key.Source
	if b.Kind == ports.ChildTask || b.Kind == ports.FinalTask {
		checkout := ports.TaskID(filepath.Base(wt.Path))
		wt.Task.LocalTaskID = &checkout
	}
	candidate, err := verification.ObserveHostCheckCandidate(ctx, s.Git, wt)
	if err != nil {
		return out, err
	}
	if candidate != h.Plan.Candidate {
		return out, contract.Error(ports.ErrProductChanged, &b.ID)
	}
	bytes := checkCandidateBytes{}
	if site != key.Source {
		bytes.Visible, bytes.Staged, err = s.Git.CheckCandidatePatch(ctx, wt,
			ports.Product{ID: ports.ProductID("product-" + string(candidate.SourceSHA)), Base: wt.Base, Branch: wt.Ref})
		if err != nil {
			return out, err
		}
		if candidate.Head != candidate.Base {
			if _, err := bundleGitText(ctx, wt.Path, "merge-base", "--is-ancestor", string(candidate.Base), string(candidate.Head)); err != nil {
				return out, contract.Error(ports.ErrProductChanged, &b.ID)
			}
			revs := []byte(string(candidate.Head) + "\n^" + string(candidate.Base) + "\n")
			bytes.Pack, err = bundleGit(ctx, wt.Path, revs, (4<<20)-len(bytes.Visible)-len(bytes.Staged),
				"pack-objects", "--stdout", "--revs", "--no-reuse-delta")
			if err != nil {
				return out, err
			}
		}
		bytes.Modes, err = s.Git.CheckCandidateModes(ctx, wt)
		if err != nil {
			return out, err
		}
		current, err := verification.ObserveHostCheckCandidate(ctx, s.Git, wt)
		if err != nil {
			return out, err
		}
		if current != candidate {
			return out, contract.Error(ports.ErrProductChanged, &b.ID)
		}
	}
	ref := ports.HostCheckHandoffRef{Task: b.ID, Open: key.Open}
	var lease ports.HostCheckLease
	if h.State == ports.HostHandoffClaimed {
		lease = h.Leases[len(h.Leases)-1]
	} else {
		if time.Since(probe.At) > checkHeartbeat || time.Until(probe.At) > checkHeartbeat {
			return out, contract.Error(ports.ErrHostCheckCapabilityMissing, &b.ID)
		}
		h, err = s.Store.PlaceHostCheck(ctx, checkAuthority(key.Source), ref, key.Plan, checkIdentity(site), probe)
		if err != nil {
			return out, err
		}
		var fresh bool
		lease, fresh, err = s.Store.ClaimHostCheckHandoff(ctx, checkActor(site), ref, ports.HostCheckClaim{
			Key: "execute", PlanSHA: h.PlanSHA, Probe: probe, TTL: time.Hour,
		})
		if err != nil {
			return out, err
		}
		if !fresh {
			return out, contract.Error(ports.ErrExecutionUnknown, &b.ID)
		}
	}
	key.Site, key.Plan, key.Lease = site, h.PlanSHA, lease.Event.ID
	transfer := &checkTransfer{checkTransferManifest: checkTransferManifest{Key: key, Repo: b.Repository.Alias, Open: *h.Open, Plan: *h.Plan, Lease: lease,
		Commit: row.Spec.Contract.CommitOnCompletion, Push: row.Spec.PushEnabled(), Links: row.Spec.SharedEnvironmentLinks}, Bytes: bytes}
	transfer.Hash, err = transfer.digest()
	return hostCheckResponse{State: ports.HostHandoffClaimed, Key: key, Transfer: transfer}, err
}
