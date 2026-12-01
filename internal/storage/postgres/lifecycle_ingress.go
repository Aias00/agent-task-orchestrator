package postgres

import (
	"context"
	_ "embed"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/jackc/pgx/v5"
)

//go:embed lifecycle.sql
var lifecycleDDL string

func (s *Store) EnsureLifecycle(ctx context.Context) error {
	err := s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(817263023)"); err != nil {
			return err
		}
		var ready bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('ato_cluster.lifecycle_ingress') IS NOT NULL AND
			to_regclass('ato_cluster.lifecycle_dag') IS NOT NULL AND to_regclass('ato_cluster.lifecycle_stream') IS NOT NULL AND
			to_regclass('ato_cluster.lifecycle_node_event') IS NOT NULL`).Scan(&ready); err != nil || ready {
			return err
		}
		return execDDL(ctx, tx, lifecycleDDL)
	})
	s.lifecycle = err == nil
	return err
}

const ingressFields = `seq,id,transport,operation,principal,authority,repo,task,run,command,logical,outcome,reason,duplicate,started,finished`

func (s *Store) StartIngress(ctx context.Context, a ports.IngressAttempt) error {
	return s.tx(ctx, false, false, func(tx pgx.Tx) error {
		limit, retained := 300, 20000
		if a.Principal == "" {
			limit, retained = 60, 1000
		}
		attributed := a.Principal != ""
		bucket := 0
		if attributed {
			bucket = 1
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(817263024, $1)", bucket); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ato_cluster.lifecycle_ingress WHERE principal=$1 AND authority=$2
			AND started>=clock_timestamp()-interval '1 minute'`, a.Principal, a.Authority).Scan(&count); err != nil {
			return err
		}
		if count >= limit {
			return record.Error(ports.ErrBusy)
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ato_cluster.lifecycle_ingress WHERE (principal <> '')=$1`, attributed).Scan(&count); err != nil {
			return err
		}
		if count >= retained {
			if err := changed(ctx, tx, ports.ErrBusy, `DELETE FROM ato_cluster.lifecycle_ingress WHERE seq=(
				SELECT seq FROM ato_cluster.lifecycle_ingress WHERE (principal <> '')=$1 AND finished IS NOT NULL ORDER BY seq LIMIT 1
			)`, attributed); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO ato_cluster.lifecycle_ingress(id,transport,operation,principal,authority,repo,outcome)
			VALUES($1,$2,$3,$4,$5,$6,'pending')`, a.ID, a.Transport, a.Operation, a.Principal, a.Authority, a.Repository)
		return err
	})
}

func (s *Store) FinishIngress(ctx context.Context, a ports.IngressAttempt) error {
	return s.tx(ctx, false, false, func(tx pgx.Tx) error {
		return changed(ctx, tx, ports.ErrNotFound, `UPDATE ato_cluster.lifecycle_ingress SET repo=$1,task=$2,run=$3,command=$4,
			logical=$5,outcome=$6,reason=$7,duplicate=$8,finished=clock_timestamp()
			WHERE id=$9 AND principal=$10 AND authority=$11 AND outcome='pending'`,
			a.Repository, a.TaskID, a.RunID, a.CommandID, a.LogicalID, a.Outcome, a.Reason, a.Duplicate, a.ID, a.Principal, a.Authority)
	})
}

func scanIngress(row pgx.Row) (a ports.IngressAttempt, err error) {
	err = row.Scan(&a.Cursor, &a.ID, &a.Transport, &a.Operation, &a.Principal, &a.Authority, &a.Repository, &a.TaskID,
		&a.RunID, &a.CommandID, &a.LogicalID, &a.Outcome, &a.Reason, &a.Duplicate, &a.Started, &a.Finished)
	return
}

func (s *Store) ReadIngress(ctx context.Context, id string) (a ports.IngressAttempt, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		a, err = scanIngress(tx.QueryRow(ctx, "SELECT "+ingressFields+" FROM ato_cluster.lifecycle_ingress WHERE id=$1", id))
		return err
	})
	return
}

func (s *Store) TaskIngress(ctx context.Context, tasks []ports.TaskID, principal ports.PrincipalID, authority ports.Authority, cursor int64, limit int) (out []ports.IngressAttempt, err error) {
	if len(tasks) == 0 || len(tasks) > 256 || cursor < 0 || limit < 1 || limit > 101 {
		return nil, record.Error(ports.ErrUsage)
	}
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, string(task))
	}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, "SELECT "+ingressFields+` FROM ato_cluster.lifecycle_ingress WHERE task=ANY($1)
			AND seq>$2 AND principal=$3 AND authority=$4 AND outcome<>'rejected' ORDER BY seq LIMIT $5`, ids, cursor, principal, authority, limit)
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

// Persist required trace evidence inside the owning transition.
func (s *Store) lifecycleWrite(ctx context.Context, tx pgx.Tx, do func(pgx.Tx) error) error {
	if !s.lifecycle {
		return nil
	}
	return do(tx)
}

func (s *Store) bindIngress(ctx context.Context, tx pgx.Tx, b ports.TaskBinding, command *ports.CommandID) error {
	a := ports.Ingress(ctx)
	if a == nil {
		return nil
	}
	return s.lifecycleWrite(ctx, tx, func(t pgx.Tx) error {
		return changed(ctx, t, ports.ErrNotFound, `UPDATE ato_cluster.lifecycle_ingress SET repo=CASE WHEN $1='' THEN repo ELSE $1 END,
			task=$2,command=COALESCE($3,''),logical=$4 WHERE id=$5 AND principal=$6 AND authority=$7 AND outcome='pending'`,
			b.Repository.Alias, b.ID, command, a.LogicalID, a.ID, a.Principal, a.Authority)
	})
}

var _ ports.IngressStore = (*Store)(nil)
