package sqlite

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// The scheduler must restrict probe and prepare before the source issues a lease.
func (*Controller) StandaloneChecksOnSourceOnly() bool { return true }

type controllerCheckClaim struct {
	Run     ports.RunID
	KeySHA  ports.SHA256
	Expires time.Time
	Version int64
}

func checkRun(fields record.Object) ports.RunID {
	return record.Get[ports.RunID](record.Get[record.Object](fields, "host_check_run_binding"), "Run")
}

func (s *Controller) RecordHostCheckClaim(ctx context.Context, lease *ports.TaskLease, member *ports.ParentFence, source ports.NodeBinding,
	id ports.TaskID, run ports.RunID, digest ports.SHA256, expires time.Time) error {
	if (lease == nil) == (member == nil) || id == "" || run == "" || digest == "" || expires.IsZero() {
		return record.Error(ports.ErrBindingChanged)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
		if member != nil {
			return s.recordMemberCheck(tx, *member, source, id, controllerCheckClaim{Run: run, KeySHA: digest, Expires: expires.UTC()})
		}
		t, err := s.fence(tx, *lease, &source)
		if err != nil {
			return err
		}
		if t.Desired != "run" {
			return record.Error(ports.ErrStopped)
		}
		fields, err := record.Decode[record.Object](string(t.snapshot()))
		if err != nil || !t.Placement.Reserved || t.Placement.LocalTaskID != id || checkRun(fields) != run || record.Get[ports.ErrorCode](fields, "reason") != ports.ErrHostCheckHandoffPending {
			return record.Error(ports.ErrBindingChanged)
		}
		var observed record.ClusterObservation
		if json.Unmarshal(t.snapshot(), &observed) != nil || observed.Execution.Run == nil || *observed.Execution.Run != run {
			return record.Error(ports.ErrBindingChanged)
		}
		claim := controllerCheckClaim{run, digest, expires.UTC(), t.Version}
		if prior := record.Get[controllerCheckClaim](fields, "host_check_claim"); prior.Run != "" {
			if prior != claim {
				return record.Error(ports.ErrBindingChanged)
			}
			return nil
		}
		if !controllerTime().Before(claim.Expires) {
			return record.Error(ports.ErrExecutionUnknown)
		}
		if err = fields.Set("host_check_claim", claim); err != nil {
			return err
		}
		t.Snapshot.Document, err = json.Marshal(fields)
		if err != nil {
			return err
		}
		return tx.save(t)
	})
}

func (s *Controller) checkSite(tx controllerTx, site ports.NodeBinding, owner ports.PrincipalID, alias ports.RepoAlias) (ports.Repository, error) {
	var empty ports.Repository
	if site.Cluster != s.Cluster || owner == "" || site.Instance == "" {
		return empty, record.Error(ports.ErrForbidden)
	}
	n, err := s.node(tx, site.Node)
	if err != nil {
		return empty, err
	}
	if n.Binding != site {
		return empty, record.Error(ports.ErrNodeIdentityMismatch)
	}
	if !n.Current || !n.Ready {
		return empty, record.Error(ports.ErrNodeUnavailable)
	}
	if err := s.requireWorkflowGrant(tx, owner, site.Node, alias); err != nil {
		return empty, err
	}
	repo := n.repos[alias]
	if repo.Alias == "" || repo.Root == "" || repo.Key == "" {
		return empty, record.Error(ports.ErrForbidden)
	}
	return repo, nil
}

func (s *Controller) VerifyHostCheckSite(ctx context.Context, source, site ports.NodeBinding, owner ports.PrincipalID, alias ports.RepoAlias) (repo ports.Repository, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		if source != site {
			return record.Error(ports.ErrForbidden)
		}
		repo, err = s.checkSite(tx, site, owner, alias)
		return err
	})
	return
}

// Gate release can follow scheduler lease turnover. The shared verifier
// validates the durable run claim and control version inside this transaction.
func (s *Controller) WithHostCheckDispatch(ctx context.Context, l *ports.TaskLease, member *ports.ParentFence, source, site ports.NodeBinding,
	fn func(context.Context, ports.ClusterTask, ports.ParentSnapshot, ports.Revision, func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error) error {
	if (l == nil) == (member == nil) || fn == nil || l != nil && source != site {
		return record.Error(ports.ErrBindingChanged)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
		if member != nil {
			// The dispatch verifier checks the run claim and epoch even if
			// the scheduler lease has changed since the transfer started.
			p, err := s.parent(ctx, tx, member.ParentID)
			if err != nil {
				return err
			}
			if err = s.verifyParentNode(ctx, tx, p, member.ChildName, source); err != nil {
				return err
			}
			return fn(ctx, ports.ClusterTask{}, p.ParentSnapshot, 0, func(owner ports.PrincipalID, alias ports.RepoAlias) (ports.Repository, error) {
				return s.memberCheckSite(tx, p, site, owner, alias)
			})
		}
		t, err := s.task(tx, l.TaskID)
		if err != nil {
			return err
		}
		if t.Desired != "run" {
			return record.Error(ports.ErrStopped)
		}
		if t.Placement.Node != source || source.Cluster != s.Cluster || source.Instance == "" {
			return record.Error(ports.ErrBindingChanged)
		}
		submit, err := readControllerCommand(tx.QueryRowContext(ctx, "SELECT "+controllerCommandFields+" FROM commands WHERE task=? ORDER BY seq LIMIT 1", l.TaskID))
		if err != nil {
			return err
		}
		if submit.Kind != ports.CommandSubmit || submit.Principal == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		t.Task.Owner = submit.Principal
		inputs, err := s.inputs(tx, l.TaskID)
		if err != nil {
			return err
		}
		return fn(ctx, t.ClusterTask, ports.ParentSnapshot{}, ports.Revision(len(inputs)), func(owner ports.PrincipalID, alias ports.RepoAlias) (ports.Repository, error) {
			if owner != submit.Principal || alias != t.Placement.Repo {
				return ports.Repository{}, record.Error(ports.ErrForbidden)
			}
			return s.checkSite(tx, site, owner, alias)
		})
	})
}

