package postgres

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

var _ ports.ParentAuthority = (*Store)(nil)
var _ ports.ClusterParentTx = (*Store)(nil)

const parentSelect = `SELECT id,owner,spec,spec_digest,state,stop_requested,control_epoch,updated_at,lease_owner,fence,lease_until,created_at FROM ato_cluster.workflows`

// A handover can leave a scheduled product read under a blocked aggregate.
// Claim its existing lease normally. The engine still verifies the manifest,
// generation and product, and owns the retry budget.
const parentActive = `(w.state->>'status' NOT IN ('completed','stopped','blocked','waiting_input')
	OR (w.state->>'status'='blocked' AND EXISTS (
		SELECT 1 FROM jsonb_each(w.state->'nodes') AS n
		WHERE n.value->>'state'='blocked'
			AND n.value#>>'{artifact,product_id}' IS NOT NULL
			AND n.value#>>'{artifact,run_id}'=n.value->>'run_id'
			AND (n.value#>>'{revalidation,next}')::timestamptz <= statement_timestamp()))
	OR (w.stop_requested AND w.state->>'status'<>'stopped') OR EXISTS(SELECT 1 FROM ato_cluster.workflow_commands c
	WHERE c.workflow_id=w.id AND c.state IN ('pending','executing','unknown')))`

type clusterParent struct {
	record.Parent
	lease *ports.TaskLease
}

func (s *Store) parent(ctx context.Context, tx pgx.Tx, id ports.TaskID, lock bool) (clusterParent, error) {
	query := parentSelect + " WHERE id=$1"
	if lock {
		query += " FOR UPDATE"
	}
	return s.scanParent(tx.QueryRow(ctx, query, id))
}

func (s *Store) scanParent(row pgx.Row) (clusterParent, error) {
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
	var until *time.Time
	e := row.Scan(&id, &owner, &spec, &digest, &state, &stop, &epoch, &at, &leaseOwner, &fence, &until, &created)
	if e != nil {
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
		p.lease = &ports.TaskLease{TaskID: id, Owner: *leaseOwner, Epoch: fence, Until: *until}
	}
	return p, p.Prepare(s.Codec)
}

func (s *Store) Parent(ctx context.Context, id ports.TaskID) (out ports.ParentSnapshot, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error { p, e := s.parent(ctx, tx, id, false); out = p.ParentSnapshot; return e })
	return
}

func (s *Store) parentRequest(ctx context.Context, tx pgx.Tx, i ports.RequestIntent) (*record.Parent, error) {
	if i.Caller.Principal == "" || i.Key == "" || i.Digest == "" {
		return nil, record.Error(ports.ErrUsage)
	}
	var id ports.TaskID
	var digest ports.SHA256
	if e := tx.QueryRow(ctx, "SELECT id,request_digest FROM ato_cluster.workflows WHERE owner=$1 AND request_key=$2", i.Caller.Principal, i.Key).Scan(&id, &digest); errors.Is(e, pgx.ErrNoRows) {
		return nil, nil
	} else if e != nil {
		return nil, e
	}
	if digest != i.Digest {
		return nil, record.Error(ports.ErrRequestConflict)
	}
	p, e := s.parent(ctx, tx, id, false)
	return &p.Parent, e
}

