// Package postgres contains the cluster authority repositories.
package postgres

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed base.sql
var baseDDL string

//go:embed parent.sql
var parentDDL string

//go:embed inputs.sql
var inputsDDL string

//go:embed runtime.sql
var runtimeDDL string

//go:embed decision_policy.sql
var decisionPolicyDDL string

//go:embed execution_board.sql
var executionBoardDDL string

type NodeConfig = record.ClusterNodeConfig

type Store struct {
	Pool         *pgxpool.Pool
	Cluster      ports.ClusterID
	PolicySHA    ports.SHA256
	NodeTokenSHA ports.SHA256
	Policy       ports.JSONDocument
	Nodes        map[ports.NodeID]NodeConfig
	Codec        ports.ContractCodec
	lifecycle    bool
	reloaded     atomic.Pointer[ports.SHA256]
}

func mapError(err error) error {
	if err == nil {
		return nil
	}
	var api *ports.APIError
	if errors.As(err, &api) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return record.Error(ports.ErrNotFound)
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "55P03", "40001", "40P01":
			return record.Error(ports.ErrBusy)
		case "42P01", "3F000":
			return record.Error(ports.ErrClusterSchemaMismatch)
		case "23505":
			return record.Error(ports.ErrRequestConflict)
		}
	}
	return record.Error(ports.ErrClusterUnavailable)
}