// Member handoffs carry the scheduler fence through source claim publication.
func (s *Controller) FenceHostCheckParent(ctx context.Context, f ports.ParentFence, source ports.NodeBinding) (ports.ParentSnapshot, error) {
	return s.FenceParent(ctx, f, source)
}

func (s *Controller) recordMemberCheck(tx controllerTx, f ports.ParentFence, source ports.NodeBinding, id ports.TaskID, claim controllerCheckClaim) error {
	p, err := s.parentFence(tx.ctx, tx, f, false)
	if err != nil {
		return err
	}
	if err = s.verifyParentNode(tx.ctx, tx, p, f.ChildName, source); err != nil {
		return err
	}
	child, err := p.Child(f.ChildName)
	if err != nil || child.Task.ID != id || !record.Equal(child.RunID, &claim.Run) || child.State != "blocked" ||
		record.Get[ports.ErrorCode](p.Nodes[f.ChildName], "error") != ports.ErrHostCheckHandoffPending {
		return record.Error(ports.ErrBindingChanged)
	}
	claims := record.Get[record.Object](p.State, "host_check_claims")
	if prior := record.Get[controllerCheckClaim](claims, f.ChildName); prior.Run == claim.Run {
		if prior != claim {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	}
	if !controllerTime().Before(claim.Expires) {
		return record.Error(ports.ErrExecutionUnknown)
	}
	if claims == nil {
		claims = record.Object{}
	}
	if err = claims.Set(f.ChildName, claim); err != nil {
		return err
	}
	if err = p.State.Set("host_check_claims", claims); err != nil {
		return err
	}
	raw, err := p.EncodeState()
	if err != nil {
		return err
	}
	return affectedRow(tx.Tx, tx.ctx, ports.ErrLeaseLost, "UPDATE workflows SET state=? WHERE id=? AND control_epoch=?", raw, p.Task.ID, p.Epoch)
}

func (s *Controller) VerifyParentHostCheckSite(ctx context.Context, f ports.ParentFence, source, site ports.NodeBinding, owner ports.PrincipalID, alias ports.RepoAlias) (repo ports.Repository, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, e := s.parentFence(ctx, tx, f, true)
		if e != nil {
			return e
		}
		if e = s.verifyParentNode(ctx, tx, p, f.ChildName, source); e != nil {
			return e
		}
		repo, e = s.memberCheckSite(tx, p, site, owner, alias)
		return e
	})
	return
}

func (s *Controller) memberCheckSite(tx controllerTx, p clusterParent, site ports.NodeBinding, owner ports.PrincipalID, alias ports.RepoAlias) (ports.Repository, error) {
	pinned, ok := p.Definition.NodeRepositories[site.Node]
	if !ok || owner != p.Task.Owner || alias != pinned.Alias {
		return ports.Repository{}, record.Error(ports.ErrForbidden)
	}
	repo, err := s.checkSite(tx, site, owner, alias)
	if err != nil {
		return ports.Repository{}, err
	}
	if repo != pinned {
		return ports.Repository{}, record.Error(ports.ErrBindingChanged)
	}
	return repo, nil
}

func (s *Controller) requireWorkflowGrant(tx controllerTx, owner ports.PrincipalID, node ports.NodeID, alias ports.RepoAlias) error {
	if node == s.embedded && s.embedded != "" {
		n, err := s.node(tx, node)
		if err != nil {
			return err
		}
		if _, ok := n.repos[alias]; !ok || owner != "@local" {
			return record.Error(ports.ErrForbidden)
		}
		return nil
	}
	var policy struct {
		Principals map[ports.PrincipalID]struct {
			Grants map[ports.NodeID][]ports.RepoAlias `json:"grants"`
		} `json:"principals"`
	}
	if owner == "" || json.Unmarshal(s.Policy, &policy) != nil || !slices.Contains(policy.Principals[owner].Grants[node], alias) {
		return record.Error(ports.ErrForbidden)
	}
	return nil
}
