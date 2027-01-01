package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// EmbeddedGrant contains only the execution rights of an authenticated owner.
// It never contains the listener's bearer tokens or a task-scoped evidence share.
// Local aliases can be enrolled after this policy is installed. Match their
// pinned checkout identity rather than treating the label as a path grant.
type EmbeddedGrant struct {
	Control      bool
	Human        bool
	Maintain     bool
	Read         bool
	Codex        []string
	ToolProfile  string
	Checkouts    []ports.Repository
	WorkspaceDir string
	Remote       map[ports.NodeID][]ports.RepoAlias
	Session      ports.DSHSessionID
}

// PinRemoteExecutionGrants protects the authorization snapshot while the
// node does its local write. The controller database writer remains free.
func (s *Controller) PinRemoteExecutionGrants(ctx context.Context) (ports.FileLease, error) {
	return s.lockExecutionGrants(ctx, false)
}

func (s *Controller) lockExecutionGrants(ctx context.Context, exclusive bool) (ports.FileLease, error) {
	return lock(ctx, s.Path+".execution-grants.lock", exclusive, true)
}

// ReplaceExecutionGrants is called by the trusted listener at startup and
// reload. All schedulers, including independent CLI children, read the policy
// inside the same transaction as the placement, epoch and lease.
func (s *Controller) ReplaceExecutionGrants(ctx context.Context, grants map[ports.PrincipalID]EmbeddedGrant) error {
	if s.embedded == "" {
		return record.Error(ports.ErrForbidden)
	}
	lease, err := s.lockExecutionGrants(ctx, true)
	if err != nil {
		return err
	}
	defer lease.Release()
	return s.transaction(ctx, true, func(tx controllerTx) error {
		if err := tx.exec("CREATE TABLE IF NOT EXISTS embedded_grants(principal TEXT PRIMARY KEY,policy BLOB NOT NULL)"); err != nil {
			return err
		}
		if err := tx.exec("DELETE FROM embedded_grants"); err != nil {
			return err
		}
		for id, grant := range grants {
			if id == "" || id == "@local" {
				return record.Error(ports.ErrForbidden)
			}
			raw, err := json.Marshal(grant)
			if err != nil {
				return err
			}
			if err = tx.exec("INSERT INTO embedded_grants VALUES(?,?)", id, raw); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Controller) embeddedGrant(tx controllerTx, owner ports.PrincipalID) (EmbeddedGrant, error) {
	var g EmbeddedGrant
	var raw []byte
	var exists bool
	if err := tx.QueryRowContext(tx.ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='embedded_grants')").Scan(&exists); err != nil {
		return g, err
	}
	if !exists {
		return g, record.Error(ports.ErrForbidden)
	}
	err := tx.QueryRowContext(tx.ctx, "SELECT policy FROM embedded_grants WHERE principal=?", owner).Scan(&raw)
	if err == sql.ErrNoRows {
		return g, record.Error(ports.ErrForbidden)
	}
	if err != nil {
		return g, err
	}
	if json.Unmarshal(raw, &g) != nil {
		return g, record.Error(ports.ErrStateCorrupt)
	}
	return g, nil
}

func (s *Controller) executionGrant(tx controllerTx, owner ports.PrincipalID, node ports.NodeID, alias ports.RepoAlias) error {
	return s.requireSiteCommand(tx, owner, node, alias, ports.CommandSubmit)
}

func (s *Controller) requireSiteCommand(tx controllerTx, owner ports.PrincipalID, node ports.NodeID, alias ports.RepoAlias, kind ports.CommandKind) error {
	n, err := s.node(tx, node)
	if err != nil {
		return err
	}
	repo, pinned := n.repos[alias]
	if !pinned || node != s.embedded && !slices.Contains(s.peers[node].Grants, alias) {
		return record.Error(ports.ErrForbidden)
	}
	if owner == "@local" {
		return nil
	}
	g, err := s.embeddedGrant(tx, owner)
	if err != nil {
		return err
	}
	scope := contract.CommandScope(kind)
	allowed := scope == ports.ScopeControl && g.Control || scope == ports.ScopeHuman && g.Human ||
		scope == ports.ScopeMaintain && g.Maintain || scope == ports.ScopeRead && g.Read
	if !allowed || !contract.ToolProfileAllows(g.ToolProfile, ports.Operation(kind)) {
		return record.Error(ports.ErrForbidden)
	}
	if node != s.embedded {
		if slices.Contains(g.Remote[node], alias) {
			return nil
		}
	} else {
		if contract.IsWorkspace(g.WorkspaceDir, repo) {
			id := ports.TaskID(filepath.Base(repo.Root))
			if contract.WorkspaceRepository(g.WorkspaceDir, owner, id).Root == repo.Root {
				return nil
			}
			return record.Error(ports.ErrForbidden)
		}
		for _, bound := range g.Checkouts {
			if repo.Key == bound.Key && repo.Root == bound.Root {
				return nil
			}
		}
	}
	return record.Error(ports.ErrForbidden)
}

// ExecutionGranted is a scheduler preflight. The actual dispatch is guarded
// again by the site check inside the current authority transaction.
func (s *Controller) ExecutionGranted(owner ports.PrincipalID, node ports.NodeID, repo ports.RepoAlias) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return s.transaction(ctx, false, func(tx controllerTx) error {
		return s.requireWorkflowGrant(tx, owner, node, repo)
	}) == nil
}

// Protected effects use the frozen owner. Journal reconciliation and STOP
// retain their own fences even after the owner's authorization has expired.
func (s *Controller) requireTaskExecution(tx controllerTx, t ports.ClusterTask) error {
	if s.embedded == "" {
		return nil
	}
	return s.executionGrant(tx, t.Task.Owner, t.Placement.Node.Node, t.Placement.Repo)
}

func (s *Controller) requireParentExecution(tx controllerTx, p clusterParent) error {
	if s.embedded == "" {
		return nil
	}
	for id, repo := range p.Definition.NodeRepositories {
		if err := s.executionGrant(tx, p.Task.Owner, id, repo.Alias); err != nil {
			return err
		}
	}
	origin := record.ParentSubmissionOrigin(p.ParentSnapshot)
	if origin.Kind == "dsh" {
		grant, err := s.embeddedGrant(tx, p.Task.Owner)
		if err != nil {
			return err
		}
		if !grant.Session.Valid() || origin.SessionID == nil || *origin.SessionID != string(grant.Session) {
			return record.Error(ports.ErrForbidden)
		}
	}
	return nil
}
