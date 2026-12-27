package postgres

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

func (s *Store) ledgerRun(check bool) func(context.Context, bool, func(record.NotificationQuery) error) error {
	return func(ctx context.Context, write bool, fn func(record.NotificationQuery) error) error {
		return s.tx(ctx, !write, check || !write, func(tx pgx.Tx) error {
			return fn(record.NotificationQuery{
				Exec: func(query string, args ...any) (int64, error) {
					res, err := tx.Exec(ctx, record.PostgresNotificationSQL(query), args...)
					return res.RowsAffected(), err
				},
				Row: func(query string, args ...any) interface{ Scan(...any) error } {
					return tx.QueryRow(ctx, record.PostgresNotificationSQL(query), args...)
				},
				Rows: func(query string, args []any, use func(record.NotificationRows) error) error {
					rows, err := tx.Query(ctx, record.PostgresNotificationSQL(query), args...)
					if err != nil {
						return err
					}
					defer rows.Close()
					return use(rows)
				},
			})
		})
	}
}

func (s *Store) BoardNotifications() ports.BoardNotificationStore {
	return record.NotificationLedger{Run: s.ledgerRun(true)}
}
