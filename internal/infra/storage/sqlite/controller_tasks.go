package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"time"
)

type controlTask struct {
	Followup      *ports.FollowupStatus `json:"followup,omitempty"`
	QueuedVersion string                `json:"queued_version,omitempty"`
	RetryFrom     *ports.RetrySource    `json:"retry_from,omitempty"`
	ports.ClusterTask
	Frozen          json.RawMessage
	Times           ports.TaskLifecycleTimes
	FailureMuted    bool         `json:"failure_muted,omitempty"`
	MutedFailureRun *ports.RunID `json:"muted_failure_run,omitempty"`
}

const controllerTaskColumns = "id,node,repo,reserved,document,epoch,owner,lease_ns"

func (s *Controller) scanTask(row scanner) (t controlTask, err error) {
	var id ports.TaskID
	var node ports.NodeID
	var repo ports.RepoAlias
	var reserved bool
	var doc []byte
	var epoch ports.Epoch
	var owner *ports.OwnerID
	var until *int64
	if err = row.Scan(&id, &node, &repo, &reserved, &doc, &epoch, &owner, &until); err != nil {
		return t, err
	}
	if json.Unmarshal(doc, &t) != nil || id == "" || id != t.Task.ID || node != t.Placement.Node.Node ||
		repo != t.Placement.Repo || repo != t.Task.Repository.Alias || reserved != t.Placement.Reserved ||
		t.Placement.Node.Cluster != s.Cluster || t.Placement.Node.Instance == "" || t.Placement.LocalTaskID == "" ||
		t.Times.CreatedAt == nil || t.Times.UpdatedAt == nil || t.Version < 1 {
		return t, record.Error(ports.ErrStateCorrupt)
	}
	t.Spec, err = record.Frozen(s.Codec, t.Task.Repository, t.Spec.Base, t.Spec.Digest, t.Spec.Document)
	if err != nil {
		return t, err
	}
	if err = record.VerifySpec(t.Spec); err != nil {
		return t, err
	}
	t.Task.Kind = ports.StandaloneTask
	t.Task.Node = &t.Placement.Node
	t.Task.LocalTaskID = &t.Placement.LocalTaskID
	t.Task.ControlEpoch = &epoch
	t.Lifecycle = t.Times
	t.Lease = nil
	if owner != nil && until != nil {
		t.Lease = &ports.TaskLease{TaskID: t.Task.ID, Owner: *owner, Epoch: epoch, Until: time.Unix(0, *until).UTC()}
	}
	if t.Snapshot != nil {
		t.Snapshot.Task = ports.TaskSummary{Task: t.Task, State: t.Status, Blocker: t.Fault, Updated: *t.Times.UpdatedAt}
	}
	return t, nil
}
func (s *Controller) task(tx controllerTx, id ports.TaskID) (controlTask, error) {
	return s.scanTask(tx.QueryRowContext(tx.ctx, "SELECT "+controllerTaskColumns+" FROM tasks WHERE id=?", id))
}
func (tx controllerTx) save(t controlTask) error {
	now := controllerTime()
	t.Times.UpdatedAt = &now
	t.Lease = nil
	if err := tx.exec(controllerBoardDDL); err != nil {
		return err
	}
	var observation record.ClusterObservation
	if t.Snapshot != nil && json.Unmarshal(t.Snapshot.Document, &observation) != nil {
		return record.Error(ports.ErrStateCorrupt)
	}
	if t.FailureMuted && failedState(t.Status) {
		t.MutedFailureRun = observation.Execution.Run
		if t.MutedFailureRun == nil {
			t.MutedFailureRun = new(ports.RunID(""))
		}
	}
	if err := tx.boardPhase(t.Task.ID, t.Placement.LocalTaskID, t.Placement.Node.Node, t.Status, t.Desired == "stop", observation.Execution.Run, nil, now); err != nil {
		return err
	}
	doc, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return affectedRow(tx.Tx, tx.ctx, ports.ErrNotFound, "UPDATE tasks SET reserved=?,updated=?,document=? WHERE id=?", t.Placement.Reserved, now.UnixNano(), string(doc), t.Task.ID)
}
func (s *Controller) ClusterTask(ctx context.Context, id ports.TaskID) (out ports.ClusterTask, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		t, e := s.task(tx, id)
		out = t.ClusterTask
		return e
	})
	return
}
func (s *Controller) ClusterTasks(ctx context.Context, q ports.ListRequest) (out []ports.ClusterTask, err error) {
	limit := 100
	if q.Limit != nil {
		limit = *q.Limit
	}
	if limit < 1 || limit > 100 || q.ParentTaskID != nil || q.LocalRepoPath != nil {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		rows, e := tx.QueryContext(ctx, "SELECT "+controllerTaskColumns+` FROM tasks WHERE (?1 IS NULL OR repo=?1) AND (?2 IS NULL OR node=?2) AND (?3 IS NULL OR id>?3) ORDER BY id LIMIT ?4`, q.Repo, q.Node, q.Cursor, limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			t, e := s.scanTask(rows)
			if e != nil {
				return e
			}
			out = append(out, t.ClusterTask)
		}
		return rows.Err()
	})
	return
}

const taskActive = `(reserved OR json_extract(document,'$.Status') IN ('reconciling','dispatch_unknown') OR json_extract(document,'$.queued_version') IS NULL AND EXISTS(SELECT 1 FROM commands WHERE task=t.id AND state IN ('pending','dispatch_unknown')))`

