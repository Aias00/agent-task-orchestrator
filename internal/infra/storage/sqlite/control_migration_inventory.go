package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// InspectMigrationLedger reads a private copy of an offline ledger. Copying is
// handled by the caller so SQLite can never create sidecars beside the source.
func InspectMigrationLedger(ctx context.Context, path, role string) (out record.MigrationLedger, err error) {
	db, err := connect(path, "ro")
	if err != nil {
		return out, err
	}
	defer db.Close()
	err = transaction(ctx, db, func(tx *sql.Tx) error {
		if err := checkMigrationSQLite(ctx, tx); err != nil {
			return err
		}
		if out.Schema, err = version(ctx, tx); err != nil {
			return err
		}
		check := migrationSQLiteRoles[role]
		if check == nil {
			return record.Error(ports.ErrUsage)
		}
		if err := check(ctx, tx, &out); err != nil {
			return err
		}
		return migrationSQLiteDigests(ctx, tx, &out)
	})
	return out, err
}

func checkMigrationSQLite(ctx context.Context, tx *sql.Tx) error {
	var integrity string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return record.Error(ports.ErrStateCorrupt)
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return record.Error(ports.ErrStateCorrupt)
	}
	return rows.Err()
}

func migrationSQLiteDigests(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger) error {
	type schemaEntry struct{ Type, Name, SQL string }
	entries, err := readRows(ctx, tx, func(r scanner) (schemaEntry, error) {
		var entry schemaEntry
		err := r.Scan(&entry.Type, &entry.Name, &entry.SQL)
		return entry, err
	}, "SELECT type,name,COALESCE(sql,'') FROM sqlite_schema ORDER BY type,name")
	if err != nil {
		return err
	}
	out.Tables = make(map[string]record.MigrationTable)
	for _, entry := range entries {
		if entry.Type != "table" {
			continue
		}
		table := `"` + strings.ReplaceAll(entry.Name, `"`, `""`) + `"`
		info, err := digestMigrationTable(ctx, tx, table)
		if err != nil {
			return err
		}
		out.Tables[entry.Name] = info
	}
	out.Digest, err = record.MigrationDigest([]any{out.Schema, entries, out.Tables})
	return err
}

func digestMigrationTable(ctx context.Context, tx *sql.Tx, table string) (out record.MigrationTable, err error) {
	probe, err := tx.QueryContext(ctx, "SELECT * FROM "+table+" LIMIT 0")
	if err != nil {
		return out, err
	}
	names, err := probe.Columns()
	probe.Close()
	if err != nil {
		return out, err
	}
	order := make([]string, len(names))
	values, scan := make([]any, len(names)), make([]any, len(names))
	for i := range names {
		// Break collation ties and distinguish mixed storage classes.
		name := `"` + strings.ReplaceAll(names[i], `"`, `""`) + `"`
		order[i] = "typeof(" + name + ")," + name + " COLLATE BINARY"
		scan[i] = &values[i]
	}
	rows, err := tx.QueryContext(ctx, "SELECT * FROM "+table+" ORDER BY "+strings.Join(order, ","))
	if err != nil {
		return out, err
	}
	defer rows.Close()
	hash := sha256.New()
	encode := json.NewEncoder(hash)
	for rows.Next() {
		if err := rows.Scan(scan...); err != nil {
			return out, err
		}
		// Keep BLOBs distinguishable from the same base64 string in TEXT.
		for i, value := range values {
			if b, ok := value.([]byte); ok {
				values[i] = struct{ Blob []byte }{b}
			}
		}
		if err := encode.Encode(values); err != nil {
			return out, err
		}
		out.Rows++
	}
	out.Digest = ports.SHA256(hex.EncodeToString(hash.Sum(nil)))
	return out, rows.Err()
}

type migrationSQLiteRole func(context.Context, *sql.Tx, *record.MigrationLedger) error

var migrationSQLiteRoles = map[string]migrationSQLiteRole{
	"tasks": inspectMigrationTasks, "workflows": inspectMigrationParents,
	"requests": inspectMigrationRequests, "node": inspectMigrationNode,
	"controller": inspectMigrationController, "projects": inspectMigrationProjects,
}

