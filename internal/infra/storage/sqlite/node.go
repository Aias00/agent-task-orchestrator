package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const nodeDDL = `CREATE TABLE IF NOT EXISTS identity(id INTEGER PRIMARY KEY CHECK(id=1), instance TEXT NOT NULL, cluster_id TEXT, node_id TEXT);
CREATE TABLE IF NOT EXISTS commands(id TEXT PRIMARY KEY,task_id TEXT NOT NULL,digest TEXT NOT NULL,state TEXT NOT NULL,run_id TEXT,previous_run_id TEXT,result TEXT);
CREATE TABLE IF NOT EXISTS fences(task_id TEXT PRIMARY KEY,version INTEGER NOT NULL,epoch INTEGER NOT NULL);`

var taskIDPattern = regexp.MustCompile(`^task-[0-9a-f]{32}$`)

type Node struct {
	*database
	codec     ports.ContractCodec
	lifecycle bool
}

var _ ports.NodeJournal = (*Node)(nil)

func InitializeNode(ctx context.Context, path string) error {
	lease, err := lock(ctx, filepath.Join(filepath.Dir(path), "schema.lock"), true, true)
	if err != nil {
		return err
	}
	defer lease.Release()
	return initialize(ctx, path, true, func(tx *sql.Tx, v int) error {
		if v == ports.NodeJournalVersion {
			return nil
		}
		if v != 0 {
			return record.Error(ports.ErrLocalSchemaMismatch)
		}
		if _, err := tx.ExecContext(ctx, nodeDDL); err != nil {
			return err
		}
		id, err := record.ID("node")
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO identity(id,instance) VALUES(1,?)", id); err != nil {
			return err
		}
		return setVersion(ctx, tx, ports.NodeJournalVersion)
	})
}

func OpenNode(ctx context.Context, path string, codec ports.ContractCodec, readonly bool) (*Node, error) {
	db, err := open(ctx, path, ports.NodeJournalVersion, ports.ErrLocalSchemaMismatch, readonly)
	if err != nil {
		return nil, err
	}
	return &Node{database: db, codec: codec}, nil
}

func nodeBinding(ctx context.Context, tx *sql.Tx) (ports.NodeBinding, error) {
	var binding ports.NodeBinding
	err := tx.QueryRowContext(ctx, "SELECT instance,coalesce(cluster_id,''),coalesce(node_id,'') FROM identity WHERE id=1").Scan(&binding.Instance, &binding.Cluster, &binding.Node)
	return binding, err
}

func (n *Node) BindNode(ctx context.Context, cluster ports.ClusterID, node ports.NodeID) (binding ports.NodeBinding, err error) {
	if cluster == "" || node == "" {
		return binding, record.Error(ports.ErrUsage)
	}
	err = n.write(ctx, func(tx *sql.Tx) error {
		b, e := nodeBinding(ctx, tx)
		if e != nil {
			return e
		}
		if b.Cluster != "" && (b.Cluster != cluster || b.Node != node) {
			return record.Error(ports.ErrBindingChanged)
		}
		if b.Cluster == "" {
			if e = affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE identity SET cluster_id=?,node_id=? WHERE id=1 AND cluster_id IS NULL", cluster, node); e != nil {
				return e
			}
		}
		binding = ports.NodeBinding{Cluster: cluster, Node: node, Instance: b.Instance}
		return nil
	})
	return
}

func (n *Node) LockTask(ctx context.Context, id ports.TaskID) (ports.FileLease, error) {
	if n.writer == nil {
		return nil, record.Error(ports.ErrForbidden)
	}
	if !taskIDPattern.MatchString(string(id)) {
		return nil, record.Error(ports.ErrInvalidID)
	}
	return lock(ctx, filepath.Join(filepath.Dir(n.path), string(id)+".lock"), true, false)
}

