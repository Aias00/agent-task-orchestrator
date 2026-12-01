package cli

import (
	"context"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type configFile struct {
	listenerPolicy
	StdioPrincipal ports.PrincipalID          `json:"stdio_principal"`
	Principals     map[string]configPrincipal `json:"principals"`
	Repositories   map[string]string          `json:"repositories"`
}

type configPrincipal struct {
	TokenEnv             string             `json:"token_env"`
	Scopes               []string           `json:"scopes"`
	Repositories         []string           `json:"repositories"`
	WorktreeRepositories []string           `json:"worktree_repositories,omitempty"`
	DSHSession           ports.DSHSessionID `json:"dsh_session_id"`
	Personal             bool               `json:"personal,omitempty"`
}

func registerDSHSession(p *auth.Principal, id ports.DSHSessionID, seen map[ports.DSHSessionID]bool) bool {
	if id == "" {
		return true
	}
	if !id.Valid() || seen[id] || !p.Scopes[ports.ScopeRead] || !p.Scopes[ports.ScopeControl] {
		return false
	}
	seen[id], p.DSHSession = true, id
	return true
}

func LoadServerConfig(ctx context.Context, path string) (auth.Config, error) {
	return loadServerConfig(ctx, path, nil)
}

// LoadStdioServerConfig accepts the historical stdio template, which omits the HTTP host policy.
func LoadStdioServerConfig(ctx context.Context, path string) (auth.Config, error) {
	return loadServerConfig(ctx, path, []string{"127.0.0.1:8765", "localhost:8765"})
}

func loadServerConfig(ctx context.Context, path string, defaultHosts []string) (auth.Config, error) {
	bad := &ports.APIError{Code: ports.ErrInvalidServerConfig}
	// Decode over the defaults so explicit null and empty host lists still fail validation.
	file := configFile{listenerPolicy: listenerPolicy{AllowedHosts: defaultHosts}}
	if err := readConfig(path, &file); err != nil || len(file.Repositories) == 0 || len(file.Principals) == 0 {
		return auth.Config{}, bad
	}
	cfg, err := file.listenerPolicy.boundary()
	if err != nil {
		return auth.Config{}, err
	}
	cfg.StdioPrincipal = file.StdioPrincipal
	cfg.Principals = map[ports.PrincipalID]auth.Principal{}
	cfg.Repositories = map[ports.RepoAlias]ports.Repository{}
	codec := contract.Codec{Exec: platform.Executor{}}
	roots := map[string]bool{}
	for key, root := range file.Repositories {
		if !contract.ValidAlias(key) || !filepath.IsAbs(root) {
			return auth.Config{}, bad
		}
		repo, err := codec.ResolveRepository(ctx, root)
		if err != nil || roots[repo.Root] {
			return auth.Config{}, bad
		}
		roots[repo.Root] = true
		repo.Alias = ports.RepoAlias(key)
		cfg.Repositories[repo.Alias] = repo
	}
	tokens := map[string]bool{}
	dshSessions := map[ports.DSHSessionID]bool{}
	for name, entry := range file.Principals {
		token := configuredSecret(entry.TokenEnv, serverSecretName)
		if !contract.ValidAlias(name) || token == "" || tokens[token] || len(entry.Scopes) == 0 || len(entry.Repositories) == 0 {
			return auth.Config{}, bad
		}
		tokens[token] = true
		p := auth.Principal{Name: ports.PrincipalID(name), Token: token, Personal: entry.Personal, Authority: ports.LocalAuthority,
			Scopes: map[ports.Scope]bool{}, Repos: map[ports.RepoAlias]bool{}}
		for _, name := range entry.Scopes {
			scope := ports.Scope(name)
			switch scope {
			case ports.ScopeRead, ports.ScopeControl, ports.ScopeHuman, ports.ScopeMaintain:
				p.Scopes[scope] = true
			default:
				return auth.Config{}, bad
			}
		}
		if p.Personal && !p.Scopes[ports.ScopeRead] || !p.Personal && p.Scopes[ports.ScopeHuman] && p.Scopes[ports.ScopeControl] || !registerDSHSession(&p, entry.DSHSession, dshSessions) {
			return auth.Config{}, bad
		}
		for _, name := range entry.Repositories {
			alias := ports.RepoAlias(name)
			if _, ok := cfg.Repositories[alias]; !ok {
				return auth.Config{}, bad
			}
			p.Repos[alias] = true
		}
		if len(entry.WorktreeRepositories) > 0 {
			p.WorktreeRepos = map[ports.RepoAlias]bool{}
			for _, name := range entry.WorktreeRepositories {
				alias := ports.RepoAlias(name)
				if !p.Scopes[ports.ScopeRead] || !p.Repos[alias] || p.WorktreeRepos[alias] {
					return auth.Config{}, bad
				}
				p.WorktreeRepos[alias] = true
			}
		}
		cfg.CredentialNames = append(cfg.CredentialNames, entry.TokenEnv)
		cfg.Principals[p.Name] = p
	}
	if cfg.StdioPrincipal != "" {
		if _, ok := cfg.Principals[cfg.StdioPrincipal]; !ok {
			return auth.Config{}, bad
		}
	}
	return cfg, nil
}