func migrationBlockers(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger, kind, query string) error {
	rows, err := readRows(ctx, tx, func(r scanner) (record.MigrationBlocker, error) {
		b := record.MigrationBlocker{Kind: kind}
		err := r.Scan(&b.ID)
		return b, err
	}, query)
	out.Blockers = append(out.Blockers, rows...)
	return err
}

func migrationTableExists(ctx context.Context, tx *sql.Tx, table string) (exists bool, err error) {
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)", table).Scan(&exists)
	return
}

func inspectMigrationTasks(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger) error {
	if out.Schema != ports.LocalSchemaVersion && out.Schema != standaloneUpgradeSchema {
		return record.Error(ports.ErrLocalSchemaMismatch)
	}
	exists, err := migrationTableExists(ctx, tx, "embedded_execution")
	if err != nil {
		return err
	}
	if exists {
		if err := tx.QueryRowContext(ctx, "SELECT instance FROM embedded_execution").Scan(&out.Binding.Instance); err != nil {
			return err
		}
	}
	out.Tasks, err = readRows(ctx, tx, func(r scanner) (record.MigrationTask, error) {
		var t record.MigrationTask
		var doc, root string
		var key ports.RepoKey
		err := r.Scan(&t.ID, &t.Base, &t.Spec, &t.Run, &t.Origin, &doc, &root, &key)
		if err != nil {
			return t, err
		}
		raw, err := contract.CanonicalJSON([]byte(doc))
		if err != nil || !contract.ValidID(string(t.ID), "task") ||
			(contract.SHA256([]byte(doc)) != t.Spec && contract.SHA256(raw) != t.Spec) ||
			t.Run != "" && !contract.ValidID(string(t.Run), "run") {
			return t, record.Error(ports.ErrStateCorrupt)
		}
		t.Kind = ports.StandaloneTask
		if t.Origin == "child_task" || t.Origin == "cluster_workflow" {
			t.Kind = ports.ChildTask
		}
		t.Mirror = t.Origin == "cluster" || t.Origin == "cluster_host_git" || t.Origin == "cluster_workflow"
		t.Repo = record.MigrationRepository(root, key)
		return t, nil
	}, `SELECT id,base_commit,spec_sha256,coalesce(active_run_id,''),origin_kind,spec_json,repo_root,repo_key FROM tasks ORDER BY id`)
	if err != nil {
		return err
	}
	for _, item := range []struct{ kind, query string }{
		{"run", `SELECT id FROM runs WHERE phase<>'settled' OR settled_at IS NULL OR child_pid IS NOT NULL ORDER BY id`},
		{"dangling_run", `SELECT t.id FROM tasks t LEFT JOIN runs r ON r.id=t.active_run_id AND r.task_id=t.id
			WHERE t.active_run_id IS NOT NULL AND r.id IS NULL ORDER BY t.id`},
		{"review", `SELECT CAST(id AS TEXT) FROM review_groups WHERE state='running' ORDER BY id`},
		{"queued_followup", `SELECT t.id FROM tasks t WHERE t.status='queued' AND t.active_run_id IS NULL
			AND EXISTS (SELECT 1 FROM events e WHERE e.task_id=t.id AND e.kind='followup_queued') ORDER BY t.id`},
		{"worktree_effect", `SELECT id FROM tasks WHERE worktree_state IN ('archiving','restoring') ORDER BY id`},
	} {
		if err := migrationBlockers(ctx, tx, out, item.kind, item.query); err != nil {
			return err
		}
	}
	if err := inspectMigrationDispatches(ctx, tx, out); err != nil {
		return err
	}
	migrated, err := migrationTableExists(ctx, tx, "migrated_execution_tasks")
	if err != nil {
		return err
	}
	for i := range out.Tasks {
		t := &out.Tasks[i]
		if migrated {
			var witness *ports.PrincipalID
			if err := tx.QueryRowContext(ctx, `SELECT (SELECT m.owner FROM migrated_execution_tasks m JOIN tasks t ON `+migratedExecutionMatch+` WHERE t.id=?)`, t.ID).Scan(&witness); err != nil {
				return err
			}
			if witness != nil {
				t.Migrated, t.Owner = true, *witness
			}
		}
		if t.Kind == ports.ChildTask {
			if err := inspectMigrationChild(ctx, tx, t); err != nil {
				return err
			}
		}
		code, err := blockers(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		var removing bool
		if err := tx.QueryRowContext(ctx, "SELECT "+pendingWorktreeRemoval, t.ID).Scan(&removing); err != nil {
			return err
		}
		if code == "" && removing {
			code = ports.ErrCleanupBlocked
		}
		if code != "" {
			out.Blockers = append(out.Blockers, record.MigrationBlocker{Kind: string(code), ID: string(t.ID)})
		}
	}
	return readSQLiteMigrationRuns(ctx, tx, out, "SELECT id,task_id FROM runs ORDER BY id")
}

func inspectMigrationChild(ctx context.Context, tx *sql.Tx, t *record.MigrationTask) error {
	// The newest receipt identifies the generation represented by the task row.
	// Every receipt for that generation participates in the uniqueness check.
	var raw, replacement *string
	if err := tx.QueryRowContext(ctx, `SELECT
		(SELECT detail_json FROM events WHERE task_id=?1 AND kind='dependency_manifest' ORDER BY id DESC LIMIT 1),
		(SELECT detail_json FROM events WHERE task_id=?1 AND kind='task_generation' ORDER BY id DESC LIMIT 1)`,
		t.ID).Scan(&raw, &replacement); err != nil || raw == nil {
		return err
	}
	var w contract.DependencyAdmission
	doc, err := (contract.Codec{}).StrictObject([]byte(*raw), ports.ErrInvalidEvidence)
	if err != nil || json.Unmarshal(doc, &w) != nil {
		return contract.Error(ports.ErrInvalidEvidence, &t.ID)
	}
	if _, ok := w.VerifiedManifest(w.Child == record.Final); !ok ||
		w.Version != 1 || (w.Producer != "parent_admission" && w.Producer != "parent_readmission") ||
		w.Task != t.ID || !contract.ValidID(string(w.Parent), "task") || w.Child == "" || record.StableTaskID(w.Parent, w.Child) != t.ID ||
		w.Generation == nil || *w.Generation < 0 || w.SpecSHA != t.Spec || w.Base != t.Base ||
		!contract.ValidOID(w.Base) || record.MigrationRepository(w.Root, w.Repo) != t.Repo {
		return contract.Error(ports.ErrInvalidEvidence, &t.ID)
	}
	var receipts, attached int
	if err := tx.QueryRowContext(ctx, `SELECT count(*),count(run_id) FROM events WHERE task_id=? AND kind='dependency_manifest'
		AND `+childManifestGenerationMatch, t.ID, *w.Generation).Scan(&receipts, &attached); err != nil {
		return err
	}
	if receipts != 1 || attached != 0 {
		return contract.Error(ports.ErrInvalidEvidence, &t.ID)
	}
	// ReplaceChildGeneration writes a separate checkpoint in the same
	// transaction. Initial admissions and legacy ledgers may have none.
	if replacement != nil {
		var change struct {
			Generation *ports.Generation `json:"generation"`
			Digest     ports.SHA256      `json:"input_digest"`
			Parent     ports.TaskID      `json:"parent_task_id"`
			Worktree   string            `json:"worktree"`
		}
		if json.Unmarshal([]byte(*replacement), &change) != nil || !record.Equal(change.Generation, w.Generation) ||
			change.Digest != w.Digest || change.Parent != w.Parent || change.Worktree != w.Worktree {
			return contract.Error(ports.ErrBindingChanged, &t.ID)
		}
	}
	// Older runs may lack a generation. A recorded generation for the active
	// run must agree with the manifest, even if the worktree and run ID match.
	var bindingMatches bool
	var branch string
	if err := tx.QueryRowContext(ctx, `SELECT branch, worktree_path IS ? AND NOT EXISTS (
		SELECT 1 FROM events e WHERE e.task_id=tasks.id AND e.run_id=tasks.active_run_id AND e.kind='run_prepared'
		AND json_type(e.detail_json,'$.generation') IS NOT NULL
		AND (json_type(e.detail_json,'$.generation')<>'integer' OR json_extract(e.detail_json,'$.generation')<>?)
	) FROM tasks WHERE id=?`, w.Worktree, *w.Generation, t.ID).Scan(&branch, &bindingMatches); err != nil {
		return err
	}
	if !bindingMatches || !childCheckoutMatches(w.Parent, w.Child, *w.Generation, w.Worktree, branch) {
		return contract.Error(ports.ErrBindingChanged, &t.ID)
	}
	t.Parent, t.Member, t.Generation, t.Manifest = w.Parent, w.Child, w.Generation, w.Digest
	if w.Child == record.Final {
		t.Kind = ports.FinalTask
	}
	return nil
}

func readSQLiteMigrationRuns(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger, query string) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var run ports.RunID
		var task ports.TaskID
		if err := rows.Scan(&run, &task); err != nil {
			return err
		}
		if err := out.BindRun(run, task); err != nil {
			return err
		}
	}
	return rows.Err()
}

