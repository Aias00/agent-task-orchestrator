package postgres

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/jackc/pgx/v5"
)

var _ ports.ParentAuthority = (*Store)(nil)
var _ ports.ClusterParentTx = (*Store)(nil)

const parentSelect = `SELECT id,owner,spec,spec_digest,state,stop_requested,control_epoch,updated_at,lease_owner,fence,lease_until,created_at FROM ato_cluster.workflows`
const parentActive = `(w.state->>'status' NOT IN ('completed','stopped','blocked','waiting_input')
	OR (w.stop_requested AND w.state->>'status'<>'stopped') OR EXISTS(SELECT 1 FROM ato_cluster.workflow_commands c
	WHERE c.workflow_id=w.id AND c.state IN ('pending','executing','unknown')))`

// The frozen capability view is historical. After the same-window cutover,
// a retained parent can take a new lease once its old execution sites have
// advertised v2 on their pinned instances. Individual RPCs still fence the
// current placement, owner and member before any effect.
const parentTypedScheduler = `NOT EXISTS (SELECT 1 FROM jsonb_each(
	CASE WHEN jsonb_typeof(w.spec->'capabilities')='object' THEN w.spec->'capabilities' ELSE '{}'::jsonb END
	) AS c LEFT JOIN ato_cluster.nodes n ON n.node_id=c.key
	WHERE c.value->>'protocol'='1' AND (
		n.instance_id IS NULL OR n.instance_id='' OR
		n.capabilities->>'protocol' IS DISTINCT FROM ($4::integer)::text OR
		n.heartbeat IS NULL OR n.heartbeat<=clock_timestamp()-interval '90 seconds' OR
		(nullif(c.value->>'instance_id','') IS NOT NULL AND n.instance_id<>c.value->>'instance_id')
	))`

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
	return p, p.Verify(s.Codec)
}

func (s *Store) Parent(ctx context.Context, id ports.TaskID) (out ports.ParentSnapshot, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error { p, e := s.parent(ctx, tx, id, false); out = p.ParentSnapshot; return e })
	return
}

func (s *Store) parentRequest(ctx context.Context, tx pgx.Tx, i ports.RequestIntent) (*clusterParent, error) {
	if i.Caller.Principal == "" || i.Key == "" || i.Digest == "" {
		return nil, record.Error(ports.ErrUsage)
	}
	var id ports.TaskID
	var digest ports.SHA256
	e := tx.QueryRow(ctx, "SELECT id,request_digest FROM ato_cluster.workflows WHERE owner=$1 AND request_key=$2", i.Caller.Principal, i.Key).Scan(&id, &digest)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if digest != i.Digest {
		return nil, record.Error(ports.ErrRequestConflict)
	}
	p, e := s.parent(ctx, tx, id, false)
	return &p, e
}

