package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// EmbeddedPeer pins an operator-approved endpoint, not a bearer credential.
// Only listed repositories are granted to the local CLI principal.
type EmbeddedPeer struct {
	record.ClusterNodeConfig
	URL      string            `json:"url"`
	TokenEnv string            `json:"token_env"`
	Grants   []ports.RepoAlias `json:"grants"`
}

func EmbeddedScopes() []ports.Scope {
	return []ports.Scope{ports.ScopeRead, ports.ScopeControl, ports.ScopeHuman, ports.ScopeMaintain}
}

// ControllerSession binds consumers to this open connection pool and policy.
// Reopening the original handle must never refresh previously issued grants.
func (s *Controller) Session() *Controller {
	handle := *s
	return &handle
}

func (s *Controller) ControllerSession() ports.ControllerAuthority {
	if s.embedded == "" {
		// An external controller handle is bound to a static policy.
		return s
	}
	return s.Session()
}

// Remote operations must release the single SQLite writer between
// validating the request and validating the node's completion.
func (*Controller) RevalidateRemoteFences() {}

// CheckSession rejects a withdrawn node before opening or completing
// any proxy request. Each individual transaction also checks the digest.
func (s *Controller) CheckSession(ctx context.Context) error {
	return s.transaction(ctx, false, func(controllerTx) error { return nil })
}

func (s *Controller) EmbeddedPolicyDigest() ports.SHA256 { return s.digest }

// EmbeddedInventory returns the frozen host inventory for projections and
// background delivery. A read cannot enroll a repository or refresh a site.
func (s *Controller) EmbeddedInventory(ctx context.Context) (b ports.NodeBinding, repos map[ports.RepoAlias]ports.Repository, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		n, err := s.node(tx, s.embedded)
		b, repos = n.Binding, n.repos
		return err
	})
	return
}

func (s *Controller) EmbeddedPeers() map[ports.NodeID]EmbeddedPeer {
	peers := maps.Clone(s.peers)
	for id, p := range peers {
		p.Repositories = slices.Clone(p.Repositories)
		p.Grants = slices.Clone(p.Grants)
		peers[id] = p
	}
	return peers
}

func (s *Controller) loadEnrollment(ctx context.Context, tx *sql.Tx) error {
	if s.embedded == "" {
		return nil
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='embedded_policy')").Scan(&exists); err != nil || !exists {
		return err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT policy FROM embedded_policy WHERE singleton=1").Scan(&raw); err != nil {
		return err
	}
	var policy struct {
		Nodes map[ports.NodeID]record.ClusterNodeConfig `json:"nodes"`
		Peers map[ports.NodeID]EmbeddedPeer             `json:"peers"`
	}
	if json.Unmarshal(raw, &policy) != nil || !reflect.DeepEqual(s.nodes[s.embedded], policy.Nodes[s.embedded]) {
		return record.Error(ports.ErrBindingChanged)
	}
	// Verify the stored document before deriving grants or transports.
	var digest ports.SHA256
	if err := tx.QueryRowContext(ctx, "SELECT policy_sha FROM controller_meta WHERE singleton=1").Scan(&digest); err != nil {
		return err
	}
	if record.Digest(raw) != digest {
		return record.Error(ports.ErrBindingChanged)
	}
	s.Policy, s.peers = raw, policy.Peers
	return s.validate()
}

