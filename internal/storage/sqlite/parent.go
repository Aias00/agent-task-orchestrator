package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

const activeParents = `(status NOT IN ('completed','stopped','blocked','waiting_input') OR (stop_requested=1 AND status<>'stopped'))
	AND COALESCE(json_extract(state_json,'$.cluster_mirror'),0)=0`

const parentDDL = `CREATE TABLE workflows(
	id TEXT PRIMARY KEY, owner TEXT NOT NULL, request_key TEXT NOT NULL, request_digest TEXT NOT NULL,
	spec_json TEXT NOT NULL, spec_digest TEXT NOT NULL, state_json TEXT NOT NULL, stop_requested INTEGER NOT NULL DEFAULT 0,
	control_epoch INTEGER NOT NULL DEFAULT 0, created_at REAL NOT NULL, updated_at REAL NOT NULL, status TEXT NOT NULL, UNIQUE(owner,request_key));
	CREATE INDEX workflows_status ON workflows(status,stop_requested,created_at);
	CREATE TABLE workflow_tasks(task_id TEXT PRIMARY KEY,workflow_id TEXT NOT NULL);
	CREATE INDEX workflow_tasks_workflow ON workflow_tasks(workflow_id);`

type Parents struct {
	*database
	taskDB    string
	codec     ports.ContractCodec
	lifecycle bool
}

var _ ports.ParentAuthority = (*Parents)(nil)
var _ ports.ParentLeaseAuthority = (*Parents)(nil)

func ParentPath(taskDB string) string {
	return strings.TrimSuffix(taskDB, filepath.Ext(taskDB)) + "-workflows.db"
}

func parentLocks(path string) string { return strings.TrimSuffix(path, filepath.Ext(path)) + "-locks" }

func InitializeParents(ctx context.Context, taskDB string) error {
	return parentSchema(ctx, taskDB, true, false)
}
func MigrateParents(ctx context.Context, taskDB string, rollback bool) error {
	return parentSchema(ctx, taskDB, false, rollback)
}

func parentSchema(ctx context.Context, taskDB string, create, rollback bool) error {
	path := ParentPath(taskDB)
	lease, e := lock(ctx, filepath.Join(parentLocks(path), "schema.lock"), true, true)
	if e != nil {
		return e
	}
	defer lease.Release()
	return initialize(ctx, path, create, func(tx *sql.Tx, v int) error {
		if rollback {
			var revised bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflows WHERE json_type(state_json,'$.graph_revisions') IS NOT NULL)").Scan(&revised); err != nil {
				return err
			}
			if revised {
				return record.Error(ports.ErrRuntimeHandoverIncompatible)
			}
			if v == 2 {
				return nil
			}
			if v != ports.ParentSchemaVersion {
				return record.Error(ports.ErrUnsupportedVersion)
			}
			if _, e := tx.ExecContext(ctx, "DROP INDEX IF EXISTS workflows_active"); e != nil {
				return e
			}
			return setVersion(ctx, tx, 2)
		}
		switch v {
		case ports.ParentSchemaVersion:
			return nil
		case 0:
			if !create {
				return record.Error(ports.ErrUnsupportedVersion)
			}
			if _, e := tx.ExecContext(ctx, parentDDL); e != nil {
				return e
			}
		case 2:
			if create {
				return record.Error(ports.ErrUnsupportedVersion)
			}
			if _, e := tx.ExecContext(ctx, "DROP INDEX IF EXISTS workflows_active"); e != nil {
				return e
			}
		default:
			return record.Error(ports.ErrUnsupportedVersion)
		}
		if _, e := tx.ExecContext(ctx, "CREATE INDEX workflows_active ON workflows(created_at DESC,id) WHERE "+activeParents); e != nil {
			return e
		}
		return setVersion(ctx, tx, ports.ParentSchemaVersion)
	})
}

func OpenParents(ctx context.Context, taskDB string, codec ports.ContractCodec, readonly bool) (*Parents, error) {
	path := ParentPath(taskDB)
	db, e := open(ctx, path, ports.ParentSchemaVersion, ports.ErrUnsupportedVersion, readonly)
	if readonly && record.Is(e, ports.ErrUnsupportedVersion) {
		db, e = open(ctx, path, 2, ports.ErrUnsupportedVersion, true)
	}
	if e != nil {
		return nil, e
	}
	return &Parents{database: db, taskDB: taskDB, codec: codec}, nil
}