func (s *Store) FindParentRequest(ctx context.Context, i ports.RequestIntent) (out *ports.ParentSnapshot, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		p, e := s.parentRequest(ctx, tx, i)
		if p != nil && e == nil {
			out = &p.ParentSnapshot
		}
		return e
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
		id, e := record.ID("task")
		if e != nil {
			return e
		}
		p, e := record.ParentForCreate(s.Codec, a, ports.TaskID(id), "cluster", s.Cluster)
		if e != nil {
			return e
		}
		ids := []ports.TaskID{p.Task.ID, p.Final.Task.ID}
		for _, c := range p.Children {
			ids = append(ids, c.Task.ID)
		}
		slices.Sort(ids)
		if len(slices.Compact(slices.Clone(ids))) != len(ids) {
			return record.Error(ports.ErrTaskIDCollision)
		}
		for _, id := range ids {
			if e = s.requestLock(ctx, tx, ports.RequestIntent{Operation: "task_identity", Key: ports.RequestKey(id)}); e != nil {
				return e
			}
			var exists bool
			if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.tasks WHERE task_id=$1 UNION ALL
				SELECT 1 FROM ato_cluster.workflows WHERE id=$1 UNION ALL SELECT 1 FROM ato_cluster.workflow_tasks WHERE task_id=$1)`, id).Scan(&exists); e != nil {
				return e
			}
			if exists {
				return record.Error(ports.ErrTaskIDCollision)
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
		if err := s.bindIngress(ctx, tx, p.Task, nil); err != nil {
			return err
		}
		if err := s.traceDAG(ctx, tx, p.Task.ID, append([]ports.LifecycleEntry{{TaskID: p.Task.ID, Kind: "parent_admitted",
			State: string(p.Status)}}, record.ParentTrace(ports.ParentSnapshot{}, p.ParentSnapshot)...)); err != nil {
			return err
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
			AND ($1::text IS NULL OR w.id>$1) AND (w.lease_until IS NULL OR w.lease_until<=clock_timestamp()) AND `+parentActive+" AND "+parentTypedScheduler+`
			ORDER BY w.id FOR UPDATE SKIP LOCKED LIMIT 1) UPDATE ato_cluster.workflows w SET
			lease_owner=$2,fence=w.fence+1,lease_until=clock_timestamp()+$3::double precision*interval '1 second'
			FROM candidate c WHERE c.id=w.id RETURNING w.id,w.fence,w.lease_until`, cursor, owner, duration.Seconds(), nodeProtocol).Scan(&l.TaskID, &l.Epoch, &l.Until)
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
	if name == record.Final {
		n := p.Definition.FinalExecution
		if integration {
			n = p.Definition.Integration
		}
		if n != nil && *n != "" {
			return *n, nil
		}
	} else {
		for _, c := range p.Definition.Children {
			if c.Name == name && c.Execution != nil && *c.Execution != "" {
				return *c.Execution, nil
			}
		}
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
	var instance *ports.InstanceID
	var binding record.Object
	if e = tx.QueryRow(ctx, "SELECT instance_id,binding FROM ato_cluster.nodes WHERE node_id=$1", node.Node).Scan(&instance, &binding); e != nil {
		return e
	}
	if instance == nil || *instance != node.Instance {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	if s.NodeTokenSHA != "" {
		var token ports.SHA256
		if e = tx.QueryRow(ctx, `SELECT COALESCE(policy->'nodes'->$1::text->>'token_sha256','')
			FROM ato_cluster.meta WHERE singleton`, node.Node).Scan(&token); e != nil {
			return e
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(s.NodeTokenSHA)) != 1 {
			return record.Error(ports.ErrForbidden)
		}
	}
	spec := record.Get[record.Object](record.Object{"spec": p.SpecDoc}, "spec")
	capabilities := record.Get[map[ports.NodeID]record.Object](spec, "capabilities")
	if frozenInstance := record.Get[ports.InstanceID](capabilities[node.Node], "instance_id"); frozenInstance != "" && frozenInstance != node.Instance {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	frozen := record.Get[map[ports.NodeID]nodeRepository](spec, "bindings")
	pinned, ok := frozen[node.Node]
	alias := record.Get[string](spec, "repo_alias")
	current := record.Get[nodeRepository](binding, alias)
	if !ok || current != pinned || pinned.Root == "" || pinned.Key == "" {
		return record.Error(ports.ErrBindingChanged)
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

func (s *Store) saveParent(ctx context.Context, tx pgx.Tx, p clusterParent) error {
	if e := p.Capture(s.Codec); e != nil {
		return e
	}
	p.CaptureParentNotifications(s.Codec, time.Now().UTC())
	doc, e := p.EncodeState()
	if e != nil {
		return e
	}
	return changed(ctx, tx, ports.ErrLeaseLost, `UPDATE ato_cluster.workflows SET state=$1::jsonb,
		updated_at=extract(epoch from clock_timestamp()) WHERE id=$2 AND control_epoch=$3`, doc, p.Task.ID, p.Epoch)
}

func (s *Store) SaveTransition(ctx context.Context, m ports.ParentTransition) error {
	if m.Lease == nil || m.Before.Task.ID != m.After.Task.ID || m.Lease.TaskID != m.Before.Task.ID {
		return record.Error(ports.ErrLeaseLost)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		placement, e := s.parent(ctx, tx, m.Before.Task.ID, false)
		if e != nil {
			return e
		}
		if e = lockParentNodes(ctx, tx, placement.Definition.NodeRepositories); e != nil {
			return e
		}
		f := ports.ParentFence{ParentID: m.Before.Task.ID, ControlEpoch: m.Before.Epoch, Fence: m.Lease.Epoch, Owner: m.Lease.Owner}
		p, e := s.parentFence(ctx, tx, f, true)
		if e != nil {
			return e
		}
		same, e := p.SameState(s.Codec, m.Before.Document)
		if e != nil {
			return e
		}
		if !same || p.Stop != m.Before.Stop || (!p.Stop && m.After.Stop) {
			return record.Error(ports.ErrBusy)
		}
		if p.Stop && !m.After.Stop && m.After.Epoch != p.Epoch+1 {
			return record.Error(ports.ErrStaleRequest)
		}
		state, e := record.DecodeParent(p.Task.ID, p.Task.Owner, string(p.SpecDoc), p.SpecDigest, string(m.After.Document), p.Stop, p.Epoch, record.Now())
		if e != nil {
			return e
		}
		if state.Backend != p.Backend || state.Cluster != p.Cluster || state.Mirror || !record.SameParentOrigin(p.Parent, state) {
			return record.Error(ports.ErrBindingChanged)
		}
		additions, e := record.GraphAdditions(p.Parent, state)
		if e != nil {
			return e
		}
		if (len(p.Graph) != len(state.Graph)) != m.GraphChange {
			return record.Error(ports.ErrBindingChanged)
		}
		for _, child := range additions {
			id := child.Task.ID
			if e = s.requestLock(ctx, tx, ports.RequestIntent{Operation: "task_identity", Key: ports.RequestKey(id)}); e != nil {
				return e
			}
			var exists bool
			if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.tasks WHERE task_id=$1 UNION ALL
                SELECT 1 FROM ato_cluster.workflows WHERE id=$1 UNION ALL SELECT 1 FROM ato_cluster.workflow_tasks WHERE task_id=$1)`, id).Scan(&exists); e != nil {
				return e
			}
			if exists {
				return record.Error(ports.ErrTaskIDCollision)
			}
			if _, e = tx.Exec(ctx, "INSERT INTO ato_cluster.workflow_tasks(task_id,workflow_id,name) VALUES($1,$2,$3)", id, p.Task.ID, child.Task.ChildName); e != nil {
				return e
			}
		}
		if e = s.saveParentSlots(ctx, tx, p, state); e != nil {
			return e
		}
		state.Notifications = p.Notifications
		if e = state.TrackTaskTimes(s.Codec, &p.Parent, state.Updated); e != nil {
			return e
		}
		if p.Stop != m.After.Stop {
			state.MarkTaskUpdated(state.Task.ID, state.Updated)
		}
		p.Parent = state
		if e = s.saveParent(ctx, tx, p); e != nil {
			return e
		}
		if err := s.traceDAG(ctx, tx, p.Task.ID, record.ParentTrace(m.Before, m.After)); err != nil {
			return err
		}
		if err := s.registerLifecycleDAGLaunches(ctx, tx, p, m.Before, m.After); err != nil {
			return err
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
		if p.Epoch != epoch {
			return record.Error(ports.ErrStaleRequest)
		}
		if p.Stop {
			return nil
		}
		return fenceParentStop(ctx, tx, id, epoch)
	})
}

func fenceParentStop(ctx context.Context, tx pgx.Tx, id ports.TaskID, epoch ports.Epoch) error {
	return changed(ctx, tx, ports.ErrStaleRequest, `UPDATE ato_cluster.workflows
		SET stop_requested=true,control_epoch=control_epoch+1,
			updated_at=extract(epoch FROM statement_timestamp()),
			state=CASE WHEN stop_requested AND state ? 'stop_requested_at' THEN state
				ELSE jsonb_set(state, '{stop_requested_at}', to_jsonb(extract(epoch FROM statement_timestamp()))) END
		WHERE id=$1 AND control_epoch=$2`, id, epoch)
}

func (s *Store) ReserveChildSlot(ctx context.Context, slot ports.ParentSlot) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		var ready bool
		var instance *ports.InstanceID
		if e := tx.QueryRow(ctx, `SELECT instance_id,coalesce(heartbeat>clock_timestamp()-interval '90 seconds',false)
			FROM ato_cluster.nodes WHERE node_id=$1 FOR UPDATE`, slot.Node.Node).Scan(&instance, &ready); e != nil {
			return e
		}
		p, e := s.parentFence(ctx, tx, slot.Fence, false)
		if e != nil {
			return e
		}
		if e = s.verifyParentNode(ctx, tx, p, slot.Fence.ChildName, slot.Node); e != nil {
			return e
		}
		var exists bool
		if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.workflow_slots WHERE workflow_id=$1 AND name=$2 AND node_id=$3)`,
			p.Task.ID, slot.Fence.ChildName, slot.Node.Node).Scan(&exists); e != nil {
			return e
		}
		if exists {
			return nil
		}
		if !ready || instance == nil {
			return record.Error(ports.ErrNodeUnavailable)
		}
		if e = requireAdmission(ctx, tx); e != nil {
			return e
		}
		if _, e = capacity(ctx, tx, slot.Node.Node); e != nil {
			return e
		}
		_, e = tx.Exec(ctx, "INSERT INTO ato_cluster.workflow_slots(workflow_id,name,node_id) VALUES($1,$2,$3)", p.Task.ID, slot.Fence.ChildName, slot.Node.Node)
		return e
	})
}

func (s *Store) ReleaseChildSlot(ctx context.Context, slot ports.ParentSlot, r ports.ChildReport) error {
	var observation struct {
		State   string       `json:"state"`
		Run     *ports.RunID `json:"run_id"`
		Settled *float64     `json:"settled_at"`
	}
	if json.Unmarshal(r.Document, &observation) != nil || observation.State != r.State {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		p, e := s.parentFence(ctx, tx, slot.Fence, true)
		if e != nil {
			return e
		}
		if e = s.verifyParentNode(ctx, tx, p, slot.Fence.ChildName, slot.Node); e != nil {
			return e
		}
		c, e := p.Child(slot.Fence.ChildName)
		if e != nil {
			return e
		}
		switch observation.State {
		case "absent", "prepared":
			if c.RunID != nil || observation.Run != nil || r.Run != nil || c.State == "running" || c.State == "launching" {
				return record.Error(ports.ErrBindingChanged)
			}
		case "settled", "verified", "blocked", "waiting_input", "stopped":
			if r.Run == nil || r.Run.State != ports.RunSettled || observation.Settled == nil ||
				r.Run.Binding.Task.ID != c.Task.ID || r.Run.Binding.Task.Generation == nil || *r.Run.Binding.Task.Generation != c.Generation ||
				!record.Equal(c.RunID, &r.Run.Binding.RunID) || !record.Equal(c.RunID, observation.Run) {
				return record.Error(ports.ErrBindingChanged)
			}
		default:
			return record.Error(ports.ErrExecutionUnknown)
		}
		_, e = tx.Exec(ctx, "DELETE FROM ato_cluster.workflow_slots WHERE workflow_id=$1 AND name=$2 AND node_id=$3", p.Task.ID, slot.Fence.ChildName, slot.Node.Node)
		return e
	})
}

func parentID(b ports.TaskBinding) ports.TaskID {
	if b.ParentID != nil {
		return *b.ParentID
	}
	return b.ID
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
			return e
		}
		p, e := s.parent(ctx, tx, parentID(b), true)
		if e != nil {
			return e
		}
		value, updated, e := p.Append(s.Codec, b, i, r)
		if e != nil {
			return e
		}
		if updated {
			if e = s.saveParent(ctx, tx, p); e != nil {
				return e
			}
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
		p, e := s.parent(ctx, tx, parentID(b), false)
		if e != nil {
			return e
		}
		n, e := p.Target(b)
		if e != nil {
			return e
		}
		out, e = record.ParentInputs(n)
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
		pos, updated, e := p.Acknowledge(s.Codec, actor, r)
		if e != nil {
			return e
		}
		if updated {
			if e = s.saveParent(ctx, tx, p); e != nil {
				return e
			}
		}
		out = pos
		return nil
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
     WHERE w.id=$1 AND (w.lease_until IS NULL OR w.lease_until<=clock_timestamp()) AND `+parentTypedScheduler+`
     RETURNING w.fence,w.lease_until`, id, owner, duration.Seconds(), nodeProtocol).Scan(&out.Epoch, &out.Until)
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
