package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

const managedNodeGrant = `COALESCE(
	(policy->'principals'->$1::text->'managed_repository_nodes'->>$2::text)='true'
	AND (policy->'principals'->$1::text->'scopes') ? 'maintain', false)`

func (s *Store) ProvisionRepository(ctx context.Context, intent ports.RequestIntent, node ports.NodeBinding, q ports.ManagedRepository, provision func(context.Context) (ports.Repository, error)) (out ports.RepositoryRegistration, err error) {
	remote, err := contract.ManagedRemote(q.Remote)
	if err != nil || remote != q.Remote || q.Owner != intent.Caller.Principal || q.Alias != contract.ManagedRepoAlias(intent.Caller.Principal, remote) ||
		intent.Operation != ports.OpRepositoryProvision || intent.Caller.Authority != ports.ClusterAuthority ||
		node.Cluster != s.Cluster || node.Instance == "" || provision == nil {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if e := s.requestLock(ctx, tx, intent); e != nil {
			return e
		}
		var granted bool
		if e := tx.QueryRow(ctx, "SELECT "+managedNodeGrant+" FROM ato_cluster.meta WHERE singleton", intent.Caller.Principal, node.Node).Scan(&granted); e != nil {
			return e
		}
		if !granted {
			return record.Error(ports.ErrForbidden)
		}
		prior, e := s.request(ctx, tx, intent)
		if e != nil {
			return e
		}
		if prior != nil {
			if e = json.Unmarshal(prior, &out); e != nil || out.Node != node || out.Alias != q.Alias {
				return record.Error(ports.ErrBindingChanged)
			}
			return nil
		}
		if e = requireAdmission(ctx, tx); e != nil {
			return e
		}
		// Do not hold the node row lock while the node clones. Heartbeats and
		// existing tasks can proceed. The binding is checked again on commit.
		repo, e := provision(ctx)
		if e != nil {
			return e
		}
		if repo.Alias != q.Alias || !filepath.IsAbs(repo.Root) || filepath.Clean(repo.Root) != repo.Root ||
			filepath.Base(repo.Root) != string(q.Alias) || string(repo.Key) != filepath.Join(repo.Root, ".git") {
			return record.Error(ports.ErrBindingChanged)
		}
		var instance *ports.InstanceID
		var fields map[ports.RepoAlias]nodeRepository
		e = tx.QueryRow(ctx, `SELECT instance_id,binding FROM ato_cluster.nodes WHERE node_id=$1
			AND heartbeat>clock_timestamp()-interval '90 seconds' FOR UPDATE`, node.Node).Scan(&instance, &fields)
		if errors.Is(e, pgx.ErrNoRows) {
			return record.Error(ports.ErrNodeUnavailable)
		}
		if e != nil {
			return e
		}
		if instance == nil || *instance != node.Instance || fields == nil {
			return record.Error(ports.ErrBindingChanged)
		}
		binding := nodeRepository{Root: repo.Root, Key: repo.Key, Owner: intent.Caller.Principal, Remote: remote}
		if current, exists := fields[q.Alias]; exists && current != binding {
			return record.Error(ports.ErrBindingChanged)
		}
		for alias, other := range fields {
			if alias != q.Alias && (other.Root == repo.Root || other.Key == repo.Key) {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		fields[q.Alias] = binding
		if _, e = tx.Exec(ctx, "UPDATE ato_cluster.nodes SET binding=$1::jsonb WHERE node_id=$2", fields, node.Node); e != nil {
			return e
		}
		out = ports.RepositoryRegistration{Node: node, Alias: q.Alias}
		doc, e := record.JSON(out)
		if e != nil {
			return e
		}
		return s.saveRequest(ctx, tx, intent, doc)
	})
	return
}

func (s *Store) ManagedRepositoryGrants(ctx context.Context, owner ports.PrincipalID) (map[ports.NodeID]map[ports.RepoAlias]bool, error) {
	out := map[ports.NodeID]map[ports.RepoAlias]bool{}
	err := s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT n.node_id, repo.key FROM ato_cluster.nodes n
			CROSS JOIN ato_cluster.meta m
			CROSS JOIN LATERAL jsonb_each(n.binding) repo
			WHERE m.singleton AND repo.value->>'owner'=$1 AND `+
			`COALESCE((m.policy->'principals'->$1::text->'managed_repository_nodes'->>n.node_id)='true'
			AND (m.policy->'principals'->$1::text->'scopes') ? 'maintain', false)`, owner)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var node ports.NodeID
			var alias ports.RepoAlias
			if err := rows.Scan(&node, &alias); err != nil {
				return err
			}
			if out[node] == nil {
				out[node] = map[ports.RepoAlias]bool{}
			}
			out[node][alias] = true
		}
		return rows.Err()
	})
	return out, err
}
