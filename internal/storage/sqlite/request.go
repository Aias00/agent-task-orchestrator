package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

const requestsDDL = `CREATE TABLE IF NOT EXISTS requests (
	principal TEXT NOT NULL, key_hash TEXT NOT NULL, args_hash TEXT NOT NULL,
	operation TEXT NOT NULL, task_id TEXT, state TEXT NOT NULL,
	result_json TEXT, created_at REAL NOT NULL, PRIMARY KEY(principal,key_hash))`

type Requests struct {
	*database
	codec ports.ContractCodec
}

var _ ports.RequestJournal = (*Requests)(nil)

func RequestPath(taskDB string) string {
	return filepath.Join(filepath.Dir(taskDB), "transport-requests.db")
}

func InitializeRequests(ctx context.Context, path string) error {
	lease, err := lock(ctx, path+".schema.lock", true, true)
	if err != nil {
		return err
	}
	defer lease.Release()
	return initialize(ctx, path, true, func(tx *sql.Tx, v int) error {
		if v != 0 {
			return record.Error(ports.ErrLocalSchemaMismatch)
		}
		_, err := tx.ExecContext(ctx, requestsDDL+";"+ingressDDL)
		return err
	})
}

func OpenRequests(ctx context.Context, path string, codec ports.ContractCodec, readonly bool) (*Requests, error) {
	db, err := open(ctx, path, 0, ports.ErrLocalSchemaMismatch, readonly)
	if err != nil {
		return nil, err
	}
	if err = db.read(ctx, func(tx *sql.Tx) error {
		var ok bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='requests')").Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return record.Error(ports.ErrLocalSchemaMismatch)
		}
		return nil
	}); err != nil {
		db.Close()
		return nil, err
	}
	return &Requests{database: db, codec: codec}, nil
}

