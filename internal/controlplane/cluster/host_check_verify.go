package cluster

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type parentCheckSiteAuthority interface {
	VerifyParentHostCheckSite(context.Context, ports.ParentFence, ports.NodeBinding, ports.NodeBinding, ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)
}

func verifyCheckSite(ctx context.Context, a NodeAuthority, pn *ParentNode, destination ports.NodeBinding, q checkSiteRequest) error {
	return verifyCheckSiteRecords(ctx, a, pn, destination, q, nil)
}

type checkSiteRecords struct {
	task               ports.ClusterTask
	parent             ports.ParentSnapshot
	standaloneRevision ports.Revision
	grant              func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)
}

func withCheckSiteDispatch(ctx context.Context, a NodeAuthority, destination ports.NodeBinding, q checkSiteRequest, release func(context.Context) error) error {
	fence, ok := a.(hostCheckDispatchAuthority)
	if !ok {
		return contract.Error(ports.ErrUnsupportedCapability, &q.Key.Task)
	}
	if q.Manifest == nil || q.Key.Site != destination || (q.Fence.Task == nil) == (q.Fence.Member == nil) {
		return contract.Error(ports.ErrBindingChanged, &q.Key.Task)
	}
	return fence.WithHostCheckDispatch(ctx, q.Fence.Task, q.Fence.Member, q.Key.Source, destination,
		func(ctx context.Context, task ports.ClusterTask, parent ports.ParentSnapshot, revision ports.Revision, grant func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error {
			if err := verifyCheckSiteRecords(ctx, a, nil, destination, q, &checkSiteRecords{task, parent, revision, grant}); err != nil {
				return err
			}
			return release(ctx)
		})
}

func verifyCheckSiteRecords(ctx context.Context, a NodeAuthority, pn *ParentNode, destination ports.NodeBinding, q checkSiteRequest, locked *checkSiteRecords) error {
	k, f := q.Key, q.Fence
	bindingChanged := contract.Error(ports.ErrBindingChanged, &k.Task)
	if k.Site != destination || k.Site.Instance == "" || k.Site.Cluster == "" || k.Site.Cluster != k.Source.Cluster ||
		k.Source.Instance == "" || k.Open <= 0 || k.Lease <= k.Open || !contract.ValidSHA(k.Plan) ||
		!contract.ValidID(string(k.Task), "task") || !contract.ValidID(string(k.Run), "run") {
		return bindingChanged
	}

	var target hostCheckTarget
	var owner ports.PrincipalID
	var pinned ports.Repository
	var claim hostCheckClaim
	var stopped bool
	var inputRevision ports.Revision
	switch {
	case f.Task != nil && f.Member == nil:
		var t ports.ClusterTask
		var err error
		if locked != nil {
			t = locked.task
		} else {
			t, err = a.FenceTask(ctx, *f.Task, &k.Source)
		}
		if err != nil {
			return err
		}
		stopped = t.Desired != "run"
		if t.Task.ID != f.Task.TaskID || t.Placement.LocalTaskID != k.Task || t.Placement.Node != k.Source ||
			t.Spec.Repo.Alias != t.Placement.Repo || t.Snapshot == nil || !stopped && !t.Placement.Reserved {
			return bindingChanged
		}
		var doc struct {
			Run    standaloneCheckRun `json:"host_check_run_binding"`
			Reason ports.ErrorCode    `json:"reason"`
			Claim  hostCheckClaim     `json:"host_check_claim"`
		}
		if jsonv2.Unmarshal(t.Snapshot.Document, &doc) != nil || doc.Reason != ports.ErrHostCheckHandoffPending {
			return bindingChanged
		}
		target = hostCheckTarget{Spec: t.Spec, Task: k.Task, Run: doc.Run.Run,
			Generation: doc.Run.Generation, ControlEpoch: doc.Run.ControlEpoch}
		claim = doc.Claim
		if !stopped && claim.Version != t.Version {
			return bindingChanged
		}
		owner, err = hostCheckOwner(ctx, a, t)
		if err != nil {
			return err
		}
	case f.Member != nil && f.Task == nil:
		control := *f.Member
		if control.ChildName == "" || control.RunID == nil {
			return bindingChanged
		}
		var p ports.ParentSnapshot
		var err error
		if locked != nil {
			p = locked.parent
		} else {
			pa, ok := a.(hostCheckParentAuthority)
			if !ok && pn != nil {
				pa, ok = pn.Authority.(hostCheckParentAuthority)
			}
			if !ok {
				return contract.Error(ports.ErrUnsupportedCapability, &k.Task)
			}
			p, err = pa.FenceHostCheckParent(ctx, control, k.Source)
		}
		if err != nil {
			return err
		}
		stopped = p.Stop
		assigned, err := site(p, control.ChildName, false)
		if err != nil || assigned != k.Source.Node || p.Task.ID != control.ParentID {
			return bindingChanged
		}
		ex, err := parent.Execution(p, control.ChildName, &ports.TaskLease{TaskID: control.ParentID, Owner: control.Owner, Epoch: control.Fence})
		if err != nil {
			return err
		}
		var checkpoint struct {
			Reason ports.ErrorCode `json:"error"`
		}
		if ex.Child.Task.ID != k.Task || ex.Child.State != "blocked" ||
			!stopped && (ex.Control.ControlEpoch != control.ControlEpoch ||
				json.Unmarshal(ex.Child.Document, &checkpoint) != nil || checkpoint.Reason != ports.ErrHostCheckHandoffPending) ||
			ex.Control.Generation != control.Generation || !record.Equal(ex.Control.RunID, control.RunID) ||
			!record.Equal(ex.Control.ManifestSHA, control.ManifestSHA) {
			return bindingChanged
		}
		sourceRepo := p.Definition.NodeRepositories[assigned]
		pinned = p.Definition.NodeRepositories[destination.Node]
		if sourceRepo.Alias == "" || pinned.Alias != sourceRepo.Alias {
			return contract.Error(ports.ErrForbidden, &k.Task)
		}
		ex.Frozen.Repo = sourceRepo
		target = hostCheckTarget{Spec: ex.Frozen, Task: k.Task, Run: *ex.Control.RunID,
			Generation: &ex.Control.Generation, ControlEpoch: &ex.Control.ControlEpoch}
		var doc struct {
			Claims map[string]hostCheckClaim `json:"host_check_claims"`
		}
		if jsonv2.Unmarshal(p.Document, &doc) != nil {
			return bindingChanged
		}
		claim = doc.Claims[control.ChildName]
		owner = p.Task.Owner
		inputRevision = ports.Revision(len(ex.Inputs))
	default:
		return contract.Error(ports.ErrLeaseLost, &k.Task)
	}
	if k.Run != target.Run || claim.Run != k.Run || claim.KeySHA != k.claimDigest() ||
		q.Manifest != nil && !claim.Expires.Equal(q.Manifest.Lease.ExpiresAt) {
		return bindingChanged
	}
	var repo ports.Repository
	var err error
	if locked != nil {
		repo, err = locked.grant(owner, target.Spec.Repo.Alias)
	} else {
		grants, ok := a.(hostCheckSiteAuthority)
		if !ok {
			return contract.Error(ports.ErrUnsupportedCapability, &k.Task)
		}
		// A single-controller store can restrict standalone dispatch to the
		// source while allowing a workflow to use its other frozen placements.
		if scoped, ok := a.(parentCheckSiteAuthority); ok && f.Member != nil {
			repo, err = scoped.VerifyParentHostCheckSite(ctx, *f.Member, k.Source, destination, owner, target.Spec.Repo.Alias)
		} else {
			repo, err = grants.VerifyHostCheckSite(ctx, k.Source, destination, owner, target.Spec.Repo.Alias)
		}
	}
	if errorCode(err) == ports.ErrNotFound || err == nil && pinned.Alias != "" && pinned != repo {
		return bindingChanged
	}
	if err != nil {
		return err
	}
	if stopped {
		return contract.Error(ports.ErrStopped, &k.Task)
	}
	if !time.Now().Before(claim.Expires) {
		return contract.Error(ports.ErrExecutionUnknown, &k.Task)
	}
	if q.Manifest != nil {
		if q.Manifest.Key != k || q.Repo != repo {
			return bindingChanged
		}
		if err := q.Manifest.matches(target); err != nil {
			return err
		}
		if err := q.Manifest.validate(destination); err != nil {
			return err
		}
		if f.Task != nil && locked != nil {
			inputRevision = locked.standaloneRevision
		} else if f.Task != nil {
			inputs, err := a.ClusterInputs(ctx, f.Task.TaskID)
			if err != nil {
				return err
			}
			inputRevision = ports.Revision(len(inputs))
		}
		if q.Manifest.Plan.InputRevision != inputRevision {
			return contract.Error(ports.ErrInputPending, &k.Task)
		}
	}
	return nil
}