// ConfigureEmbeddedPeers atomically replaces remote membership. The caller
// reopens after commit. Every older handle is fenced by controller_meta.
// A detached node retains its instance, repository pins and all history.
func (s *Controller) ConfigureEmbeddedPeers(ctx context.Context, expected ports.SHA256, peers map[ports.NodeID]EmbeddedPeer) error {
	if s.embedded == "" || expected == "" || s.digest != expected {
		return record.Error(ports.ErrBindingChanged)
	}
	nodes := map[ports.NodeID]record.ClusterNodeConfig{s.embedded: s.nodes[s.embedded]}
	grants := map[ports.NodeID][]ports.RepoAlias{}
	tokens := map[ports.SHA256]bool{s.nodes[s.embedded].TokenSHA: true}
	for id, p := range peers {
		if id == s.embedded || !contract.ValidAlias(string(id)) || p.Capacity < 1 || !contract.ValidSHA(p.TokenSHA) || tokens[p.TokenSHA] || p.URL == "" || p.TokenEnv == "" {
			return record.Error(ports.ErrInvalidServerConfig)
		}
		tokens[p.TokenSHA] = true
		seen := map[ports.RepoAlias]bool{}
		for _, repo := range p.Repositories {
			if !contract.ValidAlias(string(repo)) || seen[repo] {
				return record.Error(ports.ErrInvalidRepo)
			}
			seen[repo] = true
		}
		for _, repo := range p.Grants {
			if !seen[repo] {
				return record.Error(ports.ErrForbidden)
			}
		}
		nodes[id], grants[id] = p.ClusterNodeConfig, p.Grants
	}
	// Returning to an earlier membership must not re-enable an old
	// scheduler, authenticated proxy session or cached principal grant.
	raw, err := json.Marshal(map[string]any{"supersedes": expected, "nodes": nodes, "peers": peers, "principals": map[string]any{
		"@local": map[string]any{"grants": grants, "scopes": EmbeddedScopes()},
	}})
	if err != nil {
		return err
	}
	lease, err := s.lockExecutionGrants(ctx, true)
	if err != nil {
		return err
	}
	defer lease.Release()
	return s.transaction(ctx, true, func(tx controllerTx) error {
		if reflect.DeepEqual(peers, s.peers) || len(peers) == 0 && len(s.peers) == 0 {
			return nil
		}
		for id, prior := range s.peers {
			next, keep := peers[id]
			if keep && reflect.DeepEqual(prior, next) {
				continue
			}
			var busy bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t WHERE node=? AND
            (`+taskActive+` OR lease_ns>?))
            OR EXISTS(SELECT 1 FROM workflow_slots WHERE node_id=?)
            OR EXISTS(SELECT 1 FROM workflows w,json_each(w.spec,'$.bindings') binding
                WHERE binding.key=? AND (`+parentActive+` OR w.lease_until>?))`, id, controllerTime().UnixNano(), id, id, controllerTime().UnixNano()).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return record.Error(ports.ErrBusy)
			}
			if err := tx.exec("UPDATE nodes SET receipt=NULL WHERE id=?", id); err != nil {
				return err
			}
		}
		for id, p := range peers {
			if err := tx.exec("INSERT INTO nodes(id) VALUES(?) ON CONFLICT(id) DO NOTHING", id); err != nil {
				return err
			}
			var repos []byte
			if err := tx.QueryRowContext(ctx, "SELECT repositories FROM nodes WHERE id=?", id).Scan(&repos); err != nil {
				return err
			}
			if repos != nil {
				var pinned map[ports.RepoAlias]ports.Repository
				if json.Unmarshal(repos, &pinned) != nil || len(pinned) != len(p.Repositories) {
					return record.Error(ports.ErrBindingChanged)
				}
				for _, alias := range p.Repositories {
					if pinned[alias].Key == "" {
						return record.Error(ports.ErrBindingChanged)
					}
				}
			}
		}
		if err := tx.exec("CREATE TABLE IF NOT EXISTS embedded_policy(singleton INTEGER PRIMARY KEY CHECK(singleton=1),policy BLOB NOT NULL)"); err != nil {
			return err
		}
		if err := tx.exec("INSERT INTO embedded_policy VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET policy=excluded.policy", raw); err != nil {
			return err
		}
		// Every current lease belongs to a session which this commit fences.
		// Its normal deferred release can no longer pass the digest check.
		// Hand the rows back atomically, retaining the dispatch journal,
		// reservations, epochs and DAG checkpoints for the next claim.
		if err := tx.exec("UPDATE tasks SET owner=NULL,lease_ns=NULL WHERE lease_ns IS NOT NULL"); err != nil {
			return err
		}
		if err := tx.exec("UPDATE workflows SET lease_until=NULL WHERE lease_until IS NOT NULL"); err != nil {
			return err
		}
		return tx.exec("UPDATE controller_meta SET policy_sha=? WHERE singleton=1", record.Digest(raw))
	})
}
