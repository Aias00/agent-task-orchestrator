package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// PublishExecutionGrants projects the trusted listener's complete policy.
// Never derive a scheduler policy from one caller or from an admission replay.
func (s *Services) PublishExecutionGrants(ctx context.Context, cfg auth.Config) error {
	if s.Controller == nil {
		return nil
	}
	grants := make(map[ports.PrincipalID]sqlite.EmbeddedGrant, len(cfg.Principals))
	for id, p := range cfg.Principals {
		if p.Name != id || p.Authority != ports.LocalAuthority || (!p.HasScope(ports.OpSubmit) && !p.HasScope(ports.OpAnswer) && !p.HasScope(ports.OpRecheck) && !p.HasScope(ports.OpStatus)) {
			continue
		}
		g := sqlite.EmbeddedGrant{Control: p.HasScope(ports.OpSubmit), Remote: p.NodeGrants,
			Human: p.HasScope(ports.OpAnswer), Maintain: p.HasScope(ports.OpRecheck),
			Read: p.HasScope(ports.OpStatus), ToolProfile: p.ToolProfile}
		if p.HasScope(ports.OpBoardNotificationRoute) {
			g.Codex = p.NotificationTargets[ports.ChannelCodex]
		}
		if p.HasScope(ports.OpStatus) && p.DSHSession.Valid() {
			g.Session = p.DSHSession
		}
		if p.TaskWorkspaces {
			g.WorkspaceDir = s.App.WorkspaceDir
		}
		for alias, enabled := range p.Repos {
			if repo, ok := cfg.Repositories[alias]; ok && enabled && !contract.IsWorkspace(s.App.WorkspaceDir, repo) {
				g.Checkouts = append(g.Checkouts, repo)
			}
		}
		grants[id] = g
	}
	return s.Controller.ReplaceExecutionGrants(ctx, grants)
}
