package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const controllerVersion = 1
const controllerDDL = `
CREATE TABLE controller_meta(singleton INTEGER PRIMARY KEY CHECK(singleton=1),cluster TEXT NOT NULL,policy_sha TEXT NOT NULL,draining INTEGER NOT NULL DEFAULT 0);
CREATE TABLE nodes(id TEXT PRIMARY KEY, instance TEXT, repositories BLOB, observation BLOB, receipt INTEGER);
CREATE TABLE tasks(id TEXT PRIMARY KEY,node TEXT NOT NULL REFERENCES nodes(id),repo TEXT NOT NULL,
 reserved INTEGER NOT NULL, updated INTEGER NOT NULL, epoch INTEGER NOT NULL DEFAULT 0,owner TEXT,lease_ns INTEGER,document TEXT NOT NULL);
CREATE INDEX tasks_claim ON tasks(updated,id);
CREATE INDEX tasks_capacity ON tasks(node,reserved);
CREATE TABLE commands(seq INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT UNIQUE NOT NULL,task TEXT NOT NULL REFERENCES tasks(id),
 kind TEXT NOT NULL,state TEXT NOT NULL,body TEXT NOT NULL);
CREATE INDEX commands_task ON commands(task,seq);
CREATE INDEX commands_queue ON commands(task,state,kind);
CREATE TABLE receipts(principal TEXT NOT NULL,operation TEXT NOT NULL,key TEXT NOT NULL,digest TEXT NOT NULL,data BLOB NOT NULL,
 PRIMARY KEY(principal,operation,key));
CREATE TABLE task_inputs(task TEXT NOT NULL REFERENCES tasks(id), revision INTEGER NOT NULL,record TEXT NOT NULL,PRIMARY KEY(task,revision));
`

// Controller owns a separate, host-local database. Commands, receipts, input
// revisions and lease fences share a single BEGIN IMMEDIATE transaction.
type Controller struct {
	Cluster ports.ClusterID
	Path    string
	Policy  ports.JSONDocument
	Codec   ports.ContractCodec
	db      *database
	nodes   map[ports.NodeID]record.ClusterNodeConfig
	digest  ports.SHA256
}

func (s *Controller) ClusterID() ports.ClusterID { return s.Cluster }
func (s *Controller) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Controller) validate() error {
	if s.Cluster == "" || s.Codec == nil || !filepath.IsAbs(s.Path) || filepath.Clean(s.Path) != s.Path {
		return record.Error(ports.ErrInvalidServerConfig)
	}
	var policy struct {
		Nodes map[ports.NodeID]record.ClusterNodeConfig `json:"nodes"`
	}
	if json.Unmarshal(s.Policy, &policy) != nil || len(policy.Nodes) == 0 {
		return record.Error(ports.ErrInvalidServerConfig)
	}
	for id, n := range policy.Nodes {
		if id == "" || n.Capacity < 1 || n.TokenSHA == "" {
			return record.Error(ports.ErrInvalidServerConfig)
		}
	}
	s.nodes = policy.Nodes
	s.digest = record.Digest(s.Policy)
	return nil
}

// Initialize accepts only a new file or an already bound controller file.
func (s *Controller) Initialize(ctx context.Context) (ports.HealthView, error) {
	if err := s.validate(); err != nil {
		return ports.HealthView{}, err
	}
	lease, err := lock(ctx, s.Path+".schema.lock", true, true)
	if err != nil {
		return ports.HealthView{}, err
	}
	defer lease.Release()
	if err = s.privateFile(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ports.HealthView{}, mapError(err)
	}
	err = initialize(ctx, s.Path, true, func(tx *sql.Tx, v int) error {
		if v == controllerVersion {
			return s.check(ctx, tx)
		}
		if v != 0 {
			return record.Error(ports.ErrClusterSchemaMismatch)
		}
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return record.Error(ports.ErrClusterSchemaMismatch)
		}
		if _, err := tx.ExecContext(ctx, controllerDDL+ingressDDL+record.BoardNotificationDDL); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO controller_meta(singleton,cluster,policy_sha) VALUES(1,?,?)", s.Cluster, s.digest); err != nil {
			return err
		}
		for id := range s.nodes {
			if _, err := tx.ExecContext(ctx, "INSERT INTO nodes(id) VALUES(?)", id); err != nil {
				return err
			}
		}
		return setVersion(ctx, tx, controllerVersion)
	})
	if err != nil {
		return ports.HealthView{}, err
	}
	return s.health(), nil
}

// Open never creates a database or upgrades its schema.
func (s *Controller) Open(ctx context.Context) error {
	if err := s.validate(); err != nil {
		return err
	}
	if err := s.privateFile(); err != nil {
		return mapError(err)
	}
	db, err := open(ctx, s.Path, controllerVersion, ports.ErrClusterSchemaMismatch, false)
	if err != nil {
		return err
	}
	if err = db.read(ctx, func(tx *sql.Tx) error { return s.check(ctx, tx) }); err != nil {
		db.Close()
		return err
	}
	s.db = db
	return nil
}
func (s *Controller) privateFile() error {
	info, err := os.Lstat(s.Path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return record.Error(ports.ErrForbidden)
	}
	return nil
}

