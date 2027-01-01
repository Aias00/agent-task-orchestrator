package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const migrationLinksDDL = `CREATE TABLE IF NOT EXISTS ato_cluster.legacy_link_sources(source text PRIMARY KEY);
CREATE TABLE IF NOT EXISTS ato_cluster.legacy_task_links(
	source text NOT NULL, old_id text NOT NULL, task_id text NOT NULL, PRIMARY KEY(source,old_id))`

// InspectControlMigration uses a read-only repeatable snapshot. No backend is
// bootstrapped, and policy, leases, sequences and acknowledgements stay put.
func InspectControlMigration(ctx context.Context, pool *pgxpool.Pool) (out record.MigrationLedger, err error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, mapError(err)
	}
	defer tx.Rollback(ctx)
	if err = tx.QueryRow(ctx, "SELECT version,cluster_id FROM ato_cluster.meta WHERE singleton").Scan(&out.Schema, &out.Binding.Cluster); err != nil {
		return out, mapError(err)
	}
	if out.Schema != ports.PGSchemaVersion || out.Binding.Cluster == "" {
		return out, record.Error(ports.ErrClusterSchemaMismatch)
	}
	bindings, err := tx.Query(ctx, "SELECT node_id,instance_id FROM ato_cluster.nodes WHERE instance_id IS NOT NULL ORDER BY node_id")
	if err != nil {
		return out, mapError(err)
	}
	out.Nodes, err = pgx.CollectRows(bindings, func(row pgx.CollectableRow) (binding ports.NodeBinding, err error) {
		binding.Cluster = out.Binding.Cluster
		err = row.Scan(&binding.Node, &binding.Instance)
		return
	})
	if err != nil {
		return out, mapError(err)
	}
	s := &Store{Cluster: out.Binding.Cluster, Codec: contract.Codec{}}
	tasks, err := tx.Query(ctx, taskSelect+" ORDER BY t.task_id")
	if err != nil {
		return out, mapError(err)
	}
	for tasks.Next() {
		t, err := s.scanTask(tasks)
		if err != nil {
			tasks.Close()
			return out, mapError(err)
		}
		item := record.MigrationTask{ID: t.Task.ID, Local: t.Placement.LocalTaskID, Node: t.Placement.Node,
			Owner: t.Task.Owner, Kind: t.Task.Kind, Spec: t.Spec.Digest, Base: t.Spec.Base,
			Repo: record.MigrationRepository(t.Spec.Repo.Root, t.Spec.Repo.Key), Migrated: t.MigratedHistory}
		if t.Snapshot != nil {
			var obs record.ClusterObservation
			if err := json.Unmarshal(t.Snapshot.Document, &obs); err != nil {
				tasks.Close()
				return out, record.Error(ports.ErrStateCorrupt)
			}
			if obs.Execution.Run != nil {
				item.Run = *obs.Execution.Run
			}
		}
		out.Tasks = append(out.Tasks, item)
	}
	if err := tasks.Err(); err != nil {
		return out, mapError(err)
	}
	for _, t := range out.Tasks {
		if _, err := s.lockedInputPrefix(ctx, tx, t.ID); err != nil {
			return out, mapError(err)
		}
	}
	if err := inspectMigrationWorkflows(ctx, tx, &out); err != nil {
		return out, mapError(err)
	}
	if err := inspectPostgresMigrationRuns(ctx, tx, &out); err != nil {
		return out, mapError(err)
	}
	for _, check := range []struct{ kind, query string }{
		{"controller_task", `SELECT task_id FROM ato_cluster.tasks WHERE reserved OR input_publish_run IS NOT NULL OR lease_until>now()
			OR status NOT IN ('completed','stopped','blocked','waiting_input','needs_input','failed') ORDER BY task_id`},
		{"command", `SELECT command_id FROM ato_cluster.commands WHERE state IN ('pending','dispatch_unknown','executing') ORDER BY command_id`},
		{"controller_workflow", `SELECT id FROM ato_cluster.workflows WHERE lease_until>now() OR state->>'status' NOT IN ('completed','stopped','blocked','waiting_input')
			OR (stop_requested AND state->>'status'<>'stopped') ORDER BY id`},
		{"workflow_command", `SELECT id FROM ato_cluster.workflow_commands WHERE state IN ('pending','executing','unknown') ORDER BY id`},
	} {
		rows, err := tx.Query(ctx, check.query)
		if err != nil {
			return out, mapError(err)
		}
		blockers, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (record.MigrationBlocker, error) {
			b := record.MigrationBlocker{Kind: check.kind}
			err := row.Scan(&b.ID)
			return b, err
		})
		if err != nil {
			return out, mapError(err)
		}
		out.Blockers = append(out.Blockers, blockers...)
	}
	if err := digestMigrationPostgres(ctx, tx, &out); err != nil {
		return out, mapError(err)
	}
	if err := inspectPostgresMigrationLinks(ctx, tx, &out); err != nil {
		return out, mapError(err)
	}
	return out, mapError(tx.Commit(ctx))
}

