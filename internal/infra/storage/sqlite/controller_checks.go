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
	if lease == nil || member != nil || id == "" || run == "" || digest == "" || expires.IsZero() {
		return record.Error(ports.ErrBindingChanged)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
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

func (s *Controller) checkSite(tx controllerTx, source, site ports.NodeBinding, owner ports.PrincipalID, alias ports.RepoAlias) (ports.Repository, error) {
	var empty ports.Repository
	if source != site || source.Cluster != s.Cluster || owner == "" || site.Instance == "" {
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
	var policy struct {
		Principals map[ports.PrincipalID]struct {
			Grants map[ports.NodeID][]ports.RepoAlias `json:"grants"`
		} `json:"principals"`
	}
	repo := n.repos[alias]
	if json.Unmarshal(s.Policy, &policy) != nil || !slices.Contains(policy.Principals[owner].Grants[site.Node], alias) || repo.Alias == "" || repo.Root == "" || repo.Key == "" {
		return empty, record.Error(ports.ErrForbidden)
	}
	return repo, nil
}

func (s *Controller) VerifyHostCheckSite(ctx context.Context, source, site ports.NodeBinding, owner ports.PrincipalID, alias ports.RepoAlias) (repo ports.Repository, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		repo, err = s.checkSite(tx, source, site, owner, alias)
		return err
	})
	return
}

// Gate release can follow scheduler lease turnover. The shared verifier
// validates the durable run claim and control version inside this transaction.
func (s *Controller) WithHostCheckDispatch(ctx context.Context, l *ports.TaskLease, member *ports.ParentFence, source, site ports.NodeBinding,
	fn func(context.Context, ports.ClusterTask, ports.ParentSnapshot, ports.Revision, func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error) error {
	if l == nil || member != nil || fn == nil || source != site {
		return record.Error(ports.ErrBindingChanged)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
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
			return s.checkSite(tx, source, site, owner, alias)
		})
	})
}
