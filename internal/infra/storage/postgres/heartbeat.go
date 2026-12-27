package postgres

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

type nodeRepository struct {
	Root   string            `json:"root"`
	Key    ports.RepoKey     `json:"key"`
	Owner  ports.PrincipalID `json:"owner,omitempty"`
	Remote string            `json:"remote,omitempty"`
}

// BindNodeHeartbeat pins a new node after the authenticated runtime supplies
// the configured controller token hash and its actual repository bindings.
func (s *Store) BindNodeHeartbeat(ctx context.Context, o ports.NodeObservation, repos []ports.Repository, controllerTokenSHA ports.SHA256) error {
	if o.Binding.Cluster != s.Cluster || o.Binding.Node == "" || o.Binding.Instance == "" || controllerTokenSHA == "" {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	fields := make(map[ports.RepoAlias]nodeRepository, len(repos))
	for _, repo := range repos {
		if repo.Alias == "" || repo.Root == "" || repo.Key == "" {
			return record.Error(ports.ErrInvalidRepo)
		}
		if _, dup := fields[repo.Alias]; dup {
			return record.Error(ports.ErrInvalidRepo)
		}
		fields[repo.Alias] = nodeRepository{Root: repo.Root, Key: repo.Key}
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		var prior *ports.InstanceID
		var binding json.RawMessage
		var allowed []ports.RepoAlias
		e := tx.QueryRow(ctx, "SELECT instance_id,binding,repositories FROM ato_cluster.nodes WHERE node_id=$1 FOR UPDATE", o.Binding.Node).
			Scan(&prior, &binding, &allowed)
		if e != nil {
			return e
		}
		var token string
		e = tx.QueryRow(ctx, `SELECT coalesce(policy->'nodes'->$1::text->>'token_sha256','') FROM ato_cluster.meta WHERE singleton`, o.Binding.Node).Scan(&token)
		if e != nil {
			return e
		}
		if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(controllerTokenSHA)) != 1 {
			return record.Error(ports.ErrForbidden)
		}
		if len(fields) != len(allowed) || !sameAliases(allowed, o.Repositories) || (prior != nil && *prior != o.Binding.Instance) {
			return record.Error(ports.ErrBindingChanged)
		}
		for _, alias := range allowed {
			if _, ok := fields[alias]; !ok {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		if len(binding) > 0 && string(binding) != "null" {
			var pinned map[ports.RepoAlias]nodeRepository
			if e = json.Unmarshal(binding, &pinned); e != nil {
				return record.Error(ports.ErrStateCorrupt)
			}
			for alias, repo := range pinned {
				current, configured := fields[alias]
				if repo.Owner == "" {
					if !configured || current != repo {
						return record.Error(ports.ErrBindingChanged)
					}
				} else {
					if configured {
						return record.Error(ports.ErrBindingChanged)
					}
					fields[alias] = repo
				}
			}
			if len(fields) != len(pinned) {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		doc, e := record.JSON(fields)
		if e != nil {
			return e
		}
		if e = changed(ctx, tx, ports.ErrBindingChanged, "UPDATE ato_cluster.nodes SET binding=$1::jsonb,instance_id=$2 WHERE node_id=$3",
			doc, o.Binding.Instance, o.Binding.Node); e != nil {
			return e
		}
		addManagedAliases(&o, fields)
		return s.saveHeartbeat(ctx, tx, o)
	})
}

func addManagedAliases(o *ports.NodeObservation, bindings map[ports.RepoAlias]nodeRepository) {
	var managed []ports.RepoAlias
	for alias, repo := range bindings {
		if repo.Owner != "" {
			managed = append(managed, alias)
		}
	}
	if len(managed) > 0 {
		o.Repositories = slices.Concat(o.Repositories, managed)
		slices.Sort(o.Repositories)
	}
}

func sameAliases(a, b []ports.RepoAlias) bool {
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

// Both callers lock the node before sampling the receipt clock.
const saveHeartbeatSQL = `WITH receipt AS (SELECT clock_timestamp() AS at)
	UPDATE ato_cluster.nodes SET heartbeat=receipt.at,capabilities=coalesce(capabilities,'{}'::jsonb) ||
	$1::jsonb || jsonb_build_object('ato_observed_at',$2::timestamptz) FROM receipt WHERE node_id=$3
	AND $2::timestamptz BETWEEN receipt.at-interval '90 seconds' AND receipt.at+interval '90 seconds'
	AND (capabilities->>'ato_observed_at' IS NULL OR (capabilities->>'ato_observed_at')::timestamptz<$2)
	RETURNING heartbeat`

func (s *Store) saveHeartbeat(ctx context.Context, tx pgx.Tx, o ports.NodeObservation) error {
	if o.ObservedAt == nil || o.ObservedAt.IsZero() {
		return record.Error(ports.ErrInvalidEvidence)
	}
	seen := map[ports.RepoAlias]bool{}
	for _, state := range o.RepositoryStates {
		if seen[state.Alias] || !slices.Contains(o.Repositories, state.Alias) ||
			state.HeadCommit != "" && !contract.ValidOID(state.HeadCommit) ||
			state.RemoteHeadCommit != "" && !contract.ValidOID(state.RemoteHeadCommit) ||
			state.Error != "" && state.Error != ports.ErrBaseCommitUnavailable && state.Error != ports.ErrInvalidRepo ||
			state.ObservedAt.IsZero() || state.ObservedAt.After(*o.ObservedAt) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		seen[state.Alias] = true
	}
	for _, w := range o.Capabilities.Witnesses {
		if !record.BoundCapability(w, o.Binding) || !slices.Contains(o.Repositories, w.Binding.Task.Repository.Alias) || w.At.After(*o.ObservedAt) {
			return record.Error(ports.ErrBindingChanged)
		}
	}
	object := map[string]any{"protocol": nodeProtocol, "ato_capability_witness_v1": record.PublicCapabilities(o.Capabilities, o.Binding),
		"ato_repository_states": o.RepositoryStates, "ato_runtime_ready": nil, "runtime": nil}
	if o.Runtime != nil {
		if o.Runtime.Binding == nil || *o.Runtime.Binding != o.Binding {
			return record.Error(ports.ErrBindingChanged)
		}
		object["ato_runtime_ready"] = o.Ready && o.Current
		r := o.Runtime.Declaration
		object["runtime"] = map[string]any{"role": r.Role, "version": r.Version, "schema_version": r.Schema, "handover_protocol": r.Handover,
			"execution_policy": r.Policy}
	}
	doc, e := record.JSON(object)
	if e != nil {
		return e
	}
	var receipt time.Time
	e = tx.QueryRow(ctx, saveHeartbeatSQL, doc, *o.ObservedAt, o.Binding.Node).Scan(&receipt)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil
	}
	if e != nil || len(o.Board) == 0 {
		return e
	}
	return saveBoardObservations(ctx, tx, o, receipt)
}