func (s *Store) FindParentRequest(ctx context.Context, i ports.RequestIntent) (out *ports.ParentSnapshot, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		p, e := s.parentRequest(ctx, tx, i)
		if e != nil {
			return e
		}
		if p == nil {
			doc, err := s.request(ctx, tx, i)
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

func (s *Store) CreateParent(ctx context.Context, a ports.ParentAdmission) (out ports.ParentSnapshot, err error) {
	if a.Request.Operation != "submit" {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if e := s.requestLock(ctx, tx, a.Request); e != nil {
			return e
		}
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
		doc, e := s.request(ctx, tx, a.Request)
		if e != nil {
			return e
		}
		if doc != nil {
			return record.Error(ports.ErrRequestConflict)
		}
		if e = requireAdmission(ctx, tx); e != nil {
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
		slices.Sort(ids)
		if e = lockParentNodes(ctx, tx, p.Definition.NodeRepositories); e != nil {
			return e
		}
		for id := range p.Definition.NodeRepositories {
			if e = s.verifyParentBinding(ctx, tx, p, id, ""); e != nil {
				return e
			}
		}
		for _, id := range ids {
			if e = s.requestLock(ctx, tx, ports.RequestIntent{Operation: "task_identity", Key: ports.RequestKey(id)}); e != nil {
				return e
			}
			if e = checkClusterTaskCollision(ctx, tx, id); e != nil {
				return e
			}
		}
		now := record.Unix(p.Updated)
		stored, e := p.EncodeState()
		if e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, `INSERT INTO ato_cluster.workflows(id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
			VALUES($1,$2,$3,$4,$5::jsonb,$6,$7::jsonb,$8,$8)`, p.Task.ID, p.Task.Owner, a.Request.Key, a.Request.Digest, string(p.SpecDoc), p.SpecDigest, stored, now); e != nil {
			return e
		}
		for _, child := range append(p.Children, p.Final) {
			if _, e = tx.Exec(ctx, "INSERT INTO ato_cluster.workflow_tasks(task_id,workflow_id,name) VALUES($1,$2,$3)", child.Task.ID, p.Task.ID, child.Task.ChildName); e != nil {
				return e
			}
		}
		if e = record.BindParentRoute(p, func(query string, args ...any) error {
			_, err := tx.Exec(ctx, record.PostgresNotificationSQL(query), args...)
			return err
		}); e != nil {
			return e
		}
		if e = s.bindIngress(ctx, tx, p.Task, nil); e != nil {
			return e
		}
		if e = s.traceDAG(ctx, tx, p.Task.ID, record.AdmitTrace(p, nil)); e != nil {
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

func (s *Store) ResolveMember(ctx context.Context, id ports.TaskID) (out *ports.TaskBinding, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		var parent ports.TaskID
		var name string
		e := tx.QueryRow(ctx, "SELECT workflow_id,name FROM ato_cluster.workflow_tasks WHERE task_id=$1", id).Scan(&parent, &name)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		p, e := s.parent(ctx, tx, parent, false)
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

func (s *Store) ActiveParents(ctx context.Context, cursor *ports.TaskID, limit int) (out []ports.TaskID, err error) {
	if limit < 1 || limit > 100 {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `SELECT w.id FROM ato_cluster.workflows w WHERE w.id LIKE 'task-%' AND ($1::text IS NULL OR w.id>$1)
			AND `+parentActive+" ORDER BY w.id LIMIT $2", cursor, limit)
		if e != nil {
			return e
		}
		out, e = pgx.CollectRows(rows, pgx.RowTo[ports.TaskID])
		return e
	})
	return
}

func (s *Store) ClaimParent(ctx context.Context, owner ports.OwnerID, cursor *ports.TaskID, duration time.Duration) (out *ports.TaskLease, err error) {
	if owner == "" || duration <= 0 {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		l := ports.TaskLease{Owner: owner}
		e := tx.QueryRow(ctx, `WITH candidate AS(SELECT w.id FROM ato_cluster.workflows w WHERE w.id LIKE 'task-%'
			AND ($1::text IS NULL OR w.id>$1) AND (w.lease_until IS NULL OR w.lease_until<=clock_timestamp()) AND `+parentActive+`
			ORDER BY w.id FOR UPDATE SKIP LOCKED LIMIT 1) UPDATE ato_cluster.workflows w SET
			lease_owner=$2,fence=w.fence+1,lease_until=clock_timestamp()+$3::double precision*interval '1 second'
			FROM candidate c WHERE c.id=w.id RETURNING w.id,w.fence,w.lease_until`, cursor, owner, duration.Seconds()).Scan(&l.TaskID, &l.Epoch, &l.Until)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		if e == nil {
			out = &l
		}
		return e
	})
	return
}

// Parent lease operations are distinct from standalone task leases even though
// they use the same ports value.
func (s *Store) RenewParent(ctx context.Context, l ports.TaskLease, d time.Duration) (out ports.TaskLease, err error) {
	if d <= 0 {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		out = l
		e := tx.QueryRow(ctx, `UPDATE ato_cluster.workflows SET lease_until=clock_timestamp()+$1::double precision*interval '1 second'
			WHERE id=$2 AND lease_owner=$3 AND fence=$4 AND lease_until>clock_timestamp() RETURNING lease_until`, d.Seconds(), l.TaskID, l.Owner, l.Epoch).Scan(&out.Until)
		if errors.Is(e, pgx.ErrNoRows) {
			return record.Error(ports.ErrLeaseLost)
		}
		return e
	})
	return
}

func (s *Store) ReleaseParent(ctx context.Context, l ports.TaskLease) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, "UPDATE ato_cluster.workflows SET lease_until=NULL WHERE id=$1 AND lease_owner=$2 AND fence=$3", l.TaskID, l.Owner, l.Epoch)
		return e
	})
}