func inspectPostgresMigrationLinks(ctx context.Context, tx pgx.Tx, out *record.MigrationLedger) error {
	_, sourcesExist := out.Tables["ato_cluster.legacy_link_sources"]
	_, entriesExist := out.Tables["ato_cluster.legacy_task_links"]
	if sourcesExist != entriesExist {
		return record.Error(ports.ErrStateCorrupt)
	}
	if !sourcesExist {
		return nil
	}
	sources, err := tx.Query(ctx, "SELECT source FROM ato_cluster.legacy_link_sources")
	if err != nil {
		return err
	}
	defer sources.Close()
	var entries pgx.Rows
	defer func() {
		if entries != nil {
			entries.Close()
		}
	}()
	out.Links, err = record.ReadMigrationLinks(sources, func() (record.MigrationRows, error) {
		entries, err = tx.Query(ctx, "SELECT source,old_id,task_id FROM ato_cluster.legacy_task_links")
		return entries, err
	})
	return err
}

func inspectMigrationWorkflows(ctx context.Context, tx pgx.Tx, out *record.MigrationLedger) error {
	rows, err := tx.Query(ctx, `SELECT id,owner,spec::text,spec_digest,state::text,stop_requested,control_epoch,updated_at
		FROM ato_cluster.workflows ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id ports.TaskID
		var owner ports.PrincipalID
		var spec, state string
		var digest ports.SHA256
		var stop bool
		var epoch ports.Epoch
		var updated float64
		if err := rows.Scan(&id, &owner, &spec, &digest, &state, &stop, &epoch, &updated); err != nil {
			return err
		}
		p, err := record.DecodeParent(id, owner, spec, digest, state, stop, epoch, updated)
		if err != nil {
			return err
		}
		if p.Backend != "cluster" || p.Cluster != out.Binding.Cluster || p.Mirror {
			return record.Error(ports.ErrBindingChanged)
		}
		if err := p.Prepare(contract.Codec{}); err != nil {
			return err
		}
		if err := out.AddParent(p); err != nil {
			return err
		}
	}
	return rows.Err()
}

func inspectPostgresMigrationRuns(ctx context.Context, tx pgx.Tx, out *record.MigrationLedger) error {
	var nodeEvents, dagEvents bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('ato_cluster.lifecycle_node_event') IS NOT NULL,
		to_regclass('ato_cluster.lifecycle_dag') IS NOT NULL`).Scan(&nodeEvents, &dagEvents); err != nil {
		return err
	}
	query := `SELECT result->'data'->>'run_id',task_id FROM ato_cluster.commands
		WHERE state='acknowledged' AND jsonb_typeof(result->'data'->'run_id')='string'`
	if nodeEvents {
		query += ` UNION SELECT run,task FROM ato_cluster.lifecycle_node_event WHERE run IS NOT NULL`
	}
	if dagEvents {
		query += ` UNION SELECT run,task FROM ato_cluster.lifecycle_dag WHERE run IS NOT NULL`
	}
	rows, err := tx.Query(ctx, query)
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

func digestMigrationPostgres(ctx context.Context, tx pgx.Tx, out *record.MigrationLedger) error {
	// The tool changes neither the search path nor the session's durable
	// configuration. Render timestamptz and row values consistently.
	if _, err := tx.Exec(ctx, "SET LOCAL TIME ZONE 'UTC'"); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT n.nspname,c.relname,c.relkind::text FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname IN ('ato_cluster','ato_collaboration') AND c.relkind IN ('r','S')
		ORDER BY n.nspname,c.relname`)
	if err != nil {
		return err
	}
	type relation struct{ schema, name, kind string }
	tables, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (out relation, err error) {
		err = row.Scan(&out.schema, &out.name, &out.kind)
		return
	})
	if err != nil {
		return err
	}
	out.Tables = make(map[string]record.MigrationTable)
	for _, table := range tables {
		qualified := pgx.Identifier{table.schema, table.name}.Sanitize()
		query := "SELECT value FROM (SELECT pg_catalog.to_jsonb(t)::text AS value FROM " + qualified + ` AS t) d ORDER BY value COLLATE "C"`
		if table.kind == "S" {
			query = "SELECT last_value::text || ':' || is_called::text FROM " + qualified
		}
		rows, err := tx.Query(ctx, query)
		if err != nil {
			return err
		}
		sum := sha256.New()
		encode := json.NewEncoder(sum)
		n := 0
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				rows.Close()
				return err
			}
			if err := encode.Encode(value); err != nil {
				rows.Close()
				return err
			}
			n++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out.Tables[table.schema+"."+table.name] = record.MigrationTable{Rows: n, Digest: ports.SHA256(hex.EncodeToString(sum.Sum(nil)))}
	}
	out.Digest, err = record.MigrationDigest([]any{out.Schema, out.Binding, out.Tables})
	return err
}

// MigrationDatabase reports the database identity and whether its ATO schemas
// exist. The caller must provide a separately provisioned, offline database.
func MigrationDatabase(ctx context.Context, pool *pgxpool.Pool) (name string, initialized bool, err error) {
	err = pool.QueryRow(ctx, `SELECT current_database(), EXISTS(SELECT 1 FROM pg_catalog.pg_namespace
		WHERE nspname IN ('ato_cluster','ato_collaboration'))`).Scan(&name, &initialized)
	return name, initialized, mapError(err)
}

func DumpControlMigration(ctx context.Context, dsn, path string, collaboration bool) error {
	args := []string{"--no-password", "--format=custom", "--schema=ato_cluster", "--file", path}
	if collaboration {
		args = append(args, "--schema=ato_collaboration")
	}
	return migrationPGCommand(ctx, dsn, path, "pg_dump", args...)
}

func RestoreControlMigration(ctx context.Context, dsn, path string) error {
	return migrationPGCommand(ctx, dsn, path, "pg_restore", "--no-password", "--single-transaction", "--exit-on-error", path)
}

func migrationPGCommand(ctx context.Context, dsn, path, program string, args ...string) error {
	values, err := migrationPGEnvironment(dsn)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	args = append([]string{"--dbname", values["PGDATABASE"]}, args...)
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	// The database URL is supplied by the operator. Keep it out of arguments
	// and diagnostics, and avoid startup files and inherited connection defaults.
	cmd.Env = []string{"HOME=" + dir, "PGPASSFILE=/dev/null", "PGSERVICEFILE=/dev/null", "LC_ALL=C"}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		cmd.Env = append(cmd.Env, key+"="+values[key])
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s failed: %w", program, mapError(err))
	}
	return nil
}

func migrationPGEnvironment(dsn string) (map[string]string, error) {
	bad := record.Error(ports.ErrInvalidServerConfig)
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgresql" && u.Scheme != "postgres") || u.User == nil || u.Fragment != "" {
		return nil, bad
	}
	values := map[string]string{"host": u.Hostname(), "port": u.Port(), "user": u.User.Username(), "dbname": strings.TrimPrefix(u.Path, "/")}
	if secret, set := u.User.Password(); set {
		values["password"] = secret
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, bad
	}
	for key, v := range query {
		switch key {
		case "host", "port", "sslmode", "sslrootcert", "sslcert", "sslkey", "connect_timeout":
			if len(v) != 1 || values[key] != "" {
				return nil, bad
			}
			values[key] = v[0]
		default:
			return nil, bad
		}
	}
	if values["host"] == "" || values["port"] == "" || values["user"] == "" || !contract.ValidRequestKey(values["dbname"]) || values["sslmode"] == "" {
		return nil, bad
	}
	env := make(map[string]string, len(values))
	for key, v := range values {
		if strings.ContainsRune(v, 0) {
			return nil, bad
		}
		if key == "dbname" {
			key = "database"
		}
		env["PG"+strings.ToUpper(key)] = v
	}
	return env, nil
}

func WriteMigrationLinks(ctx context.Context, pool *pgxpool.Pool, links map[string]map[ports.TaskID]ports.TaskID) error {
	return mapError(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := execDDL(ctx, tx, migrationLinksDDL); err != nil {
			return err
		}
		for source, entries := range links {
			if _, err := tx.Exec(ctx, "INSERT INTO ato_cluster.legacy_link_sources VALUES($1) ON CONFLICT DO NOTHING", source); err != nil {
				return err
			}
			for old, current := range entries {
				result, err := tx.Exec(ctx, `INSERT INTO ato_cluster.legacy_task_links VALUES($1,$2,$3)
					ON CONFLICT(source,old_id) DO UPDATE SET task_id=EXCLUDED.task_id
					WHERE ato_cluster.legacy_task_links.task_id=EXCLUDED.task_id`, source, old, current)
				if err != nil {
					return err
				}
				if result.RowsAffected() != 1 {
					return record.Error(ports.ErrTaskIDCollision)
				}
			}
		}
		return nil
	}))
}

func (s *Store) ResolveMigrationLink(ctx context.Context, source string, id ports.TaskID) (task ports.TaskID, migrated bool, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('ato_cluster.legacy_link_sources') IS NOT NULL").Scan(&exists); err != nil || !exists {
			return err
		}
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.legacy_link_sources WHERE source=$1),
			COALESCE((SELECT task_id FROM ato_cluster.legacy_task_links WHERE source=$1 AND old_id=$2),'')`, source, id).Scan(&migrated, &task)
	})
	return
}

func MigrationHasCollaboration(ledger record.MigrationLedger) bool {
	for key := range ledger.Tables {
		if strings.HasPrefix(key, "ato_collaboration.") {
			return true
		}
	}
	return false
}
