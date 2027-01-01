package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const controllerVersion = 2

// Workflow leases use monotonically increasing fences. The member index
// maps transport task IDs back to the sole authoritative workflow row.
const controllerWorkflowDDL = `
CREATE TABLE workflows (
 id TEXT PRIMARY KEY, owner TEXT NOT NULL, request_key TEXT NOT NULL, request_digest TEXT NOT NULL,
 spec TEXT NOT NULL, spec_digest TEXT NOT NULL, state TEXT NOT NULL, stop_requested INTEGER NOT NULL DEFAULT 0,
 control_epoch INTEGER NOT NULL DEFAULT 0, lease_owner TEXT, fence INTEGER NOT NULL DEFAULT 0, lease_until INTEGER,
 created_at REAL NOT NULL, updated_at REAL NOT NULL, UNIQUE(owner,request_key));
CREATE TABLE workflow_tasks(task_id TEXT PRIMARY KEY, workflow_id TEXT NOT NULL REFERENCES workflows(id),name TEXT NOT NULL, UNIQUE(workflow_id,name));
CREATE TABLE workflow_slots(workflow_id TEXT NOT NULL REFERENCES workflows(id),name TEXT NOT NULL,node_id TEXT NOT NULL REFERENCES nodes(id),
 PRIMARY KEY(workflow_id,name,node_id));
CREATE INDEX workflow_capacity ON workflow_slots(node_id);
CREATE TABLE workflow_commands(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, workflow_id TEXT NOT NULL REFERENCES workflows(id),
 operation TEXT NOT NULL, principal TEXT NOT NULL, arguments TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending', result TEXT);
CREATE INDEX workflow_history ON workflow_commands(workflow_id,seq);
CREATE INDEX workflow_pending ON workflow_commands(workflow_id,state);
`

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
	execution                       *Local
	runtimeVersion                  string
	executionInstance               ports.InstanceID
	Projects                        *ProjectStore
	projectTaskDB, projectControlID string
	embedded                        ports.NodeID
	peers                           map[ports.NodeID]EmbeddedPeer
	Cluster                         ports.ClusterID
	Path                            string
	Policy                          ports.JSONDocument
	Codec                           ports.ContractCodec
	db                              *database
	nodes                           map[ports.NodeID]record.ClusterNodeConfig
	digest                          ports.SHA256
	reloaded                        *atomic.Pointer[controllerPolicy]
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

