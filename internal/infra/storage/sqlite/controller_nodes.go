package sqlite

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type controllerNode struct {
	ports.NodeObservation
	repos map[ports.RepoAlias]ports.Repository
}

func (s *Controller) node(tx controllerTx, id ports.NodeID) (controllerNode, error) {
	var n controllerNode
	cfg, ok := s.nodes[id]
	if !ok {
		return n, record.Error(ports.ErrNodeUnavailable)
	}
	var repos, raw []byte
	var receipt sql.NullInt64
	n.Binding = ports.NodeBinding{Cluster: s.Cluster, Node: id}
	n.Capacity, n.Repositories = cfg.Capacity, cfg.Repositories
	n.State = ports.ObservationUnknown
	err := tx.QueryRowContext(tx.ctx, `SELECT coalesce(instance,''),repositories,observation,receipt,
 (SELECT count(*) FROM tasks WHERE node=? AND reserved)+(SELECT count(*) FROM workflow_slots WHERE node_id=nodes.id) FROM nodes WHERE id=?`, id, id).Scan(&n.Binding.Instance, &repos, &raw, &receipt, &n.Reservations)
	if err != nil {
		return n, err
	}
	if n.Binding.Instance == "" {
		return n, nil
	}
	if json.Unmarshal(repos, &n.repos) != nil || n.repos == nil {
		return n, record.Error(ports.ErrStateCorrupt)
	}
	if id == s.embedded {
		n.Repositories = slices.Sorted(maps.Keys(n.repos))
	}
	if len(n.repos) != len(n.Repositories) {
		return n, record.Error(ports.ErrStateCorrupt)
	}
	if !receipt.Valid {
		if raw != nil {
			var prior struct {
				Sample *time.Time `json:"ato_observed_at"`
			}
			if json.Unmarshal(raw, &prior) != nil || prior.Sample == nil {
				return n, record.Error(ports.ErrStateCorrupt)
			}
			n.ObservedAt = prior.Sample
		}
		return n, nil
	}
	at := time.Unix(0, receipt.Int64).UTC()
	n.Heartbeat, n.ObservedAt = &at, &at
	n.Current = at.After(controllerTime().Add(-90 * time.Second))
	if n.Current {
		n.State = ports.ObservationWitnessed
	}
	return n, record.ApplyNodeCapabilities(&n.NodeObservation, raw)
}

func (s *Controller) BindNodeHeartbeat(ctx context.Context, o ports.NodeObservation, repos []ports.Repository, token ports.SHA256) error {
	if token == "" {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	return s.heartbeat(ctx, o, repos, token)
}

func (s *Controller) RecordNodeHeartbeat(ctx context.Context, o ports.NodeObservation) error {
	return s.heartbeat(ctx, o, nil, "")
}

func (s *Controller) heartbeat(ctx context.Context, o ports.NodeObservation, repos []ports.Repository, token ports.SHA256) error {
	b := o.Binding
	if b.Cluster != s.Cluster || b.Node == "" || b.Instance == "" {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
		n, err := s.node(tx, b.Node)
		if err != nil {
			return err
		}
		allowed, actual := slices.Clone(n.Repositories), slices.Clone(o.Repositories)
		slices.Sort(allowed)
		slices.Sort(actual)
		if !slices.Equal(allowed, actual) || n.Binding.Instance != "" && n.Binding != b {
			return record.Error(ports.ErrBindingChanged)
		}
		if token != "" {
			if subtle.ConstantTimeCompare([]byte(token), []byte(s.nodes[b.Node].TokenSHA)) != 1 {
				return record.Error(ports.ErrForbidden)
			}
			fields := map[ports.RepoAlias]ports.Repository{}
			for _, repo := range repos {
				if repo.Alias == "" || repo.Root == "" || repo.Key == "" || fields[repo.Alias].Key != "" {
					return record.Error(ports.ErrInvalidRepo)
				}
				fields[repo.Alias] = ports.Repository{Root: repo.Root, Key: repo.Key, Alias: repo.Alias}
			}
			if len(fields) != len(allowed) {
				return record.Error(ports.ErrBindingChanged)
			}
			for _, alias := range allowed {
				if fields[alias].Key == "" {
					return record.Error(ports.ErrBindingChanged)
				}
			}
			if n.repos != nil && !maps.Equal(n.repos, fields) {
				return record.Error(ports.ErrBindingChanged)
			}
			n.repos = fields
		} else if n.Binding.Instance == "" || n.Heartbeat == nil && n.ObservedAt != nil {
			return record.Error(ports.ErrBindingChanged)
		}
		doc, err := record.HeartbeatDocument(o)
		if err != nil {
			return err
		}
		now := controllerTime()
		if o.ObservedAt.Before(now.Add(-90*time.Second)) || o.ObservedAt.After(now.Add(90*time.Second)) || n.ObservedAt != nil && !o.ObservedAt.After(*n.ObservedAt) {
			if n.Binding.Instance == "" {
				// A valid bind survives sample rejection. Only a current observation
				// can install the receipt used by inventory and admission.
				fields, err := json.Marshal(n.repos)
				if err != nil {
					return err
				}
				return tx.exec("UPDATE nodes SET instance=?,repositories=? WHERE id=?", b.Instance, fields, b.Node)
			}
			return nil
		}
		fields, err := json.Marshal(n.repos)
		if err != nil {
			return err
		}
		object, err := record.Decode[record.Object](doc)
		if err != nil {
			return err
		}
		if err = object.Set("ato_observed_at", o.ObservedAt); err != nil {
			return err
		}
		raw, err := json.Marshal(object)
		if err != nil {
			return err
		}
		if err = tx.boardSamples(o, now); err != nil {
			return err
		}
		return tx.exec("UPDATE nodes SET instance=?,repositories=?,observation=?,receipt=? WHERE id=?", b.Instance, fields, raw, now.UnixNano(), b.Node)
	})
}

func (s *Controller) NodeInventory(ctx context.Context) (out []ports.NodeObservation, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		for _, id := range sortedNodeIDs(s.nodes) {
			n, e := s.node(tx, id)
			if e != nil {
				return e
			}
			out = append(out, n.NodeObservation)
		}
		return nil
	})
	return
}
func sortedNodeIDs(nodes map[ports.NodeID]record.ClusterNodeConfig) []ports.NodeID {
	ids := make([]ports.NodeID, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
func (s *Controller) CheckNodeProtocol(ctx context.Context, b ports.NodeBinding) error {
	return s.transaction(ctx, false, func(tx controllerTx) error {
		n, err := s.node(tx, b.Node)
		if err != nil {
			return err
		}
		if b.Instance == "" || n.Binding != b {
			return record.Error(ports.ErrNodeIdentityMismatch)
		}
		if n.Error != nil {
			return record.Error(*n.Error)
		}
		return nil
	})
}
func (s *Controller) capacity(tx controllerTx, b ports.NodeBinding) (controllerNode, error) {
	n, err := s.node(tx, b.Node)
	if err != nil {
		return n, err
	}
	if !n.Current || !n.Ready {
		return n, record.Error(ports.ErrNodeUnavailable)
	}
	if n.Binding != b {
		return n, record.Error(ports.ErrBindingChanged)
	}
	if n.Reservations >= n.Capacity {
		return n, record.Error(ports.ErrNodeCapacity)
	}
	return n, nil
}