const parentFields = `id,owner,spec_json,spec_digest,state_json,stop_requested,control_epoch,updated_at,created_at`

func (s *Parents) scanParent(row scanner) (record.Parent, error) {
	var id ports.TaskID
	var owner ports.PrincipalID
	var spec, state string
	var digest ports.SHA256
	var stop bool
	var epoch ports.Epoch
	var at float64
	var created *float64
	if e := row.Scan(&id, &owner, &spec, &digest, &state, &stop, &epoch, &at, &created); e != nil {
		return record.Parent{}, e
	}
	p, e := record.DecodeParent(id, owner, spec, digest, state, stop, epoch, at)
	if e != nil {
		return p, e
	}
	if e = p.Verify(s.codec); e != nil {
		return p, e
	}
	p.CreatedAt = record.StoredTime(created)
	return p, nil
}

func (s *Parents) parent(ctx context.Context, tx *sql.Tx, id ports.TaskID) (record.Parent, error) {
	return s.scanParent(tx.QueryRowContext(ctx, "SELECT "+parentFields+" FROM workflows WHERE id=?", id))
}

func (s *Parents) Parent(ctx context.Context, id ports.TaskID) (out ports.ParentSnapshot, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		p, err := s.parent(ctx, tx, id)
		out = p.ParentSnapshot
		if err != nil || !p.Stop || !s.lifecycle {
			return err
		}
		var at float64
		err = tx.QueryRowContext(ctx, `SELECT at FROM lifecycle_parent WHERE parent=? AND kind='parent_stop_requested' ORDER BY seq DESC LIMIT 1`, id).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err == nil {
			when := record.Time(at).UTC()
			out.StopAt = &when
		}
		return err
	})
	return
}

// ParentStopped is used in the member executor's polling loop.
func (s *Parents) ParentStopped(ctx context.Context, id ports.TaskID) (out bool, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT stop_requested FROM workflows WHERE id=?", id).Scan(&out)
		if errors.Is(err, sql.ErrNoRows) {
			return record.Error(ports.ErrNotFound)
		}
		return err
	})
	return
}

func (s *Parents) find(ctx context.Context, tx *sql.Tx, i ports.RequestIntent) (*record.Parent, error) {
	if i.Key == "" || i.Caller.Principal == "" || i.Digest == "" {
		return nil, record.Error(ports.ErrUsage)
	}
	var id ports.TaskID
	var d ports.SHA256
	e := tx.QueryRowContext(ctx, "SELECT id,request_digest FROM workflows WHERE owner=? AND request_key=?", i.Caller.Principal, i.Key).Scan(&id, &d)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if d != i.Digest {
		return nil, record.Error(ports.ErrRequestConflict)
	}
	p, e := s.parent(ctx, tx, id)
	if e == nil && (p.Mirror || p.Backend != "local") {
		return nil, record.Error(ports.ErrForbidden)
	}
	return &p, e
}

func (s *Parents) FindParentRequest(ctx context.Context, i ports.RequestIntent) (out *ports.ParentSnapshot, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		p, e := s.find(ctx, tx, i)
		if p != nil && e == nil {
			out = &p.ParentSnapshot
		}
		return e
	})
	return
}

