// Package projectsql implements the collaboration repository for the SQLite
// and PostgreSQL storage adapters.
package projectsql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

//go:embed schema.sql
var Schema string

//go:embed team.sql
var TeamSchema string

//go:embed automation.sql
var AutomationSchema string

type Row interface{ Scan(...any) error }

type Rows interface {
	Row
	Next() bool
	Close()
	Err() error
}

type Executor interface {
	Exec(context.Context, string, ...any) (int64, error)
	Query(context.Context, string, ...any) (Rows, error)
	QueryRow(context.Context, string, ...any) Row
	Now(context.Context) (time.Time, error)
}

type SQLiteTx struct{ *sql.Tx }

type sqliteRows struct{ *sql.Rows }

func (r sqliteRows) Close() { _ = r.Rows.Close() }

func (t SQLiteTx) Exec(ctx context.Context, q string, a ...any) (int64, error) {
	result, err := t.ExecContext(ctx, q, a...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (t SQLiteTx) Query(ctx context.Context, q string, a ...any) (Rows, error) {
	rows, err := t.QueryContext(ctx, q, a...)
	return sqliteRows{rows}, err
}

func (t SQLiteTx) QueryRow(ctx context.Context, q string, a ...any) Row {
	return t.QueryRowContext(ctx, q, a...)
}

func (t SQLiteTx) Now(ctx context.Context) (time.Time, error) {
	var milliseconds int64
	err := t.QueryRowContext(ctx, "SELECT CAST(unixepoch('subsec')*1000 AS BIGINT)").Scan(&milliseconds)
	return time.UnixMilli(milliseconds), err
}

type Transaction func(context.Context, bool, func(Executor) error) error

// LockScope acquires transaction-held write locks before any mutable state is
// read. The project IDs are sorted and unique. An empty scope is global.
type LockScope func(context.Context, Executor, []ports.ProjectID) error

type Store struct {
	Binding ports.TaskControl
	Tx      Transaction
	Lock    LockScope
}

func (s Store) Control() ports.TaskControl { return s.Binding }

func (s Store) Read(ctx context.Context, fn func(ports.ProjectReadTx) error) error {
	return s.run(ctx, false, false, nil, func(tx *transaction) error { return fn(tx) })
}

func (s Store) Write(ctx context.Context, fn func(ports.ProjectWriteTx) error) error {
	return s.WriteProjects(ctx, nil, fn)
}

func (s Store) DispatchWrite(ctx context.Context, fn func(ports.ProjectWriteTx) error) error {
	return s.DispatchWriteProjects(ctx, nil, fn)
}

func (s Store) WriteProjects(ctx context.Context, projects []ports.ProjectID, fn func(ports.ProjectWriteTx) error) error {
	return s.run(ctx, true, false, canonicalProjects(projects), func(tx *transaction) error { return fn(tx) })
}

func (s Store) DispatchWriteProjects(ctx context.Context, projects []ports.ProjectID, fn func(ports.ProjectWriteTx) error) error {
	return s.run(ctx, true, true, canonicalProjects(projects), func(tx *transaction) error { return fn(tx) })
}

func canonicalProjects(projects []ports.ProjectID) []ports.ProjectID {
	sorted := slices.DeleteFunc(slices.Clone(projects), func(id ports.ProjectID) bool { return id == "" })
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

func (s Store) run(ctx context.Context, write, dispatch bool, projects []ports.ProjectID, fn func(*transaction) error) error {
	return s.Tx(ctx, write, func(executor Executor) error {
		if write {
			if err := s.lockWriteScope(ctx, executor, projects); err != nil {
				return err
			}
		}
		mode, err := Mode(ctx, executor, s.Binding)
		if err != nil {
			return err
		}
		if write && (mode == ports.ProjectsDisabled || mode == ports.ProjectsDraining && !dispatch) {
			return record.Error(ports.ErrRuntimeDraining)
		}
		return fn(&transaction{ctx: ctx, db: executor, mode: mode, scoped: len(projects) > 0})
	})
}

func (s Store) lockWriteScope(ctx context.Context, db Executor, projects []ports.ProjectID) error {
	if s.Lock != nil {
		return s.Lock(ctx, db, projects)
	}
	return LockGlobalWrites(ctx, db)
}

var _ ports.ScopedProjectRepository = Store{}

type transaction struct {
	ctx          context.Context
	db           Executor
	mode         ports.ProjectMode
	scoped       bool
	requestSaved bool
}

func (t *transaction) exec(q string, a ...any) error {
	_, err := t.db.Exec(t.ctx, q, a...)
	return err
}

func (t *transaction) one(code ports.ErrorCode, q string, a ...any) error {
	n, err := t.db.Exec(t.ctx, q, a...)
	if err == nil && n != 1 {
		return record.Error(code)
	}
	return err
}

func (t *transaction) row(q string, a ...any) Row { return t.db.QueryRow(t.ctx, q, a...) }

func (t *transaction) Mode() ports.ProjectMode { return t.mode }

func (t *transaction) Now() (time.Time, error) { return t.db.Now(t.ctx) }

func collect[T any](t *transaction, scan func(Row) (T, error), q string, args ...any) ([]T, error) {
	rows, err := t.db.Query(t.ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []T{}
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// LockGlobalWrites takes the legacy metadata row lock for a global write.
// Adapters acquire any additional maintenance lock before calling it.
func LockGlobalWrites(ctx context.Context, db Executor) error {
	_, err := db.Exec(ctx, "UPDATE collab_meta SET position=position WHERE singleton=1")
	return err
}

func LockPostgresMaintenance(ctx context.Context, db Executor) error {
	_, err := db.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", postgresMaintenanceLock)
	return err
}

// LockPostgresWrites implements the maintenance and project lock hierarchy.
func LockPostgresWrites(ctx context.Context, db Executor, projects []ports.ProjectID) error {
	if len(projects) == 0 {
		if err := LockPostgresMaintenance(ctx, db); err != nil {
			return err
		}
		return LockGlobalWrites(ctx, db)
	}
	if _, err := db.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1)", postgresMaintenanceLock); err != nil {
		return err
	}

	// Negative bigint keys are reserved for projects. Sort the actual lock
	// keys so even a hash collision cannot invert the acquisition order.
	keys := make([]int64, 0, len(projects))
	for _, project := range projects {
		digest := sha256.Sum256([]byte("ato_collaboration/project/" + string(project)))
		key := binary.BigEndian.Uint64(digest[:8]) | (1 << 63)
		keys = append(keys, int64(key))
	}
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		if _, err := db.Exec(ctx, "SELECT pg_advisory_xact_lock($1::bigint)", key); err != nil {
			return err
		}
	}
	return nil
}

func missing(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

func notFound(err error) error {
	if missing(err) {
		return record.Error(ports.ErrNotFound)
	}
	return err
}

func Mode(ctx context.Context, db Executor, control ports.TaskControl) (ports.ProjectMode, error) {
	version, mode, err := projectVersion(ctx, db, control)
	if err == nil && version != ports.ProjectSchemaVersion {
		err = record.Error(ports.ErrUnsupportedVersion)
	}
	return mode, err
}

func projectVersion(ctx context.Context, db Executor, control ports.TaskControl) (int, ports.ProjectMode, error) {
	var declared ports.TaskControl
	var mode ports.ProjectMode
	var version int
	err := db.QueryRow(ctx, "SELECT version,mode,authority,control_id FROM collab_meta WHERE singleton=1").
		Scan(&version, &mode, &declared.Authority, &declared.ID)
	if missing(err) {
		err = record.Error(ports.ErrUnsupportedVersion)
	}
	if err == nil && control != declared {
		err = record.Error(ports.ErrBindingChanged)
	}
	return version, mode, err
}

// ExtensionSchema completes both the original collaboration schema and the
// independently shipped version-2 schemas. The extensions only add objects.
func ExtensionSchema() string {
	return WorkbenchSchema + ResourcesSchema + TeamSchema + AutomationSchema
}

// Upgrade runs inside the adapter's schema maintenance transaction.
func Upgrade(ctx context.Context, db Executor, control ports.TaskControl, apply func(string) error) error {
	if err := LockGlobalWrites(ctx, db); err != nil {
		return err
	}
	version, _, err := projectVersion(ctx, db, control)
	if err != nil {
		return err
	}
	switch version {
	case 1, 2:
		if err := apply(ExtensionSchema()); err != nil {
			return err
		}
	case 3, 4, ports.ProjectSchemaVersion:
	default:
		return record.Error(ports.ErrUnsupportedVersion)
	}
	if version < 4 {
		if err := repairWorkflowIndex(ctx, db); err != nil {
			return err
		}
	}
	if version < 5 {
		if err := initResourceRequests(ctx, db); err != nil {
			return err
		}
		// v4 saved pending environment receipts in the generic request ledger.
		// The v4 encoder used this fixed prefix for an unsettled preview.
		if _, err := db.Exec(ctx, `INSERT INTO collab_resource_pending(principal,request_key)
			SELECT principal,request_key FROM collab_requests
			WHERE receipt LIKE '{"resource_id":"","task_id":"","node":"","state":"","pending":{%}'
			ON CONFLICT(principal,request_key) DO NOTHING`); err != nil {
			return err
		}
		if _, err := db.Exec(ctx, "UPDATE collab_meta SET version=$1 WHERE singleton=1", ports.ProjectSchemaVersion); err != nil {
			return err
		}
	}
	return ChangeMode(ctx, db, control, ports.ProjectsActive, false)
}

func initResourceRequests(ctx context.Context, db Executor) error {
	_, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS collab_resource_pending (
		principal TEXT NOT NULL, request_key TEXT NOT NULL,
		PRIMARY KEY (principal, request_key),
		FOREIGN KEY (principal, request_key) REFERENCES collab_requests(principal, request_key)
	)`)
	return err
}

func Seed(ctx context.Context, db Executor, control ports.TaskControl) error {
	if err := initResourceRequests(ctx, db); err != nil {
		return err
	}
	_, err := db.Exec(ctx, "INSERT INTO collab_meta(singleton,version,mode,authority,control_id) VALUES(1,$1,$2,$3,$4)",
		ports.ProjectSchemaVersion, ports.ProjectsActive, control.Authority, control.ID)
	return err
}

func ChangeMode(ctx context.Context, db Executor, control ports.TaskControl, target ports.ProjectMode, retain bool) error {
	if err := LockGlobalWrites(ctx, db); err != nil {
		return err
	}
	mode, err := Mode(ctx, db, control)
	if err != nil || mode == target {
		return err
	}
	switch target {
	case ports.ProjectsActive:
	case ports.ProjectsDraining:
		if mode != ports.ProjectsActive {
			return record.Error(ports.ErrRuntimeDraining)
		}
	case ports.ProjectsDisabled:
		if mode != ports.ProjectsDraining {
			return record.Error(ports.ErrRuntimeDraining)
		}
		// Wall time is used only to expire leases. Terminal writes also check
		// the attempt fence and are refused after this transition.
		now, err := db.Now(ctx)
		if err != nil {
			return err
		}
		var busy int
		if err := db.QueryRow(ctx, `SELECT count(*) FROM collab_dispatch WHERE
			(state='in_flight' AND lease_until > $1) OR
			($2 = 0 AND state IN ('pending','in_flight','unknown','link_blocked'))`, now.UnixMilli(), flag(retain)).Scan(&busy); err != nil {
			return err
		}
		if busy == 0 {
			err := db.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM collab_trigger_deliveries WHERE
				 (state='in_flight' AND lease_until>$1) OR ($2=0 AND state IN ('pending','in_flight','unknown'))) +
				(SELECT count(*) FROM collab_vcs_intents WHERE
				 (state='in_flight' AND lease_until>$1) OR ($2=0 AND state IN ('pending','in_flight','unknown')))`,
				now.UnixMilli(), flag(retain)).Scan(&busy)
			if err != nil {
				return err
			}
		}
		if busy > 0 {
			return record.Error(ports.ErrBusy)
		}
		if !retain {
			if err := db.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM collab_issue_workflow WHERE repair_pending=1) +
				(SELECT count(*) FROM collab_resource_pending)`).Scan(&busy); err != nil {
				return err
			}
			if busy > 0 {
				return record.Error(ports.ErrBusy)
			}
		}
		if _, err := db.Exec(ctx, `UPDATE collab_dispatch SET
			state=CASE WHEN issued=1 THEN 'unknown' ELSE 'pending' END, lease_until=0,
			failure=CASE WHEN issued=1 THEN $1 ELSE '' END WHERE state='in_flight'`, ports.ErrRequestUnresolved); err != nil {
			return err
		}
		t := &transaction{ctx: ctx, db: db}
		triggers, err := collect(t, readDocument[ports.TriggerRecord], "SELECT document FROM collab_trigger_deliveries WHERE state='in_flight'")
		if err != nil {
			return err
		}
		for _, d := range triggers {
			if d.Issued {
				d.Receipt.State = "unknown"
				d.Receipt.Reason = string(ports.ErrRequestUnresolved)
			} else {
				d.Receipt.State = "pending"
			}
			d.LeaseUntil = time.Time{}
			if err := t.UpdateTriggerRecord(d); err != nil {
				return err
			}
		}
		intents, err := collect(t, readDocument[ports.VCSIntent], "SELECT document FROM collab_vcs_intents WHERE state='in_flight'")
		if err != nil {
			return err
		}
		for _, d := range intents {
			if d.Issued {
				d.Receipt.State = "unknown"
				d.Receipt.Reason = "awaiting_external_receipt"
			} else {
				d.Receipt.State = "pending"
			}
			d.LeaseUntil = time.Time{}
			if err := t.UpdateVCSIntent(d); err != nil {
				return err
			}
		}
	default:
		return record.Error(ports.ErrUsage)
	}
	_, err = db.Exec(ctx, "UPDATE collab_meta SET mode=$1 WHERE singleton=1", target)
	return err
}

func flag(value bool) int {
	if value {
		return 1
	}
	return 0
}

// The UPDATE holds the metadata row lock through commit so a higher cursor
// cannot become visible before a lower one. In project-scoped transactions,
// cursor allocation must occur before any globally keyed request receipt write
// so concurrent scoped transactions cannot form a lock cycle between
// collab_meta and collab_requests.
func (t *transaction) nextPosition() (int64, error) {
	if t.scoped && t.requestSaved {
		return 0, record.Error(ports.ErrUsage)
	}
	var position int64
	err := t.row("UPDATE collab_meta SET position=position+1 WHERE singleton=1 RETURNING position").Scan(&position)
	return position, err
}
