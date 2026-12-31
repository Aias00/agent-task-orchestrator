package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	driver "modernc.org/sqlite"
)

// BackupLedger takes a SQLite snapshot including committed WAL pages.
func BackupLedger(ctx context.Context, source, destination string) error {
	f, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(destination)
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(destination)
		}
	}()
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
			if isBusy(err) {
				timer := time.NewTimer(25 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
				case <-timer.C:
				}
				continue
			}
			if err != nil || !more {
				return errors.Join(err, backup.Finish())
			}
		}
		return errors.Join(ctx.Err(), backup.Finish())
	})
	err = mapError(err)
	if err == nil {
		ok = true
	}
	return err
}

// UpgradeSourceSchema checks the local ledger before taking a handover snapshot.
func UpgradeSourceSchema(ctx context.Context, path string) (int, bool, error) {
	db, err := connect(path, "ro")
	if err != nil {
		return 0, false, err
	}
	defer db.Close()
	var v int
	var draining bool
	err = transaction(ctx, db, func(tx *sql.Tx) error {
		v, err = version(ctx, tx)
		if err != nil {
			return err
		}
		if v != standaloneUpgradeSchema && v != 8 && v != ports.LocalSchemaVersion {
			return record.Error(ports.ErrLocalSchemaMismatch)
		}
		draining, err = drainState(ctx, tx)
		return err
	})
	return v, draining, mapError(err)
}
