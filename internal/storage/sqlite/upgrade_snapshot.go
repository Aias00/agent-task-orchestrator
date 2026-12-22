package sqlite

import (
	"context"
	"errors"
	"net/url"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	driver "modernc.org/sqlite"
)

// BackupLedger takes a SQLite snapshot including committed WAL pages.
func BackupLedger(ctx context.Context, source, destination string) error {
	f, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	db, err := connect(source, "ro")
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return mapError(err)
	}
	defer conn.Close()
	dest := url.URL{Scheme: "file", Path: destination}
	err = conn.Raw(func(src any) error {
		backup, err := src.(interface {
			NewBackup(string) (*driver.Backup, error)
		}).NewBackup(dest.String())
		if err != nil {
			return err
		}
		for ctx.Err() == nil {
			more, err := backup.Step(256)
			if err != nil || !more {
				return errors.Join(err, backup.Finish())
			}
		}
		return errors.Join(ctx.Err(), backup.Finish())
	})
	return mapError(err)
}

// UpgradeSourceSchema checks the local ledger before taking a handover snapshot.
func UpgradeSourceSchema(ctx context.Context, path string) (int, bool, error) {
	db, err := connect(path, "ro")
	if err != nil {
		return 0, false, err
	}
	defer db.Close()
	v, err := version(ctx, db)
	if err != nil {
		return 0, false, mapError(err)
	}
	if v != standaloneUpgradeSchema && v != ports.LocalSchemaVersion {
		return 0, false, record.Error(ports.ErrLocalSchemaMismatch)
	}
	draining, err := drainState(ctx, db)
	return v, draining, err
}
