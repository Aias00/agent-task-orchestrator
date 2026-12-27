package postgres

import (
	"context"
	_ "embed"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

//go:embed lifecycle.sql
var lifecycleDDL string

func (s *Store) EnsureLifecycle(ctx context.Context) error {
	err := s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", projectsql.PostgresLifecycleSchemaLock); err != nil {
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

func (s *Store) ingressLedger() record.IngressLedger {
	return record.IngressLedger{
		Postgres: true,
		Run:      s.ledgerRun(false),
		Scan: func(row interface{ Scan(...any) error }) (a ports.IngressAttempt, err error) {
			err = record.ScanIngress(row, &a, &a.Started, &a.Finished)
			return
		},
	}
}

func (s *Store) StartIngress(ctx context.Context, a ports.IngressAttempt) error {
	return s.tx(ctx, false, false, func(tx pgx.Tx) error {
		limit, retained, attributed := record.IngressQuota(a.Principal)
		bucket := 0
		if attributed {
			bucket = 1
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", projectsql.PostgresIngressNamespace, bucket); err != nil {
			return err
		}
		// Take the admission snapshot after the lock wait so it includes the
		// preceding writer's commit. A full bucket needs a successful eviction.
		return changed(ctx, tx, ports.ErrBusy, `WITH quota AS (
			SELECT count(*) < $7 AS within_quota FROM ato_cluster.lifecycle_ingress
			WHERE principal=$4 AND authority=$5 AND started>=clock_timestamp()-interval '1 minute'
		), admission AS (
			SELECT within_quota, CASE WHEN within_quota THEN (
				SELECT count(*) FROM ato_cluster.lifecycle_ingress WHERE (principal <> '')=$9
			) >= $8 ELSE false END AS bucket_full FROM quota
		), evicted AS (
			DELETE FROM ato_cluster.lifecycle_ingress WHERE seq=(
				SELECT seq FROM ato_cluster.lifecycle_ingress
				WHERE (principal <> '')=$9 AND finished IS NOT NULL
				  AND (SELECT within_quota AND bucket_full FROM admission)
				ORDER BY seq LIMIT 1
			) RETURNING seq
		)
		INSERT INTO ato_cluster.lifecycle_ingress(id,transport,operation,principal,authority,repo,outcome)
		SELECT $1,$2,$3,$4,$5,$6,'pending' FROM admission
		WHERE within_quota AND (NOT bucket_full OR EXISTS (SELECT 1 FROM evicted))`,
			a.ID, a.Transport, a.Operation, a.Principal, a.Authority, a.Repository, limit, retained, attributed)
	})
}

func (s *Store) FinishIngress(ctx context.Context, a ports.IngressAttempt) error {
	return s.ingressLedger().FinishIngress(ctx, a)
}

func (s *Store) ReadIngress(ctx context.Context, id string) (ports.IngressAttempt, error) {
	return s.ingressLedger().ReadIngress(ctx, id)
}

func (s *Store) TaskIngress(ctx context.Context, tasks []ports.TaskID, principal ports.PrincipalID, authority ports.Authority, cursor int64, limit int) ([]ports.IngressAttempt, error) {
	return s.ingressLedger().TaskIngress(ctx, tasks, principal, authority, cursor, limit)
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