func (s *Store) parentFence(ctx context.Context, tx pgx.Tx, f ports.ParentFence, allowStop bool) (clusterParent, error) {
	p, e := s.parent(ctx, tx, f.ParentID, true)
	if e != nil {
		return p, e
	}
	if p.lease == nil || f.Owner == "" || p.lease.Owner != f.Owner || p.lease.Epoch != f.Fence {
		return p, record.Error(ports.ErrLeaseLost)
	}
	var valid bool
	if e = tx.QueryRow(ctx, "SELECT $1::timestamptz>clock_timestamp()", p.lease.Until).Scan(&valid); e != nil {
		return p, e
	}
	if !valid {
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

func (s *Store) verifyParentNode(ctx context.Context, tx pgx.Tx, p clusterParent, name string, node ports.NodeBinding) error {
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

func (s *Store) verifyParentBinding(ctx context.Context, tx pgx.Tx, p record.Parent, id ports.NodeID, expected ports.InstanceID) error {
	var instance *ports.InstanceID
	var binding record.Object
	if e := tx.QueryRow(ctx, "SELECT instance_id,binding FROM ato_cluster.nodes WHERE node_id=$1", id).Scan(&instance, &binding); e != nil {
		return e
	}
	if instance == nil || *instance == "" || expected != "" && *instance != expected {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	if expected != "" && s.NodeTokenSHA != "" {
		var token ports.SHA256
		if e := tx.QueryRow(ctx, `SELECT COALESCE(policy->'nodes'->$1::text->>'token_sha256','')
			FROM ato_cluster.meta WHERE singleton`, id).Scan(&token); e != nil {
			return e
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(s.NodeTokenSHA)) != 1 {
			return record.Error(ports.ErrForbidden)
		}
	}
	if frozenInstance := p.Instances[id]; frozenInstance != "" && frozenInstance != *instance {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	pinned, ok := p.Definition.NodeRepositories[id]
	current := record.Get[nodeRepository](binding, string(pinned.Alias))
	if !ok || current.Root != pinned.Root || current.Key != pinned.Key || pinned.Root == "" || pinned.Key == "" {
		return record.Error(ports.ErrBindingChanged)
	}
	if current.Owner != "" && expected == "" {
		return requireParentGrant(ctx, tx, p.Task.Owner, id, pinned.Alias)
	}
	return nil
}

func (s *Store) FenceParent(ctx context.Context, f ports.ParentFence, node ports.NodeBinding) (out ports.ParentSnapshot, err error) {
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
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

func checkClusterTaskCollision(ctx context.Context, tx pgx.Tx, id ports.TaskID) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.tasks WHERE task_id=$1 UNION ALL
		SELECT 1 FROM ato_cluster.workflows WHERE id=$1 UNION ALL SELECT 1 FROM ato_cluster.workflow_tasks WHERE task_id=$1)`, id).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return record.Error(ports.ErrTaskIDCollision)
	}
	return nil
}

func (s *Store) saveParent(ctx context.Context, tx pgx.Tx, p record.Parent) error {
	doc, e := p.PrepareSave(s.Codec)
	if e != nil {
		return e
	}
	return changed(ctx, tx, ports.ErrLeaseLost, `UPDATE ato_cluster.workflows SET state=$1::jsonb,
		updated_at=extract(epoch from clock_timestamp()) WHERE id=$2 AND control_epoch=$3`, doc, p.Task.ID, p.Epoch)
}

func (s *Store) SaveTransition(ctx context.Context, m ports.ParentTransition) error {
	return s.writeTransition(ctx, m, nil)
}
func (s *Store) CommitMemberSuccessor(ctx context.Context, m ports.ParentTransition, t task.FrozenTransfer, seed *ports.BudgetHistory) error {
	return s.writeTransition(ctx, m, &budget.MemberChange{Transfer: t, Seed: seed})
}
func (s *Store) writeTransition(ctx context.Context, m ports.ParentTransition, member *budget.MemberChange) error {
	if m.Lease == nil || m.Before.Task.ID != m.After.Task.ID || m.Lease.TaskID != m.Before.Task.ID {
		return record.Error(ports.ErrLeaseLost)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if member != nil {
			if err := requireAdmission(ctx, tx); err != nil {
				return err
			}
		}
		placement, e := s.parent(ctx, tx, m.Before.Task.ID, false)
		if e != nil {
			return e
		}
		// Acquire identity advisory locks before node and parent row locks. Task
		// admission follows identity -> node -> task, so keeping the same order
		// here avoids an identity/node AB-BA deadlock during DAG expansion.
		state, additions, e := placement.DecodeGraphTransition(m, member.Intent())
		if e != nil {
			return e
		}
		if e = state.Prepare(s.Codec); e != nil {
			return e
		}
		ids := make([]ports.TaskID, len(additions))
		for i, child := range additions {
			ids[i] = child.Task.ID
		}
		slices.Sort(ids)
		for _, id := range ids {
			if e = s.requestLock(ctx, tx, ports.RequestIntent{Operation: "task_identity", Key: ports.RequestKey(id)}); e != nil {
				return e
			}
		}
		if e = lockParentNodes(ctx, tx, placement.Definition.NodeRepositories); e != nil {
			return e
		}
		f := ports.ParentFence{ParentID: m.Before.Task.ID, ControlEpoch: m.Before.Epoch, Fence: m.Lease.Epoch, Owner: m.Lease.Owner}
		p, e := s.parentFence(ctx, tx, f, true)
		if e != nil {
			return e
		}
		if e = s.checkParentEffect(ctx, tx, p, m.Command); e != nil {
			return e
		}
		state, additions, e = p.GraphTransition(s.Codec, m, ports.ErrBusy, ports.ErrStaleRequest, member.Intent())
		if e != nil {
			return e
		}
		for _, child := range additions {
			if e = checkClusterTaskCollision(ctx, tx, child.Task.ID); e != nil {
				return e
			}
			if _, e = tx.Exec(ctx, "INSERT INTO ato_cluster.workflow_tasks(task_id,workflow_id,name) VALUES($1,$2,$3)", child.Task.ID, p.Task.ID, child.Task.ChildName); e != nil {
				return e
			}
		}
		if member != nil {
			loc := member.Transfer.Transfer.Run.Head.Location
			if p.Definition.Placement(loc.Key.Child, false) != loc.Site.Node.Node || p.Definition.NodeRepositories[loc.Site.Node.Node] != member.Transfer.Old.Spec.Repo || loc.Site.Node.Cluster != s.Cluster {
				return record.Error(ports.ErrBindingChanged)
			}
			if e = requireParentOwner(ctx, tx, p, loc.Site.Node); e != nil {
				return e
			}
			if e = s.verifyParentNode(ctx, tx, p, loc.Key.Child, loc.Site.Node); e != nil {
				return e
			}
		}
		if e = s.BudgetQuery(ctx, tx).GraphBudgets(p.Parent, state, member); e != nil {
			return e
		}
		if e = s.saveParentSlots(ctx, tx, p, state); e != nil {
			return e
		}
		p.Parent = state
		if e = s.saveParent(ctx, tx, state); e != nil {
			return e
		}
		if e = s.traceDAG(ctx, tx, p.Task.ID, record.ParentTrace(m.Before, m.After)); e != nil {
			return e
		}
		if e = s.registerLifecycleDAGLaunches(ctx, tx, p, m.Before, m.After); e != nil {
			return e
		}
		if p.Stop && !m.After.Stop {
			return changed(ctx, tx, ports.ErrLeaseLost, `UPDATE ato_cluster.workflows SET stop_requested=false,control_epoch=control_epoch+1
				WHERE id=$1 AND control_epoch=$2 AND stop_requested`, p.Task.ID, p.Epoch)
		}
		return nil
	})
}

func (s *Store) RequestParentStop(ctx context.Context, id ports.TaskID, epoch ports.Epoch) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		p, e := s.parent(ctx, tx, id, true)
		if e != nil {
			return e
		}
		if already, err := p.ValidateStop(epoch, ports.ErrStaleRequest); err != nil || already {
			return err
		}
		if err := s.traceDAG(ctx, tx, id, record.StopTrace(ctx, id)); err != nil {
			return err
		}
		return fenceParentStop(ctx, tx, p)
	})
}

func fenceParentStop(ctx context.Context, tx pgx.Tx, p clusterParent) error {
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
	return changed(ctx, tx, ports.ErrStaleRequest, `UPDATE ato_cluster.workflows
		SET stop_requested=true,control_epoch=control_epoch+1,updated_at=$3,state=$4::jsonb
		WHERE id=$1 AND control_epoch=$2`, p.Task.ID, p.Epoch, unix, doc)
}

func (s *Store) AppendParentInput(ctx context.Context, b ports.TaskBinding, i ports.RequestIntent, r ports.InputAddRequest) (out ports.InputRecord, err error) {
	if i.Operation != "input_add" || r.Key == nil || *r.Key != i.Key {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if e := s.requestLock(ctx, tx, i); e != nil {
			return e
		}
		d, e := s.request(ctx, tx, i)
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
		p, e := s.parent(ctx, tx, b.RootID(), true)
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
		if e = s.saveRequest(ctx, tx, i, doc); e != nil {
			return e
		}
		out = value
		return nil
	})
	return
}

func (s *Store) ReadParentInputs(ctx context.Context, b ports.TaskBinding) (out []ports.InputRecord, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		p, e := s.parent(ctx, tx, b.RootID(), false)
		if e != nil {
			return e
		}
		out, e = p.ReadInputs(b)
		return e
	})
	return
}

func (s *Store) ReadReceipts(ctx context.Context, actor ports.PrincipalID, r ports.ReceiptsRequest) (out ports.ReceiptsView, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		p, e := s.parent(ctx, tx, r.ParentID, false)
		if e != nil {
			return e
		}
		out, e = p.ReadReceipts(s.Codec, actor, r)
		return e
	})
	return
}

func (s *Store) AcknowledgeReceipt(ctx context.Context, actor ports.PrincipalID, r ports.ReceiptAckRequest) (out ports.ConsumerPosition, err error) {
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		p, e := s.parent(ctx, tx, r.ParentID, true)
		if e != nil {
			return e
		}
		if r.FollowThrough != nil {
			if e := checkClusterAnswers(ctx, tx, &p.Parent, ""); e != nil {
				return e
			}
			var now time.Time
			if e := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); e != nil {
				return e
			}
			pos, updated, e := p.AcknowledgeFollowThrough(actor, r, now.UTC())
			out = pos
			if e == nil && updated {
				e = saveParentOutbox(ctx, tx, &p.Parent)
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
func (s *Store) WithParentFence(ctx context.Context, f ports.ParentFence, node ports.NodeBinding, allowStop bool, fn func(context.Context, ports.ParentSnapshot) error) error {
	if fn == nil {
		return record.Error(ports.ErrUsage)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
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
		if !allowStop && f.ChildName != "" {
			child, err := p.Child(f.ChildName)
			if err != nil {
				return err
			}
			if child.State == "launching" || child.State == "resuming" || child.State == "preparing" || child.State == "reserved" {
				if err = requireParentOwner(ctx, tx, p, node); err != nil {
					return err
				}
				if err = requireParentLaunchSlot(ctx, tx, p.Task.ID, f.ChildName, node.Node); err != nil {
					return err
				}
			}
		}
		return fn(ctx, p.ParentSnapshot)
	})
}

// ClaimGraphRepair claims the scheduler lease for one authorized parent,
// including a completed parent whose current product is being replaced.
func (s *Store) ClaimGraphRepair(ctx context.Context, id ports.TaskID, owner ports.OwnerID, duration time.Duration) (out ports.TaskLease, err error) {
	if owner == "" || duration <= 0 {
		return out, record.Error(ports.ErrUsage)
	}
	out.TaskID, out.Owner = id, owner
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		e := tx.QueryRow(ctx, `UPDATE ato_cluster.workflows w SET lease_owner=$2,fence=w.fence+1,
     lease_until=clock_timestamp()+$3::double precision*interval '1 second'
     WHERE w.id=$1 AND (w.lease_until IS NULL OR w.lease_until<=clock_timestamp())
     RETURNING w.fence,w.lease_until`, id, owner, duration.Seconds()).Scan(&out.Epoch, &out.Until)
		if errors.Is(e, pgx.ErrNoRows) {
			return record.Error(ports.ErrBusy)
		}
		return e
	})
	return
}

func requireParentOwner(ctx context.Context, tx pgx.Tx, p clusterParent, node ports.NodeBinding) error {
	return requireParentGrant(ctx, tx, p.Task.Owner, node.Node, p.Task.Repository.Alias)
}

func requireParentGrant(ctx context.Context, tx pgx.Tx, principal ports.PrincipalID, node ports.NodeID, repo ports.RepoAlias) error {
	var allowed bool
	err := tx.QueryRow(ctx, `SELECT COALESCE(
		(policy->'principals'->$1::text->'grants'->$2::text) ? $3::text, false) OR (`+managedNodeGrant+` AND EXISTS(
			SELECT 1 FROM ato_cluster.nodes n WHERE n.node_id=$2
			AND n.binding->$3::text->>'owner'=$1))
		FROM ato_cluster.meta WHERE singleton`, principal, node, repo).Scan(&allowed)
	if err == nil && !allowed {
		return record.Error(ports.ErrForbidden)
	}
	return err
}

func requireParentLaunchSlot(ctx context.Context, tx pgx.Tx, id ports.TaskID, name string, node ports.NodeID) error {
	if err := requireAdmission(ctx, tx); err != nil {
		return err
	}
	var reserved bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.workflow_slots
		WHERE workflow_id=$1 AND name=$2 AND node_id=$3)`, id, name, node).Scan(&reserved)
	if err == nil && !reserved {
		return record.Error(ports.ErrNodeCapacity)
	}
	return err
}