func fenceNode(ctx context.Context, tx *sql.Tx, f ports.NodeFence, independent bool, update bool) error {
	b, err := nodeBinding(ctx, tx)
	if err != nil {
		return err
	}
	if b.Cluster == "" || b != f.Binding {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	if !taskIDPattern.MatchString(string(f.TaskID)) || f.Epoch < 1 || f.Version < 1 {
		return record.Error(ports.ErrUsage)
	}
	var version int64
	var epoch ports.Epoch
	err = tx.QueryRowContext(ctx, "SELECT version,epoch FROM fences WHERE task_id=?", f.TaskID).Scan(&version, &epoch)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if f.Epoch < epoch || (!independent && f.Version < version) {
		return record.Error(ports.ErrLeaseLost)
	}
	if !update {
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO fences(task_id,version,epoch) VALUES(?,?,?) ON CONFLICT(task_id)
		DO UPDATE SET version=excluded.version,epoch=excluded.epoch`, f.TaskID, max(f.Version, version), f.Epoch)
	return err
}

func (n *Node) RecordFence(ctx context.Context, f ports.NodeFence) error {
	return n.write(ctx, func(tx *sql.Tx) error { return fenceNode(ctx, tx, f, false, true) })
}

func independentCommand(k ports.CommandKind) bool {
	// Reconciliation can read past a newer STOP version. Fresh maintenance
	// effects still require the exact current version under the PG fence.
	return k == ports.CommandAnswer || k == ports.CommandAccept || k.StandaloneMaintenance()
}

func localCommand(ctx context.Context, tx *sql.Tx, f ports.NodeFence, c ports.CommandRecord) (*ports.JournalEntry, error) {
	// Under a newer STOP, reconciliation uses the newer version and epoch
	// to read or close a retained identity. Effect preparation requires equality.
	reconciling := c.State == ports.CommandUnknown && c.Version > 0 && c.Version < f.Version
	if c.TaskID != f.TaskID || c.ID == "" || c.Digest == "" || c.Version != f.Version && !reconciling {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	if err := fenceNode(ctx, tx, f, independentCommand(c.Kind), false); err != nil {
		return nil, err
	}
	j := ports.JournalEntry{Command: c, Fence: f}
	var task ports.TaskID
	var digest ports.SHA256
	var state string
	var result *string
	err := tx.QueryRowContext(ctx, "SELECT task_id,digest,state,run_id,previous_run_id,result FROM commands WHERE id=?", c.ID).Scan(&task, &digest, &state, &j.RunID, &j.PreviousRunID, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if task != c.TaskID || digest != c.Digest {
		return nil, record.Error(ports.ErrRequestConflict)
	}
	if j.RunID != nil && !contract.ValidID(string(*j.RunID), "run") ||
		j.PreviousRunID != nil && !contract.ValidID(string(*j.PreviousRunID), "run") {
		return nil, record.Error(ports.ErrStateCorrupt)
	}
	switch state {
	case "reserved", "launching":
		if result != nil || (state == "launching") != (j.RunID != nil) {
			return nil, record.Error(ports.ErrStateCorrupt)
		}
		j.State = ports.EffectUnknown
	case "recorded":
		j.State = ports.EffectApplied
		if result == nil || !json.Valid([]byte(*result)) {
			return nil, record.Error(ports.ErrStateCorrupt)
		}
		j.Receipt = record.Document(*result)
	default:
		return nil, record.Error(ports.ErrStateCorrupt)
	}
	return &j, nil
}

func (n *Node) ReadCommand(ctx context.Context, f ports.NodeFence, c ports.CommandRecord) (out *ports.JournalEntry, err error) {
	err = n.read(ctx, func(tx *sql.Tx) error { out, err = localCommand(ctx, tx, f, c); return err })
	return
}

// PendingCommands reports the identities retained by the node's effect journal.
func (n *Node) PendingCommands(ctx context.Context) (out []ports.CommandRecord, err error) {
	err = n.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT id,task_id,digest,state FROM commands WHERE state <> 'recorded' ORDER BY rowid")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var command ports.CommandRecord
			var state string
			if err := rows.Scan(&command.ID, &command.TaskID, &command.Digest, &state); err != nil {
				return err
			}
			switch state {
			case "reserved":
				command.State = ports.CommandPending
			case "launching":
				command.State = ports.CommandUnknown
			default:
				return record.Error(ports.ErrStateCorrupt)
			}
			out = append(out, command)
		}
		return rows.Err()
	})
	return
}

func (n *Node) LastRun(ctx context.Context, id ports.TaskID) (run *ports.RunID, err error) {
	err = n.read(ctx, func(tx *sql.Tx) error {
		e := tx.QueryRowContext(ctx, `SELECT run FROM (
			SELECT rowid AS seq,coalesce(run_id,CASE WHEN state='recorded' AND json_valid(result) THEN
				CASE WHEN json_extract(result,'$.ok')=1 AND json_extract(result,'$.data.reconciled')=1 AND
				json_type(result,'$.data.local_task_id')='text' THEN json_extract(result,'$.data.run_id') END END) AS run
			FROM commands WHERE task_id=?) WHERE run IS NOT NULL ORDER BY seq DESC LIMIT 1`, id).Scan(&run)
		if e == nil && (run == nil || !contract.ValidID(string(*run), "run")) {
			return record.Error(ports.ErrStateCorrupt)
		}
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		return e
	})
	return
}

// UnresolvedMemberReservation checks all retained reservations for the
// physical member. A different command ID cannot replace an unknown effect.
func (n *Node) UnresolvedMemberReservation(ctx context.Context, id ports.TaskID) (pending bool, err error) {
	err = n.read(ctx, func(tx *sql.Tx) error {
		pending, err = unresolvedNodeReservation(ctx, tx, id)
		return err
	})
	return
}

func unresolvedNodeReservation(ctx context.Context, tx *sql.Tx, id ports.TaskID) (pending bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM commands
		WHERE task_id=? AND state IN ('reserved','launching'))`, id).Scan(&pending)
	return
}

func (n *Node) ReserveCommand(ctx context.Context, j ports.JournalEntry) (out ports.JournalEntry, err error) {
	err = n.write(ctx, func(tx *sql.Tx) error {
		prior, e := localCommand(ctx, tx, j.Fence, j.Command)
		if e != nil {
			return e
		}
		if prior != nil {
			return record.Error(ports.ErrRequestUnresolved)
		}
		if j.Command.Kind.LaunchesStandalone() || j.Command.Kind.StandaloneMaintenance() {
			pending, err := unresolvedNodeReservation(ctx, tx, j.Command.TaskID)
			if err != nil {
				return err
			}
			if pending {
				return record.Error(ports.ErrExecutionUnknown)
			}
		}
		if e = fenceNode(ctx, tx, j.Fence, independentCommand(j.Command.Kind), true); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO commands(id,task_id,digest,state,previous_run_id) VALUES(?,?,?,'reserved',?)`,
			j.Command.ID, j.Command.TaskID, j.Command.Digest, j.PreviousRunID); e != nil {
			return e
		}
		if err := n.traceCommand(ctx, tx, j, nil, "reserved"); err != nil {
			return err
		}
		out = j
		out.State = ports.EffectPrepared
		return nil
	})
	return
}

func (n *Node) RecordPrepared(ctx context.Context, j ports.JournalEntry, id ports.RunID) error {
	if j.Fence.Version != j.Command.Version {
		return record.Error(ports.ErrLeaseLost)
	}
	if !contract.ValidID(string(id), "run") {
		return record.Error(ports.ErrInvalidID)
	}
	return n.write(ctx, func(tx *sql.Tx) error {
		prior, err := localCommand(ctx, tx, j.Fence, j.Command)
		if err != nil {
			return err
		}
		if prior == nil {
			return record.Error(ports.ErrRequestUnresolved)
		}
		if prior.RunID != nil {
			if *prior.RunID == id {
				return nil
			}
			return record.Error(ports.ErrRequestConflict)
		}
		if err = affectedRow(tx, ctx, ports.ErrRequestConflict, "UPDATE commands SET state='launching',run_id=? WHERE id=? AND state='reserved'", id, j.Command.ID); err != nil {
			return err
		}
		return n.traceCommand(ctx, tx, j, &id, "prepared")
	})
}

func (n *Node) FinishCommand(ctx context.Context, j ports.JournalEntry) error {
	if n.codec == nil {
		return record.Error(ports.ErrInvalidJSON)
	}
	receipt, err := n.codec.CanonicalJSON(j.Receipt)
	if err != nil {
		return err
	}
	return n.write(ctx, func(tx *sql.Tx) error {
		prior, err := localCommand(ctx, tx, j.Fence, j.Command)
		if err != nil {
			return err
		}
		if prior == nil {
			return record.Error(ports.ErrRequestUnresolved)
		}
		if !record.Equal(prior.RunID, j.RunID) {
			return record.Error(ports.ErrBindingChanged)
		}
		if prior.State == ports.EffectApplied {
			b, err := n.codec.CanonicalJSON(prior.Receipt)
			if err != nil {
				return err
			}
			if string(b) != string(receipt) {
				return record.Error(ports.ErrRequestConflict)
			}
			return nil
		}
		if err = affectedRow(tx, ctx, ports.ErrRequestConflict, "UPDATE commands SET state='recorded',result=? WHERE id=? AND state IN ('reserved','launching')", string(receipt), j.Command.ID); err != nil {
			return err
		}
		state := "recorded"
		// Reconciliation can retain explicit negative evidence without issuing.
		var result struct {
			NotIssued bool `json:"dispatch_not_issued"`
		}
		if json.Unmarshal(receipt, &result) == nil && result.NotIssued {
			state = "not_issued"
		}
		return n.traceCommand(ctx, tx, j, j.RunID, state)
	})
}

// CheckParentJournalFence is read-only. Python stored the raw parent control
// epoch as fences.version, including zero. A Go command uses epoch+1 as
// its version. A retained Go command row proves that encoding for this member.
func (n *Node) CheckParentJournalFence(ctx context.Context, task ports.TaskID, parent ports.ParentFence) error {
	return n.read(ctx, func(tx *sql.Tx) error {
		var version int64
		var epoch ports.Epoch
		var typed bool
		err := tx.QueryRowContext(ctx, `SELECT f.version,f.epoch,
			EXISTS(SELECT 1 FROM commands WHERE task_id=f.task_id)
			FROM fences f WHERE f.task_id=?`, task).Scan(&version, &epoch, &typed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		current := int64(parent.ControlEpoch)
		if typed {
			current++
		}
		if parent.Fence < epoch || current < version {
			return record.Error(ports.ErrLeaseLost)
		}
		return nil
	})
}

// SuccessorCursor is observed under the same per-task lock as Apply. An
// unfinished command cannot be used to prove that an execution is idle.
func (n *Node) SuccessorCursor(ctx context.Context, id ports.TaskID) (cursor int64, err error) {
	err = n.read(ctx, func(tx *sql.Tx) error {
		var pending int
		if e := tx.QueryRowContext(ctx, "SELECT coalesce(max(rowid),0),count(*) FILTER (WHERE state<>'recorded') FROM commands WHERE task_id=?", id).Scan(&cursor, &pending); e != nil {
			return e
		}
		if pending != 0 || cursor < 1 {
			return record.Error(ports.ErrRequestUnresolved)
		}
		return nil
	})
	return
}