// Initialize creates or explicitly upgrades a controller after checking its binding.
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
			if err := s.loadEnrollment(ctx, tx); err != nil {
				return err
			}
			return s.check(ctx, tx)
		}
		if v == 1 {
			if err := s.check(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, controllerWorkflowDDL); err != nil {
				return err
			}
			return setVersion(ctx, tx, controllerVersion)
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
		if _, err := tx.ExecContext(ctx, controllerDDL+controllerWorkflowDDL+ingressDDL+record.BoardNotificationDDL); err != nil {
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
	return s.openController(ctx, false)
}

func (s *Controller) openController(ctx context.Context, readonly bool) error {
	if err := s.validate(); err != nil {
		return err
	}
	if err := s.privateFile(); err != nil {
		return mapError(err)
	}
	db, err := open(ctx, s.Path, controllerVersion, ports.ErrClusterSchemaMismatch, readonly)
	if err != nil {
		return err
	}
	if err = db.read(ctx, func(tx *sql.Tx) error {
		if err := s.loadEnrollment(ctx, tx); err != nil {
			return err
		}
		return s.check(ctx, tx)
	}); err != nil {
		db.Close()
		return err
	}
	s.db = db
	s.reloaded = new(atomic.Pointer[controllerPolicy])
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

type controllerPolicy struct {
	digest   ports.SHA256
	document ports.JSONDocument
}

func (s *Controller) policy() controllerPolicy {
	if s.reloaded != nil {
		if live := s.reloaded.Load(); live != nil {
			return *live
		}
	}
	return controllerPolicy{s.digest, s.Policy}
}

// ReloadPolicy updates only the external controller's mutable authorization
// fields. Persist the exact new binding so reopening rejects stale configs.
func (s *Controller) ReloadPolicy(ctx context.Context, next ports.JSONDocument) error {
	if s.embedded != "" || s.db == nil || s.reloaded == nil {
		return record.Error(ports.ErrBindingChanged)
	}
	if err := record.ReloadablePolicy(s.Policy, next); err != nil {
		return err
	}
	raw, err := contract.CanonicalJSON(next)
	if err != nil {
		return err
	}
	lease, err := s.lockExecutionGrants(ctx, true)
	if err != nil {
		return err
	}
	defer lease.Release()
	to := record.Digest(raw)
	err = s.db.write(ctx, func(tx *sql.Tx) error {
		if err := affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE controller_meta SET policy_sha=? WHERE singleton=1 AND cluster=? AND policy_sha IN (?,?)",
			to, s.Cluster, s.policy().digest, to); err != nil {
			return err
		}
		return s.cancelRevokedParentClaims(ctx, controllerTx{tx, ctx, raw})
	})
	if err == nil {
		if to == s.digest {
			s.reloaded.Store(nil)
		} else {
			s.reloaded.Store(&controllerPolicy{to, raw})
		}
	}
	return err
}

func (s *Controller) check(ctx context.Context, tx *sql.Tx) error {
	return s.checkDigest(ctx, tx, s.policy().digest)
}

func (s *Controller) checkDigest(ctx context.Context, tx *sql.Tx, expected ports.SHA256) error {
	var id ports.ClusterID
	var digest ports.SHA256
	if err := tx.QueryRowContext(ctx, "SELECT cluster,policy_sha FROM controller_meta WHERE singleton=1").Scan(&id, &digest); err != nil {
		return record.Error(ports.ErrClusterSchemaMismatch)
	}
	if id != s.Cluster || digest != expected {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

type controllerTx struct {
	*sql.Tx
	ctx    context.Context
	policy ports.JSONDocument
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
		policy := s.policy()
		if err := s.checkDigest(ctx, tx, policy.digest); err != nil {
			return err
		}
		if err := fn(controllerTx{tx, ctx, policy.document}); err != nil {
			return err
		}
		// A request may have waited for the writer or replayed a receipt.
		// Abort the transaction if its authenticated policy was replaced.
		if write {
			return contract.CheckWritePolicy(ctx)
		}
		return nil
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
	// Parent submissions own their key in workflows. Check that namespace
	// again under the admission write lock even after a read-side miss.
	if i.Operation == ports.OpSubmit {
		var taken bool
		if err := tx.QueryRowContext(tx.ctx, "SELECT EXISTS(SELECT 1 FROM workflows WHERE owner=? AND request_key=?)", i.Caller.Principal, i.Key).Scan(&taken); err != nil {
			return nil, err
		}
		if taken {
			return nil, record.Error(ports.ErrRequestConflict)
		}
	}
	var digest ports.SHA256
	var data []byte
	err := tx.QueryRowContext(tx.ctx, "SELECT digest,data FROM receipts WHERE principal=? AND operation=? AND key=?", i.Caller.Principal, i.Operation, i.Key).Scan(&digest, &data)
	if err == sql.ErrNoRows {
		return nil, tx.rejectMigratedRequestKey(i)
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
func (s *Controller) RuntimeInventory(ctx context.Context) (ports.RuntimeReport, error) {
	return s.runtimeInventory(ctx, nil)
}

// UpgradeInventory checks the embedded authority without starting its scheduler
// or opening a writer. Node-local execution evidence is checked separately.
func (s *Controller) UpgradeInventory(ctx context.Context, instance ports.InstanceID, runs []ports.RunRecord) (ports.RuntimeReport, error) {
	if s.embedded == "" || s.db != nil {
		return ports.RuntimeReport{}, record.Error(ports.ErrUsage)
	}
	if err := s.openController(ctx, true); err != nil {
		return ports.RuntimeReport{}, err
	}
	defer s.Close()
	return s.runtimeInventory(ctx, &upgradeExecutors{instance, runs})
}

type upgradeExecutors struct {
	instance ports.InstanceID
	runs     []ports.RunRecord
}

// Every active reservation must identify a live run in this installation.
// VerifyUpgradeRuns checks the executor identity and handover protocol.
func (s *Controller) checkUpgradeExecutors(tx controllerTx, live *upgradeExecutors) error {
	rows, err := tx.QueryContext(tx.ctx, "SELECT "+controllerTaskColumns+` FROM tasks WHERE reserved OR json_extract(document,'$.Status')='running' OR json_extract(document,'$.Snapshot.Document.execution.state') IN ('active','running')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	active := make(map[ports.TaskID]ports.RunID, len(live.runs))
	for _, run := range live.runs {
		if _, duplicate := active[run.Binding.Task.ID]; duplicate || run.Binding.RunID == "" {
			return record.Error(ports.ErrBusy)
		}
		active[run.Binding.Task.ID] = run.Binding.RunID
	}
	for rows.Next() {
		t, err := s.scanTask(rows)
		if err != nil {
			return err
		}
		id := t.Placement.LocalTaskID
		if !s.matchesUpgradeRun(t, live.instance, active[id]) {
			return record.Error(ports.ErrBusy)
		}
		delete(active, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(active) != 0 {
		return record.Error(ports.ErrBusy)
	}
	return nil
}

func (s *Controller) matchesUpgradeRun(t controlTask, instance ports.InstanceID, run ports.RunID) bool {
	var checkpoint record.ClusterObservation
	return t.Placement.Node.Node == s.embedded && t.Placement.Node.Instance == instance && run != "" &&
		t.Status == "running" && t.Desired != "stop" && t.Placement.Reserved && t.Fault == nil &&
		t.Snapshot != nil && json.Unmarshal(t.Snapshot.Document, &checkpoint) == nil &&
		checkpoint.Execution.Verified && !checkpoint.Execution.Stop && checkpoint.Execution.State == "running" &&
		checkpoint.Execution.Run != nil && *checkpoint.Execution.Run == run
}

func (s *Controller) runtimeInventory(ctx context.Context, upgrade *upgradeExecutors) (out ports.RuntimeReport, err error) {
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
		var pending, slots, unsettled, waiting int
		if e = tx.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM commands WHERE state IN ('pending','dispatch_unknown'))+
 (SELECT count(*) FROM workflow_commands WHERE state IN ('pending','executing','unknown')),
 (SELECT count(*) FROM workflow_slots),
 count(*) FILTER (WHERE `+workflowUnsettled+`),
 count(*) FILTER (WHERE json_extract(state,'$.status') IN ('waiting_input','awaiting_acceptance')) FROM workflows w`).Scan(&pending, &slots, &unsettled, &waiting); e != nil {
			return e
		}
		if upgrade != nil {
			if pending != 0 || slots != 0 || unsettled != 0 || tasks.Unsettled != 0 || tasks.Unknown != 0 {
				return record.Error(ports.ErrBusy)
			}
			if err := s.checkUpgradeExecutors(tx, upgrade); err != nil {
				return err
			}
		}
		doc, e := record.JSON(map[string]any{
			"maintenance": map[string]any{"draining": out.Draining, "version": controllerVersion}, "node_protocol": record.NodeProtocol,
			"tasks":              map[string]int{"reserved": tasks.Reserved, "unsettled": tasks.Unsettled, "waiting_human": tasks.Waiting, "unknown": tasks.Unknown, "active": tasks.Active},
			"unsettled_commands": pending,
			"workflow_slots":     slots,
			"workflows":          map[string]int{"unsettled": unsettled, "waiting_human": waiting},
		})
		out.Document = record.Document(doc)
		return e
	})
	return
}

func (s *Controller) BoardNotifications() ports.BoardNotificationStore {
	return record.NotificationLedger{FailureMuted: originFailureMuted, Run: func(ctx context.Context, write bool, fn func(record.NotificationQuery) error) error {
		return s.transaction(ctx, write, func(tx controllerTx) error {
			return runNotificationQuery(ctx, tx.Tx, fn)
		})
	}}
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

func (tx controllerTx) bindIngress(task ports.TaskBinding, cmd *ports.CommandID) error {
	attempt := ports.Ingress(tx.ctx)
	if attempt == nil {
		return nil
	}
	return affectedRow(tx.Tx, tx.ctx, ports.ErrNotFound, `UPDATE lifecycle_ingress SET
 repo=coalesce(nullif(?,''),repo),task=?,command=coalesce(?,''),logical=?
 WHERE id=? AND principal=? AND authority=? AND outcome='pending'`,
		task.Repository.Alias, task.ID, cmd, attempt.LogicalID, attempt.ID, attempt.Principal, attempt.Authority)
}
