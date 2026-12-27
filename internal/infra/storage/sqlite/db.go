// Package sqlite opens the four existing local databases independently.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"golang.org/x/sys/unix"
	driver "modernc.org/sqlite"
)

type database struct {
	path     string
	reader   *sql.DB
	writer   *sql.DB
	version  int
	mismatch ports.ErrorCode
}

type queryer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type scanner interface{ Scan(...any) error }

func connect(path, mode string) (*sql.DB, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	loc := url.URL{Scheme: "file", Path: path}
	query := url.Values{"mode": {mode}, "_pragma": {"busy_timeout(500)", "foreign_keys(ON)"}}
	if mode != "ro" {
		query.Add("_pragma", "synchronous(FULL)")
		query.Set("_txlock", "immediate")
	}
	loc.RawQuery = query.Encode()
	return sql.Open("sqlite", loc.String())
}

func open(ctx context.Context, path string, version int, mismatch ports.ErrorCode, readonly bool) (*database, error) {
	r, err := connect(path, "ro")
	if err != nil {
		return nil, mapError(err)
	}
	db := &database{path: path, reader: r, version: version, mismatch: mismatch}
	if err := db.read(ctx, func(tx *sql.Tx) error {
		if readonly {
			return nil
		}
		return requireWAL(ctx, tx)
	}); err != nil {
		db.Close()
		return nil, err
	}
	if !readonly {
		db.writer, err = connect(path, "rw")
		if err != nil {
			db.Close()
			return nil, mapError(err)
		}
		db.writer.SetMaxOpenConns(1)
	}
	return db, nil
}

func (db *database) Close() error {
	var err error
	if db.reader != nil {
		err = db.reader.Close()
	}
	if db.writer != nil {
		err = errors.Join(err, db.writer.Close())
	}
	return err
}

func mapError(err error) error {
	if err == nil {
		return nil
	}
	var api *ports.APIError
	if errors.As(err, &api) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, os.ErrNotExist) {
		return record.Error(ports.ErrNotFound)
	}
	if isBusy(err) {
		return record.Error(ports.ErrBusy)
	}
	var sqliteErr *driver.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() {
		case 2067, 1555:
			return record.Error(ports.ErrRequestConflict)
		}
		if sqliteErr.Code()&0xff == 14 {
			return record.Error(ports.ErrNotFound)
		}
	}
	return record.Error(ports.ErrStateCorrupt)
}

func isBusy(err error) bool {
	var e *driver.Error
	return errors.As(err, &e) && (e.Code()&0xff == 5 || e.Code()&0xff == 6)
}

func begin(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		tx, err := db.BeginTx(ctx, nil)
		if !isBusy(err) || !time.Now().Before(deadline) {
			return tx, err
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func transaction(ctx context.Context, pool *sql.DB, action func(*sql.Tx) error) error {
	tx, err := begin(ctx, pool)
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	if err := action(tx); err != nil {
		return mapError(err)
	}
	return mapError(tx.Commit())
}

func (db *database) read(ctx context.Context, action func(*sql.Tx) error) error {
	return transaction(ctx, db.reader, func(tx *sql.Tx) error {
		if err := db.requireVersion(ctx, tx); err != nil {
			return err
		}
		return action(tx)
	})
}

func (db *database) write(ctx context.Context, action func(*sql.Tx) error) error {
	if db.writer == nil {
		return record.Error(ports.ErrForbidden)
	}
	return transaction(ctx, db.writer, func(tx *sql.Tx) error {
		// The immediate transaction serializes this check with schema changes.
		if err := db.requireVersion(ctx, tx); err != nil {
			return err
		}
		if err := requireWAL(ctx, tx); err != nil {
			return err
		}
		return action(tx)
	})
}

func requireWAL(ctx context.Context, tx *sql.Tx) error {
	var mode string
	if err := tx.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return record.Error(ports.ErrStateCorrupt)
	}
	return nil
}

func version(ctx context.Context, db queryer) (int, error) {
	var v int
	err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
	return v, err
}

func (db *database) requireVersion(ctx context.Context, tx *sql.Tx) error {
	v, err := version(ctx, tx)
	if err != nil {
		return err
	}
	if v != db.version {
		return record.Error(db.mismatch)
	}
	return nil
}

func initialize(ctx context.Context, path string, create bool, action func(*sql.Tx, int) error) error {
	mode := "rw"
	if create {
		mode = "rwc"
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return mapError(err)
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return mapError(err)
		}
		if err := f.Close(); err != nil {
			return mapError(err)
		}
	}
	db, err := connect(path, mode)
	if err != nil {
		return mapError(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	// The caller holds the schema or maintenance lock across journal configuration and DDL.
	var journal string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
		return mapError(err)
	}
	if !strings.EqualFold(journal, "wal") {
		if !create {
			return record.Error(ports.ErrStateCorrupt)
		}
		var objects int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&objects); err != nil {
			return mapError(err)
		}
		if objects != 0 {
			return record.Error(ports.ErrStateCorrupt)
		}
		if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil {
			return mapError(err)
		}
		if !strings.EqualFold(journal, "wal") {
			return record.Error(ports.ErrStateCorrupt)
		}
	}
	return transaction(ctx, db, func(tx *sql.Tx) error {
		v, err := version(ctx, tx)
		if err != nil {
			return err
		}
		return action(tx, v)
	})
}

func setVersion(ctx context.Context, tx *sql.Tx, version int) error {
	_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", version))
	return err
}

type fileLease struct{ file *os.File }

func (l *fileLease) Release() error {
	return l.file.Close()
}

func lock(ctx context.Context, path string, exclusive, wait bool) (ports.FileLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, mapError(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, record.Error(ports.ErrBindingChanged)
		}
		return nil, mapError(err)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, record.Error(ports.ErrBindingChanged)
	}
	flag := unix.LOCK_SH | unix.LOCK_NB
	if exclusive {
		flag = unix.LOCK_EX | unix.LOCK_NB
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = unix.Flock(int(f.Fd()), flag)
		if err == nil {
			current, err := os.Lstat(path)
			if err != nil || !os.SameFile(info, current) {
				f.Close()
				return nil, record.Error(ports.ErrBindingChanged)
			}
			return &fileLease{file: f}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, mapError(err)
		}
		if !wait || time.Now().After(deadline) {
			f.Close()
			return nil, record.Error(ports.ErrBusy)
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func affected(result sql.Result, err error, code ports.ErrorCode) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return record.Error(code)
	}
	return nil
}

func affectedRow(tx *sql.Tx, ctx context.Context, code ports.ErrorCode, statement string, args ...any) error {
	result, err := tx.ExecContext(ctx, statement, args...)
	return affected(result, err, code)
}