func (s *Store) tx(ctx context.Context, readOnly, check bool, fn func(pgx.Tx) error) error {
	if s.Pool == nil || s.Cluster == "" {
		return record.Error(ports.ErrClusterUnavailable)
	}
	opts := pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	if readOnly {
		opts.AccessMode = pgx.ReadOnly
		opts.IsoLevel = pgx.RepeatableRead
	}
	beginTx := s.Pool.BeginTx
	// Take the policy lock before a repeatable-read snapshot can be acquired.
	// This avoids reading an obsolete policy when a configuration writer was
	// already holding its exclusive advisory lock.
	if readOnly && check {
		conn, e := s.Pool.Acquire(ctx)
		if e != nil {
			return mapError(e)
		}
		lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, e = conn.Exec(lctx, "SELECT pg_advisory_lock_shared($1)", projectsql.PostgresClusterPolicyLock)
		cancel()
		if e != nil {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer closeCancel()
			_ = conn.Hijack().Close(closeCtx)
			return mapError(e)
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var unlocked bool
			e := conn.QueryRow(cleanup, "SELECT pg_advisory_unlock_shared($1)", projectsql.PostgresClusterPolicyLock).Scan(&unlocked)
			if e != nil || !unlocked {
				_ = conn.Hijack().Close(cleanup)
				return
			}
			conn.Release()
		}()
		beginTx = conn.BeginTx
	}
	tx, err := beginTx(ctx, opts)
	if err != nil {
		return mapError(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout='5s';
		SET LOCAL statement_timeout='15s';
		SET LOCAL idle_in_transaction_session_timeout='180s'`, pgx.QueryExecModeSimpleProtocol); err != nil {
		return mapError(err)
	}
	if check {
		if !readOnly {
			if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1)", projectsql.PostgresClusterPolicyLock); err != nil {
				return mapError(err)
			}
		}
		if _, err = s.checkMeta(ctx, tx, s.currentPolicySHA(), false); err != nil {
			return mapError(err)
		}
	}
	if err = fn(tx); err != nil {
		return mapError(err)
	}
	if !readOnly {
		if err := contract.CheckWritePolicy(ctx); err != nil {
			return err
		}
	}
	return mapError(tx.Commit(ctx))
}

func (s *Store) currentPolicySHA() ports.SHA256 {
	if sha := s.reloaded.Load(); sha != nil {
		return *sha
	}
	return s.PolicySHA
}

// ReloadPolicy serializes publication with dispatch, node writes, graph
// checkpoints and outbox intents, including those on other controllers.
// A process still serving a different digest fails closed until its reload.
func (s *Store) ReloadPolicy(ctx context.Context, next ports.JSONDocument) error {
	if err := record.ReloadablePolicy(s.Policy, next); err != nil {
		return err
	}
	raw, err := contract.CanonicalJSON(next)
	if err != nil {
		return err
	}
	from, to := s.currentPolicySHA(), record.Digest(raw)
	err = s.tx(ctx, false, false, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", projectsql.PostgresClusterPolicyLock); err != nil {
			return err
		}
		// A second listener can be processing the same SIGHUP.
		if _, err := s.checkMeta(ctx, tx, to, false); err == nil {
			return nil
		} else if !record.Is(err, ports.ErrBindingChanged) {
			return err
		}
		if _, err := s.checkMeta(ctx, tx, from, false); err != nil {
			return err
		}
		var changed bool
		if err := tx.QueryRow(ctx, "SELECT ato_cluster.reload_decision_policy($1,$2,$3)", from, string(raw), to).Scan(&changed); err != nil {
			return err
		}
		if !changed {
			return record.Error(ports.ErrBindingChanged)
		}
		return s.cancelRevokedParentClaims(ctx, tx, raw)
	})
	if err == nil {
		s.reloaded.Store(&to)
	}
	return err
}

func (s *Store) checkMeta(ctx context.Context, tx pgx.Tx, digest ports.SHA256, old bool) (int, error) {
	var schema int
	var cluster ports.ClusterID
	var policy ports.SHA256
	err := tx.QueryRow(ctx, "SELECT version,cluster_id,policy_sha256 FROM ato_cluster.meta WHERE singleton").Scan(&schema, &cluster, &policy)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, record.Error(ports.ErrClusterSchemaMismatch)
	}
	if err != nil {
		return 0, err
	}
	if cluster != s.Cluster || schema < 1 || schema > ports.PGSchemaVersion || (!old && schema != ports.PGSchemaVersion) {
		return 0, record.Error(ports.ErrClusterSchemaMismatch)
	}
	if digest != "" && digest != policy {
		return 0, record.Error(ports.ErrBindingChanged)
	}
	return schema, nil
}

func (s *Store) health() ports.HealthView {
	v := ports.PGSchemaVersion
	return ports.HealthView{Authority: ports.ClusterAuthority, Cluster: &s.Cluster, Schema: &v, Database: "ready", Status: "ready"}
}

func (s *Store) Health(ctx context.Context, _ ports.Caller) (out ports.HealthView, err error) {
	err = s.tx(ctx, true, true, func(pgx.Tx) error { return nil })
	if err == nil {
		out = s.health()
	}
	return
}

func execDDL(ctx context.Context, tx pgx.Tx, statements ...string) error {
	for _, sql := range statements {
		if _, err := tx.Exec(ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) validatePolicy() error {
	if s.Codec == nil || s.PolicySHA == "" || len(s.Nodes) == 0 {
		return record.Error(ports.ErrUsage)
	}
	b, err := s.Codec.CanonicalJSON(s.Policy)
	if err != nil {
		return err
	}
	if record.Digest(b) != s.PolicySHA {
		return record.Error(ports.ErrBindingChanged)
	}
	var doc struct {
		Nodes map[ports.NodeID]NodeConfig `json:"nodes"`
	}
	if err = json.Unmarshal(b, &doc); err != nil || len(doc.Nodes) != len(s.Nodes) {
		return record.Error(ports.ErrInvalidJSON)
	}
	for id, node := range s.Nodes {
		p, ok := doc.Nodes[id]
		if !ok || node.Capacity < 1 || node.Capacity != p.Capacity || node.TokenSHA != p.TokenSHA || !slices.Equal(node.Repositories, p.Repositories) {
			return record.Error(ports.ErrBindingChanged)
		}
	}
	return nil
}

func (s *Store) Initialize(ctx context.Context) (out ports.HealthView, err error) {
	if e := s.validatePolicy(); e != nil {
		return out, e
	}
	err = s.tx(ctx, false, false, func(tx pgx.Tx) error {
		for _, key := range []int64{projectsql.PostgresClusterSchemaLock, projectsql.PostgresClusterPolicyLock} {
			if _, e := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); e != nil {
				return e
			}
		}
		var exists bool
		if e := tx.QueryRow(ctx, "SELECT to_regclass('ato_cluster.meta') IS NOT NULL").Scan(&exists); e != nil {
			return e
		}
		if exists {
			_, e := s.checkMeta(ctx, tx, s.PolicySHA, false)
			return e
		}
		if e := execDDL(ctx, tx, baseDDL, inputsDDL, runtimeDDL, parentDDL, executionBoardDDL, decisionPolicyDDL, record.PostgresNotificationSQL(record.BoardNotificationDDL), budget.ClusterBudgetSQL(budget.SuccessorBudgetDDL)); e != nil {
			return e
		}
		if _, e := tx.Exec(ctx, "INSERT INTO ato_cluster.meta(version,cluster_id,policy_sha256,policy) VALUES($1,$2,$3,$4::jsonb)",
			ports.PGSchemaVersion, s.Cluster, s.PolicySHA, string(s.Policy)); e != nil {
			return e
		}
		for id, node := range s.Nodes {
			d, e := record.JSON(node.Repositories)
			if e != nil {
				return e
			}
			if _, e = tx.Exec(ctx, "INSERT INTO ato_cluster.nodes(node_id,capacity,repositories) VALUES($1,$2,$3::jsonb)", id, node.Capacity, d); e != nil {
				return e
			}
		}
		return nil
	})
	if err == nil {
		out = s.health()
	}
	return
}

func quiescent(ctx context.Context, tx pgx.Tx, allWorkflowIDs bool) error {
	var busy bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.tasks WHERE reserved OR lease_until>clock_timestamp()
		UNION ALL SELECT 1 FROM ato_cluster.commands WHERE state IN ('pending','dispatch_unknown')
		UNION ALL SELECT 1 FROM ato_cluster.workflows WHERE lease_until>clock_timestamp()
			OR (($1 OR id LIKE 'workflow-%') AND state->>'status' NOT IN ('completed','stopped'))
		UNION ALL SELECT 1 FROM ato_cluster.workflow_slots
		UNION ALL SELECT 1 FROM ato_cluster.workflow_commands WHERE state IN ('pending','executing','unknown'))`, allWorkflowIDs).Scan(&busy)
	if err == nil && busy {
		return record.Error(ports.ErrBusy)
	}
	return err
}

func (s *Store) Migrate(ctx context.Context, confirmed bool) (out ports.HealthView, err error) {
	if !confirmed || s.PolicySHA == "" {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.tx(ctx, false, false, func(tx pgx.Tx) error {
		for _, key := range []int64{projectsql.PostgresClusterSchemaLock, projectsql.PostgresClusterPolicyLock} {
			if _, e := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); e != nil {
				return e
			}
		}
		v, e := s.checkMeta(ctx, tx, s.PolicySHA, true)
		if e != nil {
			return e
		}
		return migrateSchema(ctx, tx, v)
	})
	if err == nil {
		out = s.health()
	}
	return
}

// The caller holds the exclusive policy lock throughout migration.
func migrateSchema(ctx context.Context, tx pgx.Tx, version int) error {
	if err := execDDL(ctx, tx, decisionPolicyDDL); err != nil {
		return err
	}
	if version == ports.PGSchemaVersion {
		// The workflow command index was added after the v8 schema shipped.
		var indexed bool
		err := tx.QueryRow(ctx, "SELECT to_regclass('ato_cluster.workflow_commands_workflow_seq') IS NOT NULL").Scan(&indexed)
		if err != nil || indexed {
			return err
		}
	}
	if version >= 5 {
		var draining bool
		if err := tx.QueryRow(ctx, "SELECT draining FROM ato_cluster.meta WHERE singleton").Scan(&draining); err != nil {
			return err
		}
		if !draining || quiescent(ctx, tx, false) != nil {
			return record.Error(ports.ErrBusy)
		}
	}
	if err := execDDL(ctx, tx, parentDDL); err != nil || version == ports.PGSchemaVersion {
		return err
	}
	if version < 5 {
		if err := quiescent(ctx, tx, false); err != nil {
			return err
		}
		if err := execDDL(ctx, tx, inputsDDL, runtimeDDL); err != nil {
			return err
		}
	}
	// Absent board_authority_phase rows leave the authority phase time unknown
	// until a later authority write records the phase and its binding.
	if err := execDDL(ctx, tx, executionBoardDDL, record.PostgresNotificationSQL(record.BoardNotificationDDL), budget.ClusterBudgetSQL(budget.SuccessorBudgetDDL)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "UPDATE ato_cluster.meta SET version=$1 WHERE singleton", ports.PGSchemaVersion)
	return err
}

func (s *Store) Configure(ctx context.Context, expected ports.SHA256, confirmed bool) (out ports.HealthView, err error) {
	if !confirmed || expected == "" {
		return out, record.Error(ports.ErrUsage)
	}
	if e := s.validatePolicy(); e != nil {
		return out, e
	}
	err = s.tx(ctx, false, false, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", projectsql.PostgresClusterPolicyLock); e != nil {
			return e
		}
		if _, e := s.checkMeta(ctx, tx, expected, false); e != nil {
			return e
		}
		if e := quiescent(ctx, tx, true); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, "SELECT node_id,repositories,binding IS NOT NULL FROM ato_cluster.nodes")
		if e != nil {
			return e
		}
		previous, e := pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct {
			ID     ports.NodeID
			Repos  []ports.RepoAlias
			Pinned bool
		}, error) {
			var r struct {
				ID     ports.NodeID
				Repos  []ports.RepoAlias
				Pinned bool
			}
			e := row.Scan(&r.ID, &r.Repos, &r.Pinned)
			return r, e
		})
		if e != nil {
			return e
		}
		for _, r := range previous {
			n, ok := s.Nodes[r.ID]
			if !ok || (r.Pinned && len(r.Repos) != len(n.Repositories)) {
				return record.Error(ports.ErrBindingChanged)
			}
			for _, alias := range r.Repos {
				if !slices.Contains(n.Repositories, alias) {
					return record.Error(ports.ErrBindingChanged)
				}
			}
		}
		for id, node := range s.Nodes {
			d, e := record.JSON(node.Repositories)
			if e != nil {
				return e
			}
			if _, e = tx.Exec(ctx, `INSERT INTO ato_cluster.nodes(node_id,capacity,repositories) VALUES($1,$2,$3::jsonb) ON CONFLICT(node_id)
				DO UPDATE SET capacity=excluded.capacity,repositories=excluded.repositories,heartbeat=NULL`, id, node.Capacity, d); e != nil {
				return e
			}
		}
		_, e = tx.Exec(ctx, "UPDATE ato_cluster.meta SET policy_sha256=$1,policy=$2::jsonb WHERE singleton", s.PolicySHA, string(s.Policy))
		return e
	})
	if err == nil {
		out = s.health()
	}
	return
}

func exactly(tag pgconn.CommandTag, err error, code ports.ErrorCode) error {
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return record.Error(code)
	}
	return nil
}

func changed(ctx context.Context, tx pgx.Tx, code ports.ErrorCode, query string, args ...any) error {
	tag, err := tx.Exec(ctx, query, args...)
	return exactly(tag, err, code)
}
