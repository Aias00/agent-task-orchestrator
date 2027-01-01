package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.ParentAuthority = (*Controller)(nil)
var _ ports.ClusterParentTx = (*Controller)(nil)

const parentSelect = `SELECT id,owner,spec,spec_digest,state,stop_requested,control_epoch,updated_at,lease_owner,fence,lease_until,created_at FROM workflows`
const workflowUnsettled = `(json_extract(w.state,'$.status') NOT IN ('completed','stopped','blocked','waiting_input')
	OR (w.stop_requested AND json_extract(w.state,'$.status')<>'stopped'))`
const parentActive = `(` + workflowUnsettled + `
	OR (json_extract(w.state,'$.status')='blocked' AND EXISTS(SELECT 1 FROM json_each(w.state,'$.nodes') n
		WHERE json_extract(n.value,'$.state')='blocked' AND json_extract(n.value,'$.artifact.product_id') IS NOT NULL
		AND json_extract(n.value,'$.artifact.run_id')=json_extract(n.value,'$.run_id')
		AND julianday(json_extract(n.value,'$.revalidation.next'))<=julianday('now')))
	OR EXISTS(SELECT 1 FROM workflow_commands c
	WHERE c.workflow_id=w.id AND c.state IN ('pending','executing','unknown')))`

type clusterParent struct {
	record.Parent
	lease *ports.TaskLease
}

func (s *Controller) parent(ctx context.Context, tx controllerTx, id ports.TaskID) (clusterParent, error) {
	return s.scanParent(tx.QueryRowContext(ctx, parentSelect+" WHERE id=?", id))
}

func (s *Controller) scanParent(row scanner) (clusterParent, error) {
	var p clusterParent
	var id ports.TaskID
	var owner ports.PrincipalID
	var spec, state string
	var digest ports.SHA256
	var stop bool
	var epoch, fence ports.Epoch
	var at float64
	var created *float64
	var leaseOwner *ports.OwnerID
	var until *int64
	e := row.Scan(&id, &owner, &spec, &digest, &state, &stop, &epoch, &at, &leaseOwner, &fence, &until, &created)
	if e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return p, record.Error(ports.ErrNotFound)
		}
		return p, e
	}
	p.Parent, e = record.DecodeParent(id, owner, spec, digest, state, stop, epoch, at)
	if e != nil {
		return p, e
	}
	if p.Backend != "cluster" || p.Cluster != s.Cluster || p.Mirror {
		return p, record.Error(ports.ErrBindingChanged)
	}
	p.CreatedAt = record.StoredTime(created)
	if leaseOwner != nil && until != nil {
		p.lease = &ports.TaskLease{TaskID: id, Owner: *leaseOwner, Epoch: fence, Until: time.Unix(0, *until).UTC()}
	}
	if e = p.Prepare(s.Codec); e != nil {
		return clusterParent{}, e
	}
	return p, nil
}

func (s *Controller) Parent(ctx context.Context, id ports.TaskID) (out ports.ParentSnapshot, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, e := s.parent(ctx, tx, id)
		if e == nil {
			out = p.ParentSnapshot
		}
		return e
	})
	return
}

func (s *Controller) parentRequest(ctx context.Context, tx controllerTx, i ports.RequestIntent) (*record.Parent, error) {
	if i.Caller.Principal == "" || i.Key == "" || i.Digest == "" {
		return nil, record.Error(ports.ErrUsage)
	}
	var id ports.TaskID
	var digest ports.SHA256
	if e := tx.QueryRowContext(ctx, "SELECT id,request_digest FROM workflows WHERE owner=?1 AND request_key=?2", i.Caller.Principal, i.Key).Scan(&id, &digest); errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	} else if e != nil {
		return nil, e
	}
	if digest != i.Digest {
		return nil, record.Error(ports.ErrRequestConflict)
	}
	p, e := s.parent(ctx, tx, id)
	if e != nil {
		return nil, e
	}
	return &p.Parent, nil
}