// TaskActive includes controls on idle tasks and uncertain dispatches whose
// last snapshot already released its slot. A live lease can delay the claim.
func (s *Controller) TaskActive(ctx context.Context, id ports.TaskID) (active bool, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		return tx.QueryRowContext(ctx, "SELECT "+taskActive+" FROM tasks t WHERE id=?", id).Scan(&active)
	})
	return
}

// HasWork is the same durable eligibility check for both families. It
// intentionally ignores a busy lease, since the current holder can exit
// concurrently with the command's admission.
func (s *Controller) HasWork(ctx context.Context, id ports.TaskID) (bool, error) {
	var active bool
	err := s.transaction(ctx, false, func(tx controllerTx) error {
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t WHERE id=?1 AND `+taskActive+`)
            OR EXISTS(SELECT 1 FROM workflows w WHERE id=?1 AND `+parentActive+`)`, id).Scan(&active)
	})
	return active, err
}

func (s *Controller) ClaimTask(ctx context.Context, owner ports.OwnerID, d time.Duration) (*ports.TaskLease, error) {
	return s.claimTask(ctx, nil, nil, false, owner, d)
}

func (s *Controller) ClaimTaskByID(ctx context.Context, id ports.TaskID, owner ports.OwnerID, d time.Duration) (*ports.TaskLease, error) {
	return s.claimTask(ctx, &id, nil, false, owner, d)
}

// ClaimSiteTask splits the mixed host's pollers by placement. Both
// take the very same row lease as ClaimTask and ClaimTaskByID.
func (s *Controller) ClaimSiteTask(ctx context.Context, local ports.NodeID, inProcess bool, owner ports.OwnerID, d time.Duration) (*ports.TaskLease, error) {
	if local == "" || local != s.embedded {
		return nil, record.Error(ports.ErrUsage)
	}
	return s.claimTask(ctx, nil, &local, inProcess, owner, d)
}

func (s *Controller) claimTask(ctx context.Context, id *ports.TaskID, site *ports.NodeID, inProcess bool, owner ports.OwnerID, d time.Duration) (out *ports.TaskLease, err error) {
	if owner == "" || d <= 0 {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		if site == nil || inProcess {
			if e := s.promoteFollowup(tx, id); e != nil {
				return e
			}
		}
		// A node can settle the command before its RPC reply is lost. A
		// reconciling task still needs observation after releasing its slot.
		now := controllerTime()
		l := ports.TaskLease{Owner: owner, Until: now.Add(d)}
		e := tx.QueryRowContext(ctx, `UPDATE tasks SET owner=?,epoch=epoch+1,lease_ns=? WHERE id=(
 SELECT id FROM tasks t WHERE (lease_ns IS NULL OR lease_ns<=?) AND
 (? IS NULL OR id=?) AND (? IS NULL OR (node=?)=?) AND
 `+taskActive+`
 ORDER BY (EXISTS(SELECT 1 FROM commands WHERE task=t.id AND kind='stop' AND state IN ('pending','dispatch_unknown'))
 AND (json_extract(document,'$.Fault') IS NULL OR updated<?)) DESC,updated,id LIMIT 1)
 RETURNING id,epoch`, owner, l.Until.UnixNano(), now.UnixNano(), id, id, site, site, inProcess, now.Add(-2*time.Second).UnixNano()).Scan(&l.TaskID, &l.Epoch)
		if e == sql.ErrNoRows {
			return nil
		}
		if e == nil {
			out = &l
		}
		return e
	})
	return
}
func (s *Controller) RenewTask(ctx context.Context, l ports.TaskLease, d time.Duration) (ports.TaskLease, error) {
	if d <= 0 {
		return ports.TaskLease{}, record.Error(ports.ErrUsage)
	}
	err := s.transaction(ctx, true, func(tx controllerTx) error {
		now := controllerTime()
		l.Until = now.Add(d)
		return affectedRow(tx.Tx, ctx, ports.ErrLeaseLost, "UPDATE tasks SET lease_ns=? WHERE id=? AND owner=? AND epoch=? AND lease_ns>?", l.Until.UnixNano(), l.TaskID, l.Owner, l.Epoch, now.UnixNano())
	})
	return l, err
}
func (s *Controller) ReleaseLease(ctx context.Context, l ports.TaskLease) error {
	return s.transaction(ctx, true, func(tx controllerTx) error {
		return tx.exec("UPDATE tasks SET owner=NULL,lease_ns=NULL,updated=? WHERE id=? AND owner=? AND epoch=?", controllerTime().UnixNano(), l.TaskID, l.Owner, l.Epoch)
	})
}

func (s *Controller) fence(tx controllerTx, l ports.TaskLease, node *ports.NodeBinding) (controlTask, error) {
	t, e := s.task(tx, l.TaskID)
	if e != nil {
		return t, e
	}
	if t.Lease == nil || l.Owner == "" || l.Owner != t.Lease.Owner || l.Epoch != t.Lease.Epoch || !t.Lease.Until.After(controllerTime()) || node != nil && *node != t.Placement.Node {
		return t, record.Error(ports.ErrLeaseLost)
	}
	return t, nil
}
func (s *Controller) FenceTask(ctx context.Context, l ports.TaskLease, node *ports.NodeBinding) (out ports.ClusterTask, err error) {
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		t, e := s.fence(tx, l, node)
		out = t.ClusterTask
		return e
	})
	return
}
