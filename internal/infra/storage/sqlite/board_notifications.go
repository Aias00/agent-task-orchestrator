package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (db *database) ledgerRun(ctx context.Context, write bool, fn func(record.NotificationQuery) error) error {
	run := db.read
	if write {
		run = db.write
	}
	return run(ctx, func(tx *sql.Tx) error {
		return runNotificationQuery(ctx, tx, fn)
	})
}

func runNotificationQuery(ctx context.Context, tx *sql.Tx, fn func(record.NotificationQuery) error) error {
	err := fn(record.NotificationQuery{
		Exec: func(query string, args ...any) (int64, error) {
			res, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return 0, err
			}
			return res.RowsAffected()
		},
		Row: func(query string, args ...any) interface{ Scan(...any) error } {
			return tx.QueryRowContext(ctx, query, args...)
		},
		Rows: func(query string, args []any, use func(record.NotificationRows) error) error {
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			return use(rows)
		},
	})
	if errors.Is(err, sql.ErrNoRows) {
		return record.Error(ports.ErrNotFound)
	}
	return err
}

func (s *Local) BoardNotifications() ports.BoardNotificationStore {
	return record.NotificationLedger{Run: s.ledgerRun}
}