func (s *Controller) FindParentRequest(ctx context.Context, i ports.RequestIntent) (out *ports.ParentSnapshot, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, e := s.parentRequest(ctx, tx, i)
		if e != nil {
			return e
		}
		if p == nil {
			doc, err := tx.request(i)
			if err != nil {
				return err
			}
			if doc != nil {
				return record.Error(ports.ErrRequestConflict)
			}
			return nil
		}
		out = &p.ParentSnapshot
		return nil
	})
	return
}

func (s *Controller) CreateParent(ctx context.Context, a ports.ParentAdmission) (out ports.ParentSnapshot, err error) {
	if a.Request.Operation != "submit" {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.transaction(ctx, true, func(tx controllerTx) error {

		prior, e := s.parentRequest(ctx, tx, a.Request)
		if e != nil {
			return e
		}
		if prior != nil {
			if attempt := ports.Ingress(ctx); attempt != nil {
				attempt.Duplicate = true
			}
			out = prior.ParentSnapshot
			return nil
		}
		doc, e := tx.request(a.Request)
		if e != nil {
			return e
		}
		if doc != nil {
			return record.Error(ports.ErrRequestConflict)
		}
		if e = tx.requireAdmission(); e != nil {
			return e
		}
		if a.Origin.Kind == "dsh" {
			registered, e := s.dshSessionRegistered(ctx, tx, a.Request.Caller)
			if e != nil {
				return e
			}
			if !registered {
				return record.Error(ports.ErrForbidden)
			}
		}
		p, ids, e := record.NewParentForStore(s.Codec, a, "cluster", s.Cluster)
		if e != nil {
			return e
		}
		for id := range p.Definition.NodeRepositories {
			if e = s.verifyParentBinding(ctx, tx, p, id, ""); e != nil {
				return e
			}
		}
		for _, id := range ids {
			if e = checkClusterTaskCollision(ctx, tx, id); e != nil {
				return e
			}
		}
		now := record.Unix(p.Updated)
		stored, e := p.EncodeState()
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO workflows(id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
			VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?8)`, p.Task.ID, p.Task.Owner, a.Request.Key, a.Request.Digest, string(p.SpecDoc), p.SpecDigest, stored, now); e != nil {
			return e
		}
		for _, child := range append(p.Children, p.Final) {
			if _, e = tx.ExecContext(ctx, "INSERT INTO workflow_tasks(task_id,workflow_id,name) VALUES(?1,?2,?3)", child.Task.ID, p.Task.ID, child.Task.ChildName); e != nil {
				return e
			}
		}
		if e = record.BindParentRoute(p, tx.exec); e != nil {
			return e
		}
		if e = tx.bindIngress(p.Task, nil); e != nil {
			return e
		}
		if e = tx.parentPhases(p.ParentSnapshot); e != nil {
			return e
		}
		out = p.ParentSnapshot
		return nil
	})
	if err != nil {
		return ports.ParentSnapshot{}, err
	}
	return
}

func (s *Controller) ResolveMember(ctx context.Context, id ports.TaskID) (out *ports.TaskBinding, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		var parent ports.TaskID
		var name string
		e := tx.QueryRowContext(ctx, "SELECT workflow_id,name FROM workflow_tasks WHERE task_id=?1", id).Scan(&parent, &name)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		p, e := s.parent(ctx, tx, parent)
		if e != nil {
			return e
		}
		c, e := p.Child(name)
		if e != nil {
			return e
		}
		if c.Task.ID != id {
			return record.Error(ports.ErrStateCorrupt)
		}
		out = &c.Task
		return nil
	})
	return
}

func (s *Controller) ParentIDs(ctx context.Context, cursor *ports.TaskID, limit int) ([]ports.TaskID, error) {
	if cursor != nil {
		if err := contract.RequireID(string(*cursor), "task"); err != nil {
			return nil, err
		}
	}
	return s.workflowIDs(ctx, cursor, limit, false)
}

func (s *Controller) ActiveParents(ctx context.Context, cursor *ports.TaskID, limit int) ([]ports.TaskID, error) {
	return s.workflowIDs(ctx, cursor, limit, true)
}

func (s *Controller) workflowIDs(ctx context.Context, cursor *ports.TaskID, limit int, active bool) (out []ports.TaskID, err error) {
	if limit < 1 || limit > 100 {
		return nil, record.Error(ports.ErrUsage)
	}
	q := "SELECT w.id FROM workflows w WHERE w.id LIKE 'task-%' AND (?1 IS NULL OR w.id>?1)"
	if active {
		q += " AND " + parentActive
	}
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		rows, e := tx.QueryContext(ctx, q+" ORDER BY w.id LIMIT ?2", cursor, limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id ports.TaskID
			if e = rows.Scan(&id); e != nil {
				return e
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	return
}

func (s *Controller) ClaimParent(ctx context.Context, owner ports.OwnerID, cursor *ports.TaskID, duration time.Duration) (*ports.TaskLease, error) {
	return s.claimParent(ctx, owner, cursor, false, duration, nil)
}

// ClaimGraphRepair also accepts a terminal workflow whose product is being replaced.
func (s *Controller) ClaimGraphRepair(ctx context.Context, id ports.TaskID, owner ports.OwnerID, duration time.Duration) (ports.TaskLease, error) {
	lease, err := s.claimParent(ctx, owner, &id, true, duration, nil)
	if err != nil {
		return ports.TaskLease{}, err
	}
	if lease == nil {
		return ports.TaskLease{}, record.Error(ports.ErrBusy)
	}
	return *lease, nil
}

// ClaimActiveParent retains the normal claim predicate for a private
// scheduler. Graph repairs alone may take leases on terminal workflows.
func (s *Controller) ClaimActiveParent(ctx context.Context, id ports.TaskID, owner ports.OwnerID, d time.Duration) (*ports.TaskLease, bool, error) {
	var active bool
	lease, err := s.claimParent(ctx, owner, &id, true, d, &active)
	return lease, active, err
}

func (s *Controller) claimParent(ctx context.Context, owner ports.OwnerID, cursor *ports.TaskID, exact bool, duration time.Duration, active *bool) (out *ports.TaskLease, err error) {
	if owner == "" || duration <= 0 {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		now := controllerTime()
		l := ports.TaskLease{Owner: owner, Until: now.Add(duration)}
		candidate := "SELECT w.id FROM workflows w WHERE w.id LIKE 'task-%' AND (?1 IS NULL OR w.id>?1) AND " + parentActive
		if exact {
			candidate = "SELECT w.id FROM workflows w WHERE w.id=?1"
			if active != nil {
				candidate += " AND " + parentActive
				if e := tx.QueryRowContext(ctx, "SELECT "+parentActive+" FROM workflows w WHERE w.id=?", cursor).Scan(active); e != nil || !*active {
					return e
				}
			}
		}
		e := tx.QueryRowContext(ctx, `UPDATE workflows SET lease_owner=?2,fence=fence+1,lease_until=?3 WHERE id=(`+candidate+`
 AND (w.lease_until IS NULL OR w.lease_until<=?4) ORDER BY w.id LIMIT 1) RETURNING id,fence`, cursor, owner, l.Until.UnixNano(), now.UnixNano()).Scan(&l.TaskID, &l.Epoch)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e == nil {
			out = &l
		}
		return e
	})
	return
}

func (s *Controller) RenewParent(ctx context.Context, l ports.TaskLease, d time.Duration) (ports.TaskLease, error) {
	if d <= 0 {
		return l, record.Error(ports.ErrUsage)
	}
	err := s.transaction(ctx, true, func(tx controllerTx) error {
		now := controllerTime()
		l.Until = now.Add(d)
		return affectedRow(tx.Tx, ctx, ports.ErrLeaseLost, "UPDATE workflows SET lease_until=? WHERE id=? AND lease_owner=? AND fence=? AND lease_until>?", l.Until.UnixNano(), l.TaskID, l.Owner, l.Epoch, now.UnixNano())
	})
	return l, err
}

func (s *Controller) ReleaseParent(ctx context.Context, l ports.TaskLease) error {
	return s.transaction(ctx, true, func(tx controllerTx) error {
		_, e := tx.ExecContext(ctx, "UPDATE workflows SET lease_until=NULL WHERE id=?1 AND lease_owner=?2 AND fence=?3", l.TaskID, l.Owner, l.Epoch)
		return e
	})
}

func (s *Controller) parentFence(ctx context.Context, tx controllerTx, f ports.ParentFence, allowStop bool) (clusterParent, error) {
	p, e := s.parent(ctx, tx, f.ParentID)
	if e != nil {
		return p, e
	}
	if p.lease == nil || f.Owner == "" || p.lease.Owner != f.Owner || p.lease.Epoch != f.Fence {
		return p, record.Error(ports.ErrLeaseLost)
	}
	if !controllerTime().Before(p.lease.Until) {
		return p, record.Error(ports.ErrLeaseLost)
	}
	if f.ControlEpoch != p.Epoch {
		return p, record.Error(ports.ErrStaleRequest)
	}
	if p.Stop && !allowStop {
		return p, record.Error(ports.ErrStopped)
	}
	if f.ChildName != "" {
		c, e := p.Child(f.ChildName)
		if e != nil {
			return p, e
		}
		if c.Generation != f.Generation || !record.Equal(c.RunID, f.RunID) {
			return p, record.Error(ports.ErrBindingChanged)
		}
		if f.ManifestSHA != nil {
			d := p.Nodes[f.ChildName]["manifest"]
			if len(d) == 0 {
				d = json.RawMessage("null")
			}
			b, e := s.Codec.CanonicalJSON(d)
			if e != nil {
				return p, e
			}
			if record.Digest(b) != *f.ManifestSHA {
				return p, record.Error(ports.ErrBindingChanged)
			}
		}
	}
	return p, nil
}

func parentPlacement(p clusterParent, name string, integration bool) (ports.NodeID, error) {
	if node := p.Definition.Placement(name, integration); node != "" {
		return node, nil
	}
	return "", record.Error(ports.ErrBindingChanged)
}

func (s *Controller) verifyParentNode(ctx context.Context, tx controllerTx, p clusterParent, name string, node ports.NodeBinding) error {
	assigned, e := parentPlacement(p, name, false)
	if e != nil {
		return e
	}
	if name == record.Final && assigned != node.Node {
		assigned, e = parentPlacement(p, name, true)
		if e != nil {
			return e
		}
	}
	if node.Cluster != s.Cluster || node.Node != assigned || node.Instance == "" {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	return s.verifyParentBinding(ctx, tx, p.Parent, node.Node, node.Instance)
}

func (s *Controller) verifyParentBinding(ctx context.Context, tx controllerTx, p record.Parent, id ports.NodeID, expected ports.InstanceID) error {
	n, e := s.node(tx, id)
	if e != nil {
		return e
	}
	if n.Binding.Instance == "" || expected != "" && n.Binding.Instance != expected {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	if frozenInstance := p.Instances[id]; frozenInstance != "" && frozenInstance != n.Binding.Instance {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	pinned, ok := p.Definition.NodeRepositories[id]
	if !ok || pinned.Root == "" || pinned.Key == "" || n.repos[pinned.Alias] != pinned {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

func (s *Controller) FenceParent(ctx context.Context, f ports.ParentFence, node ports.NodeBinding) (out ports.ParentSnapshot, err error) {
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		p, e := s.parentFence(ctx, tx, f, true)
		if e != nil {
			return e
		}
		if e = s.verifyParentNode(ctx, tx, p, f.ChildName, node); e != nil {
			return e
		}
		out = p.ParentSnapshot
		return nil
	})
	return
}

func checkClusterTaskCollision(ctx context.Context, tx controllerTx, id ports.TaskID) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=?1 UNION ALL
		SELECT 1 FROM workflows WHERE id=?1 UNION ALL SELECT 1 FROM workflow_tasks WHERE task_id=?1)`, id).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return record.Error(ports.ErrTaskIDCollision)
	}
	return nil
}

func (s *Controller) saveParent(ctx context.Context, tx controllerTx, p record.Parent) error {
	doc, e := p.PrepareSave(s.Codec)
	if e != nil {
		return e
	}
	if err := tx.parentPhases(p.ParentSnapshot); err != nil {
		return err
	}
	return affectedRow(tx.Tx, ctx, ports.ErrLeaseLost, `UPDATE workflows SET state=?1,
		updated_at=?4 WHERE id=?2 AND control_epoch=?3`, doc, p.Task.ID, p.Epoch, record.Unix(controllerTime()))
}

func (s *Controller) SaveTransition(ctx context.Context, m ports.ParentTransition) error {
	if m.Lease == nil || m.Before.Task.ID != m.After.Task.ID || m.Lease.TaskID != m.Before.Task.ID {
		return record.Error(ports.ErrLeaseLost)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
		f := ports.ParentFence{ParentID: m.Before.Task.ID, ControlEpoch: m.Before.Epoch, Fence: m.Lease.Epoch, Owner: m.Lease.Owner}
		p, e := s.parentFence(ctx, tx, f, true)
		if e != nil {
			return e
		}
		if e = s.checkParentEffect(ctx, tx, p, m.Command); e != nil {
			return e
		}
		state, additions, e := p.Transition(s.Codec, m, ports.ErrBusy, ports.ErrStaleRequest)
		if e != nil {
			return e
		}
		for _, child := range additions {
			if e = checkClusterTaskCollision(ctx, tx, child.Task.ID); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, "INSERT INTO workflow_tasks(task_id,workflow_id,name) VALUES(?1,?2,?3)", child.Task.ID, p.Task.ID, child.Task.ChildName); e != nil {
				return e
			}
		}
		if e = s.saveParentSlots(ctx, tx, p, state); e != nil {
			return e
		}
		p.Parent = state
		if e = s.saveParent(ctx, tx, state); e != nil {
			return e
		}
		if p.Stop && !m.After.Stop {
			return affectedRow(tx.Tx, ctx, ports.ErrLeaseLost, `UPDATE workflows SET stop_requested=false,control_epoch=control_epoch+1
				WHERE id=?1 AND control_epoch=?2 AND stop_requested`, p.Task.ID, p.Epoch)
		}
		return nil
	})
}