func inspectMigrationParents(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger) error {
	if out.Schema != ports.ParentSchemaVersion && out.Schema != 2 {
		return record.Error(ports.ErrUnsupportedVersion)
	}
	parents := &Parents{codec: contract.Codec{}}
	rows, err := readRows(ctx, tx, parents.scanParent, "SELECT "+parentFields+" FROM workflows ORDER BY id")
	if err != nil {
		return err
	}
	for _, p := range rows {
		if err := out.AddParent(p); err != nil {
			return err
		}
		if !p.Mirror && !migrationIdleState(p.Status, p.Stop) {
			out.Blockers = append(out.Blockers, record.MigrationBlocker{Kind: "workflow", ID: string(p.Task.ID)})
		}
	}
	return nil
}

func migrationIdleState(state ports.TaskState, stop bool) bool {
	return state == "stopped" || !stop && (state == "completed" || state == "blocked" || state == "waiting_input")
}

func inspectMigrationRequests(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger) error {
	if out.Schema != 0 {
		return record.Error(ports.ErrLocalSchemaMismatch)
	}
	return migrationBlockers(ctx, tx, out, "request", "SELECT coalesce(task_id,'unbound') FROM requests WHERE state<>'complete' ORDER BY principal,key_hash")
}

func inspectMigrationProjects(ctx context.Context, tx *sql.Tx, _ *record.MigrationLedger) error {
	var n int
	return tx.QueryRowContext(ctx, "SELECT count(*) FROM collab_projects").Scan(&n)
}

