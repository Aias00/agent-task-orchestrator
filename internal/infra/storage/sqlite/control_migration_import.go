package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const migrationLinksDDL = `CREATE TABLE IF NOT EXISTS legacy_link_sources(source TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS legacy_task_links(
	source TEXT NOT NULL, old_id TEXT NOT NULL, task_id TEXT NOT NULL, PRIMARY KEY(source,old_id))`

// WriteMigrationLinks records only explicit old addresses. The resolved ID
// still goes through the controller's normal request authorization.
func WriteMigrationLinks(ctx context.Context, path string, links map[string]map[ports.TaskID]ports.TaskID) error {
	db, err := connect(path, "rw")
	if err != nil {
		return err
	}
	defer db.Close()
	return transaction(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, migrationLinksDDL); err != nil {
			return err
		}
		for source, entries := range links {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO legacy_link_sources VALUES(?)", source); err != nil {
				return err
			}
			for old, current := range entries {
				if err := affectedRow(tx, ctx, ports.ErrTaskIDCollision, `INSERT INTO legacy_task_links VALUES(?,?,?)
					ON CONFLICT(source,old_id) DO UPDATE SET task_id=excluded.task_id WHERE legacy_task_links.task_id=excluded.task_id`, source, old, current); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Controller) ResolveMigrationLink(ctx context.Context, source string, id ports.TaskID) (task ports.TaskID, migrated bool, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		exists, err := migrationTableExists(ctx, tx.Tx, "legacy_link_sources")
		if err != nil || !exists {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM legacy_link_sources WHERE source=?1),
			COALESCE((SELECT task_id FROM legacy_task_links WHERE source=?1 AND old_id=?2),'')`, source, id).Scan(&migrated, &task)
	})
	return
}

// EnrollMigratedLedger changes the role of an independent copy. All task,
// run, input and evidence rows retain their original values and identities.
func EnrollMigratedLedger(ctx context.Context, path string, instance ports.InstanceID) error {
	if instance == "" {
		return record.Error(ports.ErrBindingChanged)
	}
	return localMaintenance(ctx, path, false, func(tx *sql.Tx, v int) error {
		if v == standaloneUpgradeSchema {
			if _, err := tx.ExecContext(ctx, hostCheckHandoffDDL+maintenanceDDL+`CREATE INDEX IF NOT EXISTS idx_events_task_kind ON events(task_id,kind,id);`); err != nil {
				return err
			}
			if err := setVersion(ctx, tx, ports.LocalSchemaVersion); err != nil {
				return err
			}
		} else if v != ports.LocalSchemaVersion {
			return record.Error(ports.ErrLocalSchemaMismatch)
		}
		if _, err := tx.ExecContext(ctx, "CREATE TABLE embedded_execution(instance TEXT PRIMARY KEY NOT NULL)"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO embedded_execution VALUES(?)", instance)
		return err
	})
}

// MigrationLocalOwners extracts only recorded submitters. A local CLI task
// from before request journaling belongs to the OS operator. An API task
// without a unique admission record must be resolved on the old authority.
func MigrationLocalOwners(ctx context.Context, requestPath string) (map[ports.TaskID]ports.PrincipalID, error) {
	db, err := connect(requestPath, "ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	owners := make(map[ports.TaskID]ports.PrincipalID)
	err = transaction(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT task_id,principal FROM requests
			WHERE operation='submit' AND state='complete' AND task_id IS NOT NULL ORDER BY task_id,principal`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id ports.TaskID
			var owner ports.PrincipalID
			if err := rows.Scan(&id, &owner); err != nil {
				return err
			}
			if found, ok := owners[id]; ok && found != owner {
				return record.Error(ports.ErrBindingChanged)
			}
			owners[id] = owner
		}
		return rows.Err()
	})
	return owners, err
}

type MigrationLocalTask struct {
	Row          ports.TaskRecord
	Times        ports.TaskLifecycleTimes
	Run          *ports.RunID
	Input        []ports.InputRecord
	FailureMuted bool
}