func (s *Controller) RequestParentStop(ctx context.Context, id ports.TaskID, epoch ports.Epoch) error {
	return s.transaction(ctx, true, func(tx controllerTx) error {
		p, e := s.parent(ctx, tx, id)
		if e != nil {
			return e
		}
		if already, err := p.ValidateStop(epoch, ports.ErrStaleRequest); err != nil || already {
			return err
		}
		return fenceParentStop(ctx, tx, p)
	})
}

func fenceParentStop(ctx context.Context, tx controllerTx, p clusterParent) error {
	now := time.Now().UTC()
	unix := record.Unix(now)
	if !p.Stop || len(p.State["stop_requested_at"]) == 0 {
		if err := p.State.Set("stop_requested_at", unix); err != nil {
			return err
		}
	}
	p.MarkTaskUpdated(p.Task.ID, now)
	doc, err := p.EncodeState()
	if err != nil {
		return err
	}
	return affectedRow(tx.Tx, ctx, ports.ErrStaleRequest, `UPDATE workflows
		SET stop_requested=true,control_epoch=control_epoch+1,updated_at=?3,state=?4
		WHERE id=?1 AND control_epoch=?2`, p.Task.ID, p.Epoch, unix, doc)
}

func (s *Controller) AppendParentInput(ctx context.Context, b ports.TaskBinding, i ports.RequestIntent, r ports.InputAddRequest) (out ports.InputRecord, err error) {
	if i.Operation != "input_add" || r.Key == nil || *r.Key != i.Key {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err = s.transaction(ctx, true, func(tx controllerTx) error {

		d, e := tx.request(i)
		if e != nil {
			return e
		}
		if d != nil {
			out, e = record.DecodeInput(string(d))
			if e == nil && out.TaskID != b.ID {
				return record.Error(ports.ErrRequestConflict)
			}
			if attempt := ports.Ingress(ctx); e == nil && attempt != nil {
				attempt.Duplicate = true
			}
			return e
		}
		p, e := s.parent(ctx, tx, b.RootID())
		if e != nil {
			return e
		}
		value, updated, e := p.Append(s.Codec, b, i, r)
		if e == nil && updated {
			e = s.saveParent(ctx, tx, p.Parent)
		}
		if e != nil {
			return e
		}
		doc, e := record.EncodeInput(value)
		if e != nil {
			return e
		}
		if e = tx.saveRequest(i, doc); e != nil {
			return e
		}
		out = value
		return nil
	})
	return
}

func (s *Controller) ReadParentInputs(ctx context.Context, b ports.TaskBinding) (out []ports.InputRecord, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, e := s.parent(ctx, tx, b.RootID())
		if e != nil {
			return e
		}
		out, e = p.ReadInputs(b)
		return e
	})
	return
}