func (s *Parents) CreateParent(ctx context.Context, a ports.ParentAdmission) (out ports.ParentSnapshot, err error) {
	if s.writer == nil {
		return out, record.Error(ports.ErrForbidden)
	}
	var existing *ports.ParentSnapshot
	existing, err = s.FindParentRequest(ctx, a.Request)
	if err != nil {
		return out, err
	}
	if existing != nil {
		if attempt := ports.Ingress(ctx); attempt != nil {
			attempt.Duplicate = true
		}
		return *existing, nil
	}
	maintenance, e := lock(ctx, s.taskDB+".maintenance.lock", false, true)
	if e != nil {
		return out, e
	}
	defer maintenance.Release()
	local, e := open(ctx, s.taskDB, ports.LocalSchemaVersion, ports.ErrLocalSchemaMismatch, true)
	if e != nil {
		return out, e
	}
	defer local.Close()
	err = s.write(ctx, func(tx *sql.Tx) error {
		prior, e := s.find(ctx, tx, a.Request)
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
		var retired bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflows WHERE id LIKE 'workflow-%' AND status NOT IN ('completed','stopped')
			AND coalesce(json_extract(state_json,'$.cluster_mirror'),0)=0)`).Scan(&retired); e != nil {
			return e
		}
		if retired {
			return record.Error(ports.ErrLegacyTaskState)
		}
		id, e := record.ID("task")
		if e != nil {
			return e
		}
		p, e := record.ParentForCreate(s.codec, a, ports.TaskID(id), "local", "")
		if e != nil {
			return e
		}
		ids := []ports.TaskID{p.Task.ID, p.Final.Task.ID}
		for _, c := range p.Children {
			ids = append(ids, c.Task.ID)
		}
		e = local.read(ctx, func(taskTx *sql.Tx) error {
			if e := admission(ctx, taskTx); e != nil {
				return e
			}
			for _, id := range ids {
				var exists bool
				if e := taskTx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tasks WHERE id=?)", id).Scan(&exists); e != nil {
					return e
				}
				if exists {
					return record.Error(ports.ErrTaskIDCollision)
				}
			}
			return nil
		})
		if e != nil {
			return e
		}
		for _, id := range ids {
			var exists bool
			if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflows WHERE id=? UNION ALL SELECT 1 FROM workflow_tasks WHERE task_id=?)", id, id).Scan(&exists); e != nil {
				return e
			}
			if exists {
				return record.Error(ports.ErrTaskIDCollision)
			}
		}
		now := record.Unix(p.Updated)
		trackParentBoardPhases(&p, nil, now)
		stored, e := p.EncodeState()
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO workflows(id,owner,request_key,request_digest,spec_json,spec_digest,state_json,created_at,updated_at,status)
			VALUES(?,?,?,?,?,?,?,?,?,?)`, p.Task.ID, p.Task.Owner, a.Request.Key, a.Request.Digest, string(p.SpecDoc), p.SpecDigest, stored, now, now, p.Status); e != nil {
			return e
		}
		for _, child := range ids[1:] {
			if _, e = tx.ExecContext(ctx, "INSERT INTO workflow_tasks(task_id,workflow_id) VALUES(?,?)", child, p.Task.ID); e != nil {
				return e
			}
		}
		if err := s.traceParent(ctx, tx, p.Task.ID, append([]ports.LifecycleEntry{{TaskID: p.Task.ID, Kind: "parent_admitted",
			State: string(p.Status), Facts: record.LifecycleAdmission(ctx)}}, record.ParentTrace(ports.ParentSnapshot{}, p.ParentSnapshot)...)); err != nil {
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

func (s *Parents) ResolveMember(ctx context.Context, id ports.TaskID) (out *ports.TaskBinding, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var parent ports.TaskID
		e := tx.QueryRowContext(ctx, "SELECT workflow_id FROM workflow_tasks WHERE task_id=?", id).Scan(&parent)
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
		for _, child := range append(p.Children, p.Final) {
			if child.Task.ID == id {
				out = &child.Task
				return nil
			}
		}
		return record.Error(ports.ErrStateCorrupt)
	})
	return
}