// MigrationLocalTasks reads through the production codec and launch
// reconciliation barriers. An unresolved execution never becomes an idle row.
func (s *Local) MigrationLocalTasks(ctx context.Context) (out []MigrationLocalTask, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		tasks, err := readRows(ctx, tx, s.scanTask, "SELECT "+taskColumns+" FROM tasks ORDER BY id")
		if err != nil {
			return err
		}
		for _, t := range tasks {
			if err := record.VerifySpec(t.Spec); err != nil {
				return err
			}
			check := t
			if check.WorktreeState == "archived" {
				check.WorktreeState = ""
			}
			if err := s.idle(ctx, tx, check); err != nil {
				return fmt.Errorf("task %s: %w", t.Summary.Task.ID, err)
			}
			if t.HostGit != nil && (t.HostGit.State == ports.EffectUnknown || t.HostGit.State == ports.EffectPrepared || t.HostGit.PushPending) {
				return contract.Error(ports.ErrExecutionUnknown, &t.Summary.Task.ID)
			}
			rows, err := inputs(ctx, tx, t.Summary.Task.ID)
			if err != nil {
				return err
			}
			materials := inputRecords(rows)
			for i, in := range materials {
				if err := record.VerifyInput(s.codec, in, t.Summary.Task.ID, ports.Revision(i+1)); err != nil {
					return err
				}
			}
			muted, err := taskFailureMuted(ctx, tx, t.Summary.Task.ID)
			if err != nil {
				return err
			}
			out = append(out, MigrationLocalTask{Row: t.TaskRecord, Times: t.times, Run: t.active, Input: materials, FailureMuted: muted})
		}
		return nil
	})
	return
}

type MigrationStandalone struct {
	Task         ports.ClusterTask
	Inputs       []ports.InputRecord
	FailureMuted bool
}