func (s *Controller) ReadReceipts(ctx context.Context, actor ports.PrincipalID, r ports.ReceiptsRequest) (out ports.ReceiptsView, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, e := s.parent(ctx, tx, r.ParentID)
		if e != nil {
			return e
		}
		out, e = p.ReadReceipts(s.Codec, actor, r)
		return e
	})
	return
}

func (s *Controller) AcknowledgeReceipt(ctx context.Context, actor ports.PrincipalID, r ports.ReceiptAckRequest) (out ports.ConsumerPosition, err error) {
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		p, e := s.parent(ctx, tx, r.ParentID)
		if e != nil {
			return e
		}
		if r.FollowThrough != nil {
			if e := checkClusterAnswers(ctx, tx, &p.Parent, ""); e != nil {
				return e
			}
			pos, updated, e := p.AcknowledgeFollowThrough(actor, r, controllerTime())
			out = pos
			if e == nil && updated {
				e = saveWorkflowOutbox(ctx, tx, &p.Parent)
			}
			return e
		}
		pos, updated, e := p.Acknowledge(s.Codec, actor, r)
		if e == nil && updated {
			e = s.saveParent(ctx, tx, p.Parent)
		}
		out = pos
		return e
	})
	return
}

// WithParentFence is used by execution-host operations that must check the
// database lease and frozen placement before touching local durable state.
func (s *Controller) WithParentFence(ctx context.Context, f ports.ParentFence, node ports.NodeBinding, allowStop bool, fn func(context.Context, ports.ParentSnapshot) error) error {
	if fn == nil {
		return record.Error(ports.ErrUsage)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
		p, e := s.parentFence(ctx, tx, f, allowStop)
		if e != nil {
			return e
		}
		if e = s.checkParentEffect(ctx, tx, p, f.Effect); e != nil {
			return e
		}
		if e = s.verifyParentNode(ctx, tx, p, f.ChildName, node); e != nil {
			return e
		}
		if !allowStop {
			if err := s.requireParentExecution(tx, p); err != nil {
				return err
			}
		}
		if !allowStop && f.ChildName != "" {
			child, err := p.Child(f.ChildName)
			if err != nil {
				return err
			}
			if child.State == "launching" || child.State == "resuming" || child.State == "preparing" || child.State == "reserved" {
				if s.embedded == "" {
					if err = s.requireWorkflowGrant(tx, p.Task.Owner, node.Node, p.Definition.NodeRepositories[node.Node].Alias); err != nil {
						return err
					}
				}
				if err = requireParentLaunchSlot(ctx, tx, p.Task.ID, f.ChildName, node.Node); err != nil {
					return err
				}
			}
		}
		return fn(ctx, p.ParentSnapshot)
	})
}

func requireParentLaunchSlot(ctx context.Context, tx controllerTx, id ports.TaskID, name string, node ports.NodeID) error {
	if err := tx.requireAdmission(); err != nil {
		return err
	}
	var reserved bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_slots
		WHERE workflow_id=?1 AND name=?2 AND node_id=?3)`, id, name, node).Scan(&reserved)
	if err == nil && !reserved {
		return record.Error(ports.ErrNodeCapacity)
	}
	return err
}