func (s *Parents) ActiveParents(ctx context.Context, cursor *ports.TaskID, limit int) (out []ports.TaskID, err error) {
	if limit < 1 || limit > 100 {
		return nil, record.Error(ports.ErrUsage)
	}
	allowed, restricted := record.RepairParents()
	args := []any{cursor, cursor}
	reopen := ""
	if !restricted || len(allowed) > 0 {
		reopen = ` OR ((json_extract(r.value,'$.reason')='REPAIR_NOT_AUTHORIZED'
			OR (json_extract(r.value,'$.reason')='REPAIR_WORKER_UNAVAILABLE'
				AND coalesce(json_extract(r.value,'$.selection_version'),0)=0))`
		if restricted {
			reopen += " AND workflows.id IN (?" + strings.Repeat(",?", len(allowed)-1) + ")"
			for _, id := range allowed {
				args = append(args, id)
			}
		}
		reopen += ")"
	}
	args = append(args, limit)
	conflict := `status IN ('blocked','waiting_input') AND stop_requested=0
		AND coalesce(json_extract(state_json, '$.cluster_mirror'),0)=0
		AND EXISTS (SELECT 1 FROM json_each(state_json,'$.nodes') n
			LEFT JOIN json_each(n.value,'$.conflict_repairs') r ON r.key =
				'parent-conflict:' || workflows.id || ':' || json_extract(n.value,'$.task_id') || ':' ||
				json_extract(n.value,'$.generation') || ':' || json_extract(n.value,'$.manifest.conflict.previous_head') ||
				':' || json_extract(n.value,'$.manifest.conflict.commit')
			WHERE json_extract(n.value,'$.state')='integration_conflict'
			AND (r.value IS NULL OR json_extract(r.value,'$.state') IN ('running','ready')` + reopen + "))"
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = readRows(ctx, tx, func(row scanner) (ports.TaskID, error) { var id ports.TaskID; e := row.Scan(&id); return id, e },
			"SELECT id FROM workflows WHERE id LIKE 'task-%' AND (? IS NULL OR id>?) AND (("+activeParents+") OR ("+conflict+")) ORDER BY id LIMIT ?", args...)
		return err
	})
	return
}

func (s *Parents) AcquireParentLease(ctx context.Context, id ports.TaskID, wait bool) (ports.FileLease, error) {
	if s.writer == nil {
		return nil, record.Error(ports.ErrForbidden)
	}
	if !taskIDPattern.MatchString(string(id)) {
		return nil, record.Error(ports.ErrInvalidID)
	}
	e := s.read(ctx, func(tx *sql.Tx) error {
		p, e := s.parent(ctx, tx, id)
		if e == nil && (p.Mirror || p.Backend != "local") {
			return record.Error(ports.ErrForbidden)
		}
		return e
	})
	if e != nil {
		return nil, e
	}
	return lock(ctx, filepath.Join(parentLocks(s.path), string(id)+".lock"), true, wait)
}