func (s *Controller) check(ctx context.Context, tx *sql.Tx) error {
	var id ports.ClusterID
	var digest ports.SHA256
	if err := tx.QueryRowContext(ctx, "SELECT cluster,policy_sha FROM controller_meta WHERE singleton=1").Scan(&id, &digest); err != nil {
		return record.Error(ports.ErrClusterSchemaMismatch)
	}
	if id != s.Cluster || digest != s.digest {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

type controllerTx struct {
	*sql.Tx
	ctx context.Context
}

func (s *Controller) transaction(ctx context.Context, write bool, fn func(controllerTx) error) error {
	if s.db == nil {
		return record.Error(ports.ErrClusterUnavailable)
	}
	run := s.db.read
	if write {
		run = s.db.write
	}
	return run(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx); err != nil {
			return err
		}
		return fn(controllerTx{tx, ctx})
	})
}
func (s *Controller) health() ports.HealthView {
	v := controllerVersion
	return ports.HealthView{Authority: ports.ClusterAuthority, Cluster: &s.Cluster, Schema: &v, Database: "ready", Status: "ready"}
}
func (s *Controller) Health(ctx context.Context, _ ports.Caller) (ports.HealthView, error) {
	if err := s.transaction(ctx, false, func(controllerTx) error { return nil }); err != nil {
		return ports.HealthView{}, err
	}
	return s.health(), nil
}

func (s *Controller) Ingress() ports.IngressStore { return &Requests{database: s.db, codec: s.Codec} }

func (tx controllerTx) exec(q string, args ...any) error {
	_, err := tx.ExecContext(tx.ctx, q, args...)
	return err
}

func (tx controllerTx) request(i ports.RequestIntent) ([]byte, error) {
	if i.Caller.Principal == "" || i.Operation == "" || i.Key == "" || i.Digest == "" {
		return nil, record.Error(ports.ErrUsage)
	}
	var digest ports.SHA256
	var data []byte
	err := tx.QueryRowContext(tx.ctx, "SELECT digest,data FROM receipts WHERE principal=? AND operation=? AND key=?", i.Caller.Principal, i.Operation, i.Key).Scan(&digest, &data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err == nil && digest != i.Digest {
		return nil, record.Error(ports.ErrRequestConflict)
	}
	return data, err
}
func (tx controllerTx) saveRequest(i ports.RequestIntent, data string) error {
	return tx.exec("INSERT INTO receipts VALUES(?,?,?,?,?)", i.Caller.Principal, i.Operation, i.Key, i.Digest, []byte(data))
}
func (tx controllerTx) requireAdmission() error {
	var draining bool
	if err := tx.QueryRowContext(tx.ctx, "SELECT draining FROM controller_meta").Scan(&draining); err != nil {
		return err
	}
	if draining {
		return record.Error(ports.ErrRuntimeDraining)
	}
	return nil
}
func (s *Controller) CommitClusterDrain(ctx context.Context, i ports.RequestIntent, mode ports.DrainMode) (out ports.RuntimeReport, err error) {
	if mode != ports.Drain && mode != ports.Open {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		prior, e := tx.request(i)
		if e != nil {
			return e
		}
		if prior != nil {
			return json.Unmarshal(prior, &out)
		}
		out.Draining = mode == ports.Drain
		if e = tx.exec("UPDATE controller_meta SET draining=?", out.Draining); e != nil {
			return e
		}
		doc, e := record.JSON(map[string]bool{"draining": out.Draining})
		if e != nil {
			return e
		}
		return tx.saveRequest(i, doc)
	})
	return
}
func (s *Controller) RuntimeInventory(ctx context.Context) (out ports.RuntimeReport, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		if e := tx.QueryRowContext(ctx, "SELECT draining FROM controller_meta").Scan(&out.Draining); e != nil {
			return e
		}
		var e error
		out.PendingCommands, e = tx.commands("WHERE state IN ('pending','dispatch_unknown') ORDER BY seq LIMIT 50")
		if e != nil {
			return e
		}
		var tasks struct{ Reserved, Unsettled, Waiting, Unknown, Active int }
		if e = tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE reserved),
 count(*) FILTER (WHERE json_extract(document,'$.Status') IN ('queued','dispatch_unknown','reconciling','stop_requested')),
 count(*) FILTER (WHERE json_extract(document,'$.Status')='waiting_input'),
 count(*) FILTER (WHERE json_extract(document,'$.Snapshot.Document.execution.state')='unknown'),
 count(*) FILTER (WHERE json_extract(document,'$.Snapshot.Document.execution.state') IN ('active','running')) FROM tasks`).Scan(&tasks.Reserved, &tasks.Unsettled, &tasks.Waiting, &tasks.Unknown, &tasks.Active); e != nil {
			return e
		}
		var pending int
		if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM commands WHERE state IN ('pending','dispatch_unknown')").Scan(&pending); e != nil {
			return e
		}
		doc, e := record.JSON(map[string]any{
			"maintenance": map[string]any{"draining": out.Draining, "version": controllerVersion}, "node_protocol": record.NodeProtocol,
			"tasks":              map[string]int{"reserved": tasks.Reserved, "unsettled": tasks.Unsettled, "waiting_human": tasks.Waiting, "unknown": tasks.Unknown, "active": tasks.Active},
			"unsettled_commands": pending,
		})
		out.Document = record.Document(doc)
		return e
	})
	return
}

func (s *Controller) BoardNotifications() ports.BoardNotificationStore {
	return record.NotificationLedger{Run: s.db.ledgerRun}
}

// LockRole keeps one listener and one scheduler per local controller file.
// The CLI can still open the same file for short, serialized transactions.
func (s *Controller) LockRole(ctx context.Context, role string) (ports.FileLease, error) {
	switch role {
	case "serve", "scheduler":
		return lock(ctx, s.Path+"."+role+".lock", true, false)
	default:
		return nil, record.Error(ports.ErrUsage)
	}
}

func controllerTime() time.Time { return time.Now().UTC() }
