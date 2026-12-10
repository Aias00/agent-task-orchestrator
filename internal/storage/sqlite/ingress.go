package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

const ingressDDL = `
CREATE TABLE IF NOT EXISTS lifecycle_ingress (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, transport TEXT NOT NULL,
 operation TEXT NOT NULL, principal TEXT NOT NULL, authority TEXT NOT NULL, repo TEXT NOT NULL,
 task TEXT NOT NULL DEFAULT '', run TEXT NOT NULL DEFAULT '', command TEXT NOT NULL DEFAULT '',
 logical TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '',
 duplicate INTEGER NOT NULL DEFAULT 0, started REAL NOT NULL, finished REAL
);
CREATE INDEX IF NOT EXISTS lifecycle_ingress_task ON lifecycle_ingress(task,seq);
CREATE INDEX IF NOT EXISTS lifecycle_ingress_principal ON lifecycle_ingress(principal,authority,started);
CREATE INDEX IF NOT EXISTS lifecycle_ingress_partition ON lifecycle_ingress((principal <> ''),seq);`

const ingressFields = `seq,id,transport,operation,principal,authority,repo,task,run,command,logical,outcome,reason,duplicate,started,finished`

func (r *Requests) EnsureIngress(ctx context.Context) error {
	info, err := os.Stat(r.path)
	if err != nil {
		return mapError(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return record.Error(ports.ErrForbidden)
	}
	var ready bool
	if err := r.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='lifecycle_ingress' AND type='table')").Scan(&ready)
	}); err != nil || ready {
		return err
	}
	return r.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ingressDDL)
		return err
	})
}

func (r *Requests) StartIngress(ctx context.Context, a ports.IngressAttempt) error {
	return r.write(ctx, func(tx *sql.Tx) error {
		limit, retained := 300, 20000
		if a.Principal == "" {
			limit, retained = 60, 1000
		}
		now := record.Now()
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM lifecycle_ingress WHERE principal=? AND authority=? AND started>=?`,
			a.Principal, a.Authority, now-60).Scan(&count); err != nil {
			return err
		}
		if count >= limit {
			return record.Error(ports.ErrBusy)
		}
		attributed := a.Principal != ""
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM lifecycle_ingress WHERE (principal <> '')=?`, attributed).Scan(&count); err != nil {
			return err
		}
		if count >= retained {
			if err := affectedRow(tx, ctx, ports.ErrBusy, `DELETE FROM lifecycle_ingress WHERE seq=(
				SELECT seq FROM lifecycle_ingress WHERE (principal <> '')=? AND finished IS NOT NULL ORDER BY seq LIMIT 1
			)`, attributed); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO lifecycle_ingress(id,transport,operation,principal,authority,repo,outcome,started)
			VALUES(?,?,?,?,?,?,'pending',?)`, a.ID, a.Transport, a.Operation, a.Principal, a.Authority, a.Repository, now)
		return err
	})
}

func (r *Requests) FinishIngress(ctx context.Context, a ports.IngressAttempt) error {
	return r.write(ctx, func(tx *sql.Tx) error {
		return affectedRow(tx, ctx, ports.ErrNotFound, `UPDATE lifecycle_ingress SET repo=?,task=?,run=?,command=?,
			logical=?,outcome=?,reason=?,duplicate=?,finished=? WHERE id=? AND principal=? AND authority=? AND outcome='pending'`,
			a.Repository, a.TaskID, a.RunID, a.CommandID, a.LogicalID, a.Outcome, a.Reason, a.Duplicate,
			record.Now(), a.ID, a.Principal, a.Authority)
	})
}

// linkIngress shares the idempotency reservation transaction and survives an
// interrupted reply. The attempt remains pending until its actual result is known.
func linkIngress(ctx context.Context, tx *sql.Tx, task *ports.TaskID, duplicate bool) error {
	a := ports.Ingress(ctx)
	if a == nil {
		return nil
	}
	a.Duplicate = duplicate
	if task != nil {
		a.TaskID = *task
	}
	// Link this attempt in the transaction that reserves the business request.
	return affectedRow(tx, ctx, ports.ErrNotFound, `UPDATE lifecycle_ingress SET repo=?,task=?,logical=?,duplicate=?
		WHERE id=? AND principal=? AND authority=? AND outcome='pending'`,
		a.Repository, a.TaskID, a.LogicalID, duplicate, a.ID, a.Principal, a.Authority)
}

func scanIngress(row scanner) (a ports.IngressAttempt, err error) {
	var start float64
	var finish *float64
	err = row.Scan(&a.Cursor, &a.ID, &a.Transport, &a.Operation, &a.Principal, &a.Authority, &a.Repository, &a.TaskID,
		&a.RunID, &a.CommandID, &a.LogicalID, &a.Outcome, &a.Reason, &a.Duplicate, &start, &finish)
	a.Started = record.Time(start)
	if finish != nil {
		at := record.Time(*finish)
		a.Finished = &at
	}
	return
}

func (r *Requests) ReadIngress(ctx context.Context, id string) (a ports.IngressAttempt, err error) {
	err = r.read(ctx, func(tx *sql.Tx) error {
		a, err = scanIngress(tx.QueryRowContext(ctx, "SELECT "+ingressFields+" FROM lifecycle_ingress WHERE id=?", id))
		return err
	})
	return
}

func (r *Requests) TaskIngress(ctx context.Context, tasks []ports.TaskID, principal ports.PrincipalID, authority ports.Authority, cursor int64, limit int) (out []ports.IngressAttempt, err error) {
	if len(tasks) == 0 || len(tasks) > 256 || cursor < 0 || limit < 1 || limit > 101 {
		return nil, record.Error(ports.ErrUsage)
	}
	doc, err := record.JSON(tasks)
	if err != nil {
		return nil, err
	}
	err = r.read(ctx, func(tx *sql.Tx) error {
		rows, e := tx.QueryContext(ctx, "SELECT "+ingressFields+` FROM lifecycle_ingress
			WHERE task IN (SELECT value FROM json_each(?)) AND seq>? AND principal<>'' AND authority=?
			AND (?='' OR principal=?) ORDER BY seq LIMIT ?`, string(doc), cursor, authority, principal, principal, limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			a, e := scanIngress(rows)
			if e != nil {
				return e
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return
}

// LatestCleanup returns only this principal's retained task-bound attempt. A
// missing record is not evidence that cleanup succeeded (or even ran).
func (r *Requests) LatestCleanup(ctx context.Context, task ports.TaskID, caller ports.Caller) (*ports.IngressAttempt, error) {
	var attempt ports.IngressAttempt
	err := r.read(ctx, func(tx *sql.Tx) error {
		var err error
		attempt, err = scanIngress(tx.QueryRowContext(ctx, "SELECT "+ingressFields+` FROM lifecycle_ingress
			WHERE task=? AND operation=? AND principal=? AND principal<>'' AND authority=?
			ORDER BY seq DESC LIMIT 1`, task, ports.OpCleanup, caller.Principal, caller.Authority))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil || attempt.ID == "" {
		return nil, err
	}
	return &attempt, nil
}

var _ ports.IngressStore = (*Requests)(nil)