func (s *Parents) saveParent(ctx context.Context, tx *sql.Tx, p record.Parent) error {
	if p.Mirror || p.Backend != "local" {
		return record.Error(ports.ErrForbidden)
	}
	if e := p.Capture(s.codec); e != nil {
		return e
	}
	p.CaptureParentNotifications(s.codec, time.Now().UTC())
	doc, e := p.EncodeState()
	if e != nil {
		return e
	}
	return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE workflows SET state_json=?,status=?,updated_at=?
		WHERE id=? AND control_epoch=?`, doc, record.Get[ports.TaskState](p.State, "status"), record.Now(), p.Task.ID, p.Epoch)
}

func (s *Parents) SaveTransition(ctx context.Context, change ports.ParentTransition) error {
	if change.Lease != nil || change.Before.Task.ID != change.After.Task.ID || !taskIDPattern.MatchString(string(change.Before.Task.ID)) {
		return record.Error(ports.ErrBindingChanged)
	}
	if change.GraphChange {
		maintenance, err := lock(ctx, s.taskDB+".maintenance.lock", false, true)
		if err != nil {
			return err
		}
		defer maintenance.Release()
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		return s.saveTransition(ctx, tx, change)
	})
}

// ApplyLocalConflict keeps STOP and owner/generation changes outside the Git
// publication and its authority checkpoint. The Git effect is replayable.
func (s *Parents) ApplyLocalConflict(ctx context.Context, before ports.ParentSnapshot, apply func() (ports.ParentSnapshot, error)) error {
	var effectErr error
	err := s.write(ctx, func(tx *sql.Tx) error {
		p, err := s.parent(ctx, tx, before.Task.ID)
		if err != nil {
			return err
		}
		if p.Stop {
			return record.Error(ports.ErrStopped)
		}
		same, err := p.SameState(s.codec, before.Document)
		if err != nil {
			return err
		}
		if p.Mirror || p.Backend != "local" || !same || p.Task.Owner != before.Task.Owner || p.Epoch != before.Epoch {
			return record.Error(ports.ErrStaleRequest)
		}
		var after ports.ParentSnapshot
		after, effectErr = apply()
		if effectErr != nil {
			return effectErr
		}
		return s.saveTransition(ctx, tx, ports.ParentTransition{Before: before, After: after})
	})
	if effectErr != nil {
		return effectErr
	}
	return err
}

func (s *Parents) saveTransition(ctx context.Context, tx *sql.Tx, change ports.ParentTransition) error {
	p, e := s.parent(ctx, tx, change.Before.Task.ID)
	if e != nil {
		return e
	}
	if p.Epoch != change.Before.Epoch || p.Stop != change.Before.Stop || (p.Stop && !change.After.Stop && change.After.Epoch != p.Epoch+1) {
		return record.Error(ports.ErrBusy)
	}
	if !p.Stop && change.After.Stop {
		return record.Error(ports.ErrBindingChanged)
	}
	same, e := p.SameState(s.codec, change.Before.Document)
	if e != nil {
		return e
	}
	if !same {
		return record.Error(ports.ErrBusy)
	}
	oldMirror, oldBackend := p.Mirror, p.Backend
	state, e := record.DecodeParent(p.Task.ID, p.Task.Owner, string(p.SpecDoc), p.SpecDigest, string(change.After.Document), p.Stop, p.Epoch, record.Now())
	if e != nil {
		return e
	}
	if state.Mirror != oldMirror || state.Backend != oldBackend || !record.SameParentOrigin(p, state) {
		return record.Error(ports.ErrBindingChanged)
	}
	additions, e := record.GraphAdditions(p, state)
	if e != nil {
		return e
	}
	if (len(p.Graph) != len(state.Graph)) != change.GraphChange {
		return record.Error(ports.ErrBindingChanged)
	}
	for _, child := range additions {
		id := child.Task.ID
		local, e := open(ctx, s.taskDB, ports.LocalSchemaVersion, ports.ErrLocalSchemaMismatch, true)
		if e != nil {
			return e
		}
		e = local.read(ctx, func(taskTx *sql.Tx) error {
			var exists bool
			if e := taskTx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tasks WHERE id=?)", id).Scan(&exists); e != nil {
				return e
			}
			if exists {
				return record.Error(ports.ErrTaskIDCollision)
			}
			return nil
		})
		closeErr := local.Close()
		if e != nil {
			return e
		}
		if closeErr != nil {
			return closeErr
		}
		var exists bool
		if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflows WHERE id=? UNION ALL SELECT 1 FROM workflow_tasks WHERE task_id=?)", id, id).Scan(&exists); e != nil {
			return e
		}
		if exists {
			return record.Error(ports.ErrTaskIDCollision)
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO workflow_tasks(task_id,workflow_id) VALUES(?,?)", id, p.Task.ID); e != nil {
			return e
		}
	}
	if e = state.Verify(s.codec); e != nil {
		return e
	}
	state.Notifications = p.Notifications
	if e = state.TrackTaskTimes(s.codec, &p, state.Updated); e != nil {
		return e
	}
	if p.Stop != change.After.Stop {
		state.MarkTaskUpdated(state.Task.ID, state.Updated)
	}
	phaseState := state
	phaseState.Stop, phaseState.Epoch = change.After.Stop, change.After.Epoch
	trackParentBoardPhases(&phaseState, &p, record.Now())
	state.BoardPhases = phaseState.BoardPhases
	if e = s.saveParent(ctx, tx, state); e != nil {
		return e
	}
	if err := s.traceParent(ctx, tx, p.Task.ID, record.ParentTrace(change.Before, change.After)); err != nil {
		return err
	}
	if p.Stop && !change.After.Stop {
		return affectedRow(tx, ctx, ports.ErrBusy, "UPDATE workflows SET stop_requested=0,control_epoch=control_epoch+1 WHERE id=? AND control_epoch=? AND stop_requested=1", p.Task.ID, p.Epoch)
	}
	return nil
}

func (s *Parents) RequestParentStop(ctx context.Context, id ports.TaskID, epoch ports.Epoch) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		p, e := s.parent(ctx, tx, id)
		if e != nil {
			return e
		}
		if p.Mirror || p.Backend != "local" {
			return record.Error(ports.ErrForbidden)
		}
		if epoch != p.Epoch {
			return record.Error(ports.ErrBusy)
		}
		if p.Stop {
			return nil
		}
		if p.Status == "completed" || p.Status == "notifying" {
			return record.Error(ports.ErrNotResumable)
		}
		stopped := p
		stopped.Stop, stopped.Epoch = true, p.Epoch+1
		now := record.Now()
		trackParentBoardPhases(&stopped, &p, now)
		stopped.MarkTaskUpdated(stopped.Task.ID, record.Time(now))
		doc, err := stopped.EncodeState()
		if err != nil {
			return err
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE workflows SET state_json=?,stop_requested=1,control_epoch=control_epoch+1,updated_at=? WHERE id=? AND control_epoch=?`, doc, now, id, epoch); e != nil {
			return e
		}
		if err := s.traceParent(ctx, tx, id, []ports.LifecycleEntry{{TaskID: id, Kind: "parent_stop_requested", Facts: record.LifecycleAdmission(ctx)}}); err != nil {
			return err
		}
		return nil
	})
}

