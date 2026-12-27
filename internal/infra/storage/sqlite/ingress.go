package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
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

const ingressFields = record.IngressFields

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

func (r *Requests) ingressLedger() record.IngressLedger {
	return record.IngressLedger{
		Run:  r.ledgerRun,
		Scan: func(row interface{ Scan(...any) error }) (ports.IngressAttempt, error) { return scanIngress(row) },
	}
}

func (r *Requests) StartIngress(ctx context.Context, a ports.IngressAttempt) error {
	return r.write(ctx, func(tx *sql.Tx) error {
		limit, retained, attributed := record.IngressQuota(a.Principal)
		now := record.Now()
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM lifecycle_ingress WHERE principal=? AND authority=? AND started>=?`,
			a.Principal, a.Authority, now-60).Scan(&count); err != nil {
			return err
		}
		if count >= limit {
			return record.Error(ports.ErrBusy)
		}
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
	return r.ingressLedger().FinishIngress(ctx, a)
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
	err = record.ScanIngress(row, &a, &start, &finish)
	a.Started = record.Time(start)
	if finish != nil {
		at := record.Time(*finish)
		a.Finished = &at
	}
	return
}

func (r *Requests) ReadIngress(ctx context.Context, id string) (ports.IngressAttempt, error) {
	return r.ingressLedger().ReadIngress(ctx, id)
}

func (r *Requests) TaskIngress(ctx context.Context, tasks []ports.TaskID, principal ports.PrincipalID, authority ports.Authority, cursor int64, limit int) ([]ports.IngressAttempt, error) {
	return r.ingressLedger().TaskIngress(ctx, tasks, principal, authority, cursor, limit)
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