// ImportMigratedStandalone installs already settled rows without admitting a
// submit command, reserving capacity, or manufacturing a check receipt.
func (s *Controller) ImportMigratedStandalone(ctx context.Context, rows []MigrationStandalone) error {
	return s.transaction(ctx, true, func(tx controllerTx) error {
		if err := tx.exec(controllerBoardDDL); err != nil {
			return err
		}
		for _, row := range rows {
			t := row.Task
			if t.Placement.Reserved || t.Lease != nil || t.PublishRun != nil || t.Lifecycle.UpdatedAt == nil || t.Lifecycle.CreatedAt == nil ||
				t.Task.Owner == "" || !t.MigratedHistory || t.Snapshot == nil {
				return record.Error(ports.ErrStateCorrupt)
			}
			if err := checkClusterTaskCollision(ctx, tx, t.Task.ID); err != nil {
				return err
			}
			var snapshot record.ClusterObservation
			if err := json.Unmarshal(t.Snapshot.Document, &snapshot); err != nil {
				return err
			}
			control := controlTask{ClusterTask: t, Times: t.Lifecycle, FailureMuted: row.FailureMuted}
			if row.FailureMuted && failedState(t.Status) {
				control.MutedFailureRun = snapshot.Execution.Run
				if control.MutedFailureRun == nil {
					control.MutedFailureRun = new(ports.RunID(""))
				}
			}
			doc, err := json.Marshal(control)
			if err != nil {
				return err
			}
			if err := tx.exec("INSERT INTO tasks(id,node,repo,reserved,updated,document) VALUES(?,?,?,0,?,?)",
				t.Task.ID, t.Placement.Node.Node, t.Placement.Repo, t.Lifecycle.UpdatedAt.UnixNano(), string(doc)); err != nil {
				return err
			}
			for _, in := range row.Inputs {
				doc, err := record.EncodeInput(in)
				if err != nil {
					return err
				}
				if err := tx.exec("INSERT INTO task_inputs(task,revision,record) VALUES(?,?,?)", t.Task.ID, in.Revision, doc); err != nil {
					return err
				}
			}
			if err := tx.boardPhase(t.Task.ID, t.Placement.LocalTaskID, t.Placement.Node.Node, t.Status, snapshot.Execution.Stop,
				snapshot.Execution.Run, nil, *t.Lifecycle.UpdatedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

const migrationExecutionDDL = `CREATE TABLE migrated_execution_tasks (
	task TEXT PRIMARY KEY REFERENCES tasks(id), owner TEXT NOT NULL, instance TEXT NOT NULL,
	repo_root TEXT NOT NULL, repo_key TEXT NOT NULL, base_commit TEXT NOT NULL, spec_sha256 TEXT NOT NULL)`

// BindMigratedExecution records the verified local rows in the private node copy.
func (s *Local) BindMigratedExecution(ctx context.Context, rows []MigrationStandalone) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, migrationExecutionDDL); err != nil {
			return err
		}
		for _, row := range rows {
			t := row.Task
			if !t.MigratedHistory || t.Placement.Node.Instance != s.instance || t.Task.Owner == "" {
				return record.Error(ports.ErrBindingChanged)
			}
			err := affectedRow(tx, ctx, ports.ErrBindingChanged, `INSERT INTO migrated_execution_tasks
				SELECT id,?,?,repo_root,repo_key,base_commit,spec_sha256 FROM tasks
				WHERE id=? AND repo_root=? AND repo_key=? AND base_commit=? AND spec_sha256=?`,
				t.Task.Owner, s.instance, t.Placement.LocalTaskID, t.Spec.Repo.Root, t.Spec.Repo.Key, t.Spec.Base, t.Spec.Digest)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

const migratedExecutionMatch = `m.task=t.id AND m.repo_root=t.repo_root AND m.repo_key=t.repo_key
	AND m.base_commit=t.base_commit AND m.spec_sha256=t.spec_sha256 AND m.instance=(SELECT instance FROM embedded_execution)`

func (s *Local) MigratedExecutionOwner(ctx context.Context, b ports.TaskBinding) (owner ports.PrincipalID, err error) {
	if b.Node == nil || b.Node.Instance == "" || b.ParentID != nil || b.Kind != ports.StandaloneTask {
		return "", nil
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		exists, err := migrationTableExists(ctx, tx, "migrated_execution_tasks")
		if err != nil || !exists {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT coalesce((SELECT m.owner FROM migrated_execution_tasks m JOIN tasks t ON `+migratedExecutionMatch+`
			WHERE t.id=? AND t.repo_root=? AND t.repo_key=? AND m.instance=?),'')`, b.ID, b.Repository.Root, b.Repository.Key, b.Node.Instance).Scan(&owner)
	})
	return
}

// UpgradeMigratedController upgrades only a private SQLite target copy.
func UpgradeMigratedController(ctx context.Context, path string) error {
	return initialize(ctx, path, false, func(tx *sql.Tx, v int) error {
		switch v {
		case controllerVersion:
			return nil
		case 1:
			if _, err := tx.ExecContext(ctx, controllerWorkflowDDL); err != nil {
				return err
			}
			return setVersion(ctx, tx, controllerVersion)
		default:
			return record.Error(ports.ErrClusterSchemaMismatch)
		}
	})
}

// ImportMigratedWorkflows transfers the authority rows and member index. The
// private execution copy becomes a mirror for the same parent and member IDs.
func (s *Controller) ImportMigratedWorkflows(ctx context.Context, parents *Parents, binding ports.NodeBinding, repoAlias func(ports.Repository) ports.RepoAlias) error {
	type historicParent struct {
		row    record.Parent
		key    ports.RequestKey
		digest ports.SHA256
	}
	var history []historicParent
	err := parents.read(ctx, func(tx *sql.Tx) error {
		rows, err := readRows(ctx, tx, parents.scanParent, "SELECT "+parentFields+" FROM workflows ORDER BY id")
		if err != nil {
			return err
		}
		for _, p := range rows {
			item := historicParent{row: p}
			if err := tx.QueryRowContext(ctx, "SELECT request_key,request_digest FROM workflows WHERE id=?", p.Task.ID).
				Scan(&item.key, &item.digest); err != nil {
				return err
			}
			history = append(history, item)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, item := range history {
		p := item.row
		if p.Backend != "local" || p.Mirror || !migrationIdleState(p.Status, p.Stop) || p.CreatedAt == nil {
			return contract.Error(ports.ErrBindingChanged, &p.Task.ID)
		}
		repo := p.Task.Repository
		repo.Alias = repoAlias(repo)
		if _, err := s.EmbeddedRepositories(ctx, binding, &repo); err != nil {
			return err
		}
		plan, err := contract.ReadFrozenParent(p.SpecDoc, p.SpecDigest, repo)
		if err != nil {
			return err
		}
		plan.Integration, plan.FinalExecution = &binding.Node, &binding.Node
		for i := range plan.Children {
			plan.Children[i].Execution = &binding.Node
		}
		caps, err := contract.Encode(map[string]any{"instance_id": binding.Instance,
			"runtime": map[string]any{"execution_policy": ports.ObserverOnly}})
		if err != nil {
			return err
		}
		d, err := contract.AssembleClusterParent(repo.Alias, plan, map[ports.NodeID]ports.ParentDefinition{binding.Node: plan},
			map[ports.NodeID]ports.JSONDocument{binding.Node: caps})
		if err != nil {
			return err
		}
		if err := p.State.Set("backend", "cluster"); err != nil {
			return err
		}
		if err := p.State.Set("cluster_id", binding.Cluster); err != nil {
			return err
		}
		if len(p.Graph) > 0 {
			if err := p.State.Set(record.LegacyLocalGraphRevisions, len(p.Graph)); err != nil {
				return err
			}
		}
		body, err := p.EncodeState()
		if err != nil {
			return err
		}
		imported, err := record.DecodeParent(p.Task.ID, p.Task.Owner, string(d.Document), d.Digest, body, p.Stop, p.Epoch, record.Unix(p.Updated))
		if err != nil {
			return err
		}
		if err := imported.Prepare(s.Codec); err != nil {
			return err
		}
		imported.CreatedAt = p.CreatedAt
		if err := s.transaction(ctx, true, func(tx controllerTx) error {
			if err := s.verifyParentBinding(ctx, tx, imported, binding.Node, binding.Instance); err != nil {
				return err
			}
			for _, id := range record.ParentTaskIDs(imported) {
				if err := checkClusterTaskCollision(ctx, tx, id); err != nil {
					return err
				}
			}
			err := tx.exec(`INSERT INTO workflows(id,owner,request_key,request_digest,spec,spec_digest,state,stop_requested,control_epoch,created_at,updated_at)
				VALUES(?,?,?,?,?,?,?,?,?,?,?)`, p.Task.ID, p.Task.Owner, item.key, item.digest, string(d.Document), d.Digest, body,
				p.Stop, p.Epoch, record.Unix(*p.CreatedAt), record.Unix(p.Updated))
			if err != nil {
				return err
			}
			for _, c := range append(imported.Children, imported.Final) {
				if err := tx.exec("INSERT INTO workflow_tasks VALUES(?,?,?)", c.Task.ID, p.Task.ID, c.Task.ChildName); err != nil {
					return err
				}
			}
			if err := record.BindParentRoute(imported, tx.exec); err != nil {
				return err
			}
			return tx.parentPhases(imported.ParentSnapshot)
		}); err != nil {
			return err
		}
		if err := parents.markMigratedMirror(ctx, p, imported, repo, binding); err != nil {
			return err
		}
	}
	return nil
}

func (s *Parents) markMigratedMirror(ctx context.Context, old, p record.Parent, repo ports.Repository, binding ports.NodeBinding) error {
	spec, err := record.Decode[record.Object](string(p.SpecDoc))
	if err != nil {
		return err
	}
	if err := spec.Set("repo_root", repo.Root); err != nil {
		return err
	}
	if err := spec.Set("repo_key", repo.Key); err != nil {
		return err
	}
	doc, err := contract.Encode(spec)
	if err != nil {
		return err
	}
	mirror, err := record.Decode[record.Object](string(record.ExecutionParent(p.ParentSnapshot).Document))
	if err != nil {
		return err
	}
	for k, v := range map[string]any{"cluster_mirror": true, "mirror_node_id": binding.Node, "mirror_instance_id": binding.Instance} {
		if err := mirror.Set(k, v); err != nil {
			return err
		}
	}
	delete(mirror, "task_inputs")
	members := record.Get[map[string]record.Object](mirror, "nodes")
	for _, member := range members {
		delete(member, "task_inputs")
	}
	if err := mirror.Set("nodes", members); err != nil {
		return err
	}
	state, err := contract.Encode(mirror)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		return affectedRow(tx, ctx, ports.ErrBindingChanged, `UPDATE workflows SET owner='cluster-mirror',request_key=id,
			request_digest=?,spec_json=?,spec_digest=?,state_json=? WHERE id=? AND spec_digest=?`,
			p.SpecDigest, string(doc), contract.SHA256(doc), string(state), p.Task.ID, old.SpecDigest)
	})
}

// CopyMigrationNotificationRoutes transfers the delivery dedupe receipts and
// operator routes as part of the offline cutover. Retained node rows are only
// execution evidence and never drive migrated business delivery.
func CopyMigrationNotificationRoutes(ctx context.Context, controller, tasks string) error {
	db, err := connect(controller, "rw")
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS history", tasks); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"notification_routes", "notification_outbox"} {
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO main."+table+" SELECT * FROM history."+table); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (tx controllerTx) rejectMigratedRequestKey(i ports.RequestIntent) error {
	exists, err := migrationTableExists(tx.ctx, tx.Tx, "legacy_request_keys")
	if err != nil || !exists {
		return err
	}
	var taken bool
	err = tx.QueryRowContext(tx.ctx, `SELECT EXISTS(SELECT 1 FROM legacy_request_keys WHERE principal=? AND key_hash=?)`,
		i.Caller.Principal, record.Digest([]byte(i.Key))).Scan(&taken)
	if err == nil && taken {
		return contract.ErrorDetail(ports.ErrRequestConflict, nil, "This request key belongs to a pre-migration receipt.")
	}
	return err
}

// ImportMigrationIndexes keeps the historical run and request namespaces live
// without admitting replacement commands for them.
func ImportMigrationIndexes(ctx context.Context, controller, tasks, parents, requests string) error {
	db, err := connect(controller, "rw")
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	for _, source := range []struct{ alias, path string }{{"history", tasks}, {"graphs", parents}, {"transport", requests}} {
		if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS "+source.alias, source.path); err != nil {
			return err
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const indexes = `
		CREATE TABLE legacy_run_bindings(run TEXT PRIMARY KEY, task TEXT NOT NULL);
		INSERT INTO legacy_run_bindings SELECT id,task_id FROM history.runs;
		CREATE TABLE legacy_request_keys(principal TEXT NOT NULL,key_hash TEXT NOT NULL, PRIMARY KEY(principal,key_hash));
		INSERT INTO legacy_request_keys SELECT principal,key_hash FROM transport.requests;
		CREATE TABLE legacy_runtime_maintenance AS SELECT * FROM history.runtime_maintenance;
		UPDATE main.controller_meta SET draining=COALESCE((SELECT draining FROM main.legacy_runtime_maintenance WHERE id=1),0);
		UPDATE history.runtime_maintenance SET draining=0 WHERE id=1;
	`
	if _, err := tx.ExecContext(ctx, indexes); err != nil {
		return err
	}
	var graphEvents bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM graphs.sqlite_schema WHERE type='table' AND name='lifecycle_parent')`).Scan(&graphEvents); err != nil {
		return err
	}
	if graphEvents {
		if _, err := tx.ExecContext(ctx, parentTraceDDL+`INSERT INTO main.lifecycle_parent SELECT * FROM graphs.lifecycle_parent;`); err != nil {
			return err
		}
	}
	for _, item := range []struct{ schema, table, ddl string }{
		{"history", "task_history", taskHistoryDDL}, {"transport", "lifecycle_ingress", ingressDDL},
	} {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+item.schema+`.sqlite_schema WHERE type='table' AND name=?)`, item.table).Scan(&exists); err != nil {
			return err
		}
		if exists {
			if _, err := tx.ExecContext(ctx, item.ddl+";INSERT INTO main."+item.table+" SELECT * FROM "+item.schema+"."+item.table); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