func parentID(b ports.TaskBinding) ports.TaskID {
	if b.ParentID != nil {
		return *b.ParentID
	}
	return b.ID
}

func (s *Parents) AppendParentInput(ctx context.Context, b ports.TaskBinding, i ports.RequestIntent, r ports.InputAddRequest) (out ports.InputRecord, err error) {
	if i.Operation != "input_add" || r.Key == nil || *r.Key != i.Key {
		return out, record.Error(ports.ErrBindingChanged)
	}
	id := parentID(b)
	lease, e := s.AcquireParentLease(ctx, id, true)
	if e != nil {
		return out, e
	}
	defer lease.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		p, e := s.parent(ctx, tx, id)
		if e != nil {
			return e
		}
		value, updated, e := p.Append(s.codec, b, i, r)
		if e != nil {
			return e
		}
		if updated {
			if e = s.saveParent(ctx, tx, p); e != nil {
				return e
			}
		}
		out = value
		return nil
	})
	return out, err
}

func (s *Parents) ReadParentInputs(ctx context.Context, b ports.TaskBinding) (out []ports.InputRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		p, e := s.parent(ctx, tx, parentID(b))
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

func (s *Parents) ReadReceipts(ctx context.Context, actor ports.PrincipalID, r ports.ReceiptsRequest) (out ports.ReceiptsView, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		p, e := s.parent(ctx, tx, r.ParentID)
		if e != nil {
			return e
		}
		out, e = p.ReadReceipts(s.codec, actor, r)
		return e
	})
	return
}

func (s *Parents) AcknowledgeReceipt(ctx context.Context, actor ports.PrincipalID, r ports.ReceiptAckRequest) (out ports.ConsumerPosition, err error) {
	l, e := s.AcquireParentLease(ctx, r.ParentID, true)
	if e != nil {
		return out, e
	}
	defer l.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		p, e := s.parent(ctx, tx, r.ParentID)
		if e != nil {
			return e
		}
		position, updated, e := p.Acknowledge(s.codec, actor, r)
		if e != nil {
			return e
		}
		if updated {
			if e = s.saveParent(ctx, tx, p); e != nil {
				return e
			}
		}
		out = position
		return nil
	})
	return
}

// LocalParentIDs includes terminal history and excludes cluster bookkeeping.
func (s *Parents) LocalParentIDs(ctx context.Context) ([]ports.TaskID, error) {
	return s.LocalParentIDPage(ctx, "", -1)
}

func (s *Parents) LocalParentIDPage(ctx context.Context, after ports.TaskID, limit int) (out []ports.TaskID, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = readRows(ctx, tx, func(row scanner) (ports.TaskID, error) {
			var id ports.TaskID
			e := row.Scan(&id)
			return id, e
		}, `SELECT id FROM workflows WHERE id LIKE 'task-%'
			AND COALESCE(json_extract(state_json,'$.cluster_mirror'),0)=0 AND id>? ORDER BY id LIMIT ?`, after, limit)
		return err
	})
	return
}