func inspectMigrationNode(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger) error {
	if out.Schema != ports.NodeJournalVersion {
		return record.Error(ports.ErrLocalSchemaMismatch)
	}
	binding, err := nodeBinding(ctx, tx)
	if err != nil || binding.Instance == "" {
		return record.Error(ports.ErrStateCorrupt)
	}
	out.Binding = binding
	return migrationBlockers(ctx, tx, out, "node_command", "SELECT id FROM commands WHERE state<>'recorded' ORDER BY id")
}

func inspectMigrationController(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger) error {
	if out.Schema != 1 && out.Schema != controllerVersion {
		return record.Error(ports.ErrClusterSchemaMismatch)
	}
	if err := tx.QueryRowContext(ctx, "SELECT cluster FROM controller_meta WHERE singleton=1").Scan(&out.Binding.Cluster); err != nil {
		return err
	}
	s := &Controller{Cluster: out.Binding.Cluster, Codec: contract.Codec{}}
	var err error
	out.Nodes, err = readRows(ctx, tx, func(r scanner) (binding ports.NodeBinding, err error) {
		binding.Cluster = out.Binding.Cluster
		err = r.Scan(&binding.Node, &binding.Instance)
		return
	}, "SELECT id,instance FROM nodes WHERE instance IS NOT NULL ORDER BY id")
	if err != nil {
		return err
	}
	tasks, err := readRows(ctx, tx, s.scanTask, "SELECT "+controllerTaskColumns+" FROM tasks ORDER BY id")
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if _, err := s.inputs(controllerTx{Tx: tx, ctx: ctx}, t.Task.ID); err != nil {
			return fmt.Errorf("task input prefix %s: %w", t.Task.ID, err)
		}
		item := record.MigrationTask{ID: t.Task.ID, Local: t.Placement.LocalTaskID, Node: t.Placement.Node,
			Owner: t.Task.Owner, Kind: t.Task.Kind, Spec: t.Spec.Digest, Base: t.Spec.Base,
			Repo: record.MigrationRepository(t.Spec.Repo.Root, t.Spec.Repo.Key), Migrated: t.MigratedHistory}
		if t.Snapshot != nil {
			var observation record.ClusterObservation
			if err := json.Unmarshal(t.Snapshot.Document, &observation); err != nil {
				return record.Error(ports.ErrStateCorrupt)
			}
			if observation.Execution.Run != nil {
				item.Run = *observation.Execution.Run
			}
		}
		out.Tasks = append(out.Tasks, item)
		if t.Lease != nil || t.Placement.Reserved || t.PublishRun != nil || !migrationIdleState(t.Status, t.Desired == "stop") {
			out.Blockers = append(out.Blockers, record.MigrationBlocker{Kind: "controller_task", ID: string(t.Task.ID)})
		}
	}
	if err := migrationBlockers(ctx, tx, out, "command", "SELECT id FROM commands WHERE state IN ('pending','dispatch_unknown','executing') ORDER BY id"); err != nil {
		return err
	}
	if err := inspectSQLiteMigrationLinks(ctx, tx, out); err != nil {
		return err
	}
	if err := readSQLiteMigrationRuns(ctx, tx, out, `SELECT json_extract(body,'$.Result.data.run_id'),task FROM commands
		WHERE state='acknowledged' AND json_type(body,'$.Result.data.run_id')='text'`); err != nil {
		return err
	}
	legacyRuns, err := migrationTableExists(ctx, tx, "legacy_run_bindings")
	if err != nil {
		return err
	}
	if legacyRuns {
		if err := readSQLiteMigrationRuns(ctx, tx, out, "SELECT run,task FROM legacy_run_bindings"); err != nil {
			return err
		}
	}
	if out.Schema == 1 {
		return nil
	}
	parents, err := readRows(ctx, tx, s.scanParent, parentSelect+" ORDER BY id")
	if err != nil {
		return fmt.Errorf("workflows: %w", err)
	}
	for _, p := range parents {
		if err := out.AddParent(p.Parent); err != nil {
			return err
		}
		if p.lease != nil || !migrationIdleState(p.Status, p.Stop) {
			out.Blockers = append(out.Blockers, record.MigrationBlocker{Kind: "controller_workflow", ID: string(p.Task.ID)})
		}
	}
	return migrationBlockers(ctx, tx, out, "workflow_command", "SELECT id FROM workflow_commands WHERE state IN ('pending','executing','unknown') ORDER BY id")
}

func inspectSQLiteMigrationLinks(ctx context.Context, tx *sql.Tx, out *record.MigrationLedger) error {
	sourcesExist, err := migrationTableExists(ctx, tx, "legacy_link_sources")
	if err != nil {
		return err
	}
	entriesExist, err := migrationTableExists(ctx, tx, "legacy_task_links")
	if err != nil {
		return err
	}
	if sourcesExist != entriesExist {
		return record.Error(ports.ErrStateCorrupt)
	}
	if !sourcesExist {
		return nil
	}
	sources, err := tx.QueryContext(ctx, "SELECT source FROM legacy_link_sources")
	if err != nil {
		return err
	}
	defer sources.Close()
	var entries *sql.Rows
	defer func() {
		if entries != nil {
			entries.Close()
		}
	}()
	out.Links, err = record.ReadMigrationLinks(sources, func() (record.MigrationRows, error) {
		entries, err = tx.QueryContext(ctx, "SELECT source,old_id,task_id FROM legacy_task_links")
		return entries, err
	})
	return err
}