func lookupRequest(ctx context.Context, tx *sql.Tx, intent ports.RequestIntent) (*ports.RequestRecord, error) {
	if intent.Caller.Principal == "" || intent.Key == "" || intent.Operation == "" || intent.Digest == "" {
		return nil, record.Error(ports.ErrUsage)
	}
	var digest ports.SHA256
	var operation ports.Operation
	var task *ports.TaskID
	var state string
	var result *string
	var at float64
	err := tx.QueryRowContext(ctx, `SELECT args_hash,operation,task_id,state,result_json,created_at FROM requests
		WHERE principal=? AND key_hash=?`, intent.Caller.Principal, record.Digest([]byte(intent.Key))).Scan(&digest, &operation, &task, &state, &result, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if digest != intent.Digest || operation != intent.Operation || (task != nil && intent.TaskID != nil && !record.Equal(task, intent.TaskID)) {
		return nil, record.Error(ports.ErrRequestConflict)
	}
	intent.TaskID = task
	r := &ports.RequestRecord{Intent: intent, CreatedAt: record.Time(at)}
	switch state {
	case "unresolved":
		r.State = ports.EffectUnknown
	case "complete":
		if result == nil {
			return nil, record.Error(ports.ErrStateCorrupt)
		}
		r.State = ports.EffectApplied
		r.Result = record.Document(*result)
	default:
		return nil, record.Error(ports.ErrStateCorrupt)
	}
	return r, nil
}

func (r *Requests) FindRequest(ctx context.Context, i ports.RequestIntent) (found *ports.RequestRecord, err error) {
	err = r.read(ctx, func(tx *sql.Tx) error { found, err = lookupRequest(ctx, tx, i); return err })
	return
}

// UnresolvedRequests includes requests interrupted before a task was bound.
func (r *Requests) UnresolvedRequests(ctx context.Context) (out []ports.Incident, err error) {
	err = r.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT coalesce(task_id,''),operation FROM requests
			WHERE state <> 'complete' ORDER BY created_at,principal,key_hash`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item := ports.Incident{State: ports.EffectUnknown, Reason: ports.ErrRequestUnresolved}
			var op string
			if err := rows.Scan(&item.Ref.TaskID, &op); err != nil {
				return err
			}
			item.Detail, err = json.Marshal(map[string]string{"operation": op})
			if err != nil {
				return err
			}
			out = append(out, item)
		}
		return rows.Err()
	})
	return
}

func (r *Requests) BeginRequest(ctx context.Context, i ports.RequestIntent) (out ports.RequestRecord, created bool, err error) {
	err = r.write(ctx, func(tx *sql.Tx) error {
		found, e := lookupRequest(ctx, tx, i)
		if e != nil {
			return e
		}
		if found != nil {
			out = *found
			return linkIngress(ctx, tx, found.Intent.TaskID, true)
		}
		now := record.Now()
		if _, e = tx.ExecContext(ctx, `INSERT INTO requests(principal,key_hash,args_hash,operation,task_id,state,created_at) VALUES(?,?,?,?,?,'unresolved',?)`,
			i.Caller.Principal, record.Digest([]byte(i.Key)), i.Digest, i.Operation, i.TaskID, now); e != nil {
			return e
		}
		out = ports.RequestRecord{Intent: i, State: ports.EffectUnknown, CreatedAt: record.Time(now)}
		created = true
		return linkIngress(ctx, tx, i.TaskID, false)
	})
	if err != nil {
		return ports.RequestRecord{}, false, err
	}
	return
}

func (r *Requests) FinishRequest(ctx context.Context, i ports.RequestIntent, result ports.JSONDocument) (out ports.RequestRecord, err error) {
	if r.codec == nil {
		return out, record.Error(ports.ErrInvalidJSON)
	}
	canonical, e := r.codec.CanonicalJSON(result)
	if e != nil {
		return out, e
	}
	err = r.write(ctx, func(tx *sql.Tx) error {
		found, e := lookupRequest(ctx, tx, i)
		if e != nil {
			return e
		}
		if found == nil {
			return record.Error(ports.ErrRequestUnresolved)
		}
		out = *found
		if found.State == ports.EffectApplied {
			prior, e := r.codec.CanonicalJSON(found.Result)
			if e != nil {
				return e
			}
			if string(prior) != string(canonical) {
				return record.Error(ports.ErrRequestConflict)
			}
			return nil
		}
		if e = affectedRow(tx, ctx, ports.ErrRequestConflict, `UPDATE requests SET state='complete',result_json=?
			WHERE principal=? AND key_hash=? AND args_hash=? AND state='unresolved'`,
			string(canonical), i.Caller.Principal, record.Digest([]byte(i.Key)), i.Digest); e != nil {
			return e
		}
		out.State = ports.EffectApplied
		out.Result = canonical
		return nil
	})
	if err != nil {
		return ports.RequestRecord{}, err
	}
	return
}

// ObserveNodeControl distinguishes an absent host intent from an unresolved
// effect. The command ID comes from the node journal's fenced reconciliation.
func (r *Requests) ObserveNodeControl(ctx context.Context, op ports.Operation, id ports.CommandID, task ports.TaskID) (doc ports.JSONDocument, exists bool, err error) {
	err = r.read(ctx, func(tx *sql.Tx) error {
		var operation ports.Operation
		var taskID *ports.TaskID
		var state string
		var raw *string
		err := tx.QueryRowContext(ctx, `SELECT operation,task_id,state,result_json FROM requests WHERE principal='@node-control' AND key_hash=?`, record.Digest([]byte(id))).Scan(&operation, &taskID, &state, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if operation != op || taskID == nil || *taskID != task {
			return record.Error(ports.ErrBindingChanged)
		}
		exists = true
		if state == "unresolved" {
			return nil
		}
		if state != "complete" || raw == nil {
			return record.Error(ports.ErrStateCorrupt)
		}
		doc = record.Document(*raw)
		return nil
	})
	return
}
