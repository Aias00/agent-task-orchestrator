package cli

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"golang.org/x/sys/unix"
)

var githubSecretName = regexp.MustCompile(`^` + credential.GitHubTokenEnvName + `$`)

type configFile struct {
	listenerPolicy
	StdioPrincipal ports.PrincipalID          `json:"stdio_principal"`
	Principals     map[string]configPrincipal `json:"principals"`
	Repositories   map[string]string          `json:"repositories"`
	GitHub         *githubConfig              `json:"github,omitempty"`
}

type githubConfig struct {
	WebhookPort      int               `json:"webhook_port,omitempty"`
	WebhookPrincipal ports.PrincipalID `json:"webhook_principal,omitempty"`
	TokenEnv         string            `json:"token_env"`
	Repositories     map[string]string `json:"repositories"`
}

type configPrincipal struct {
	NodeGrants            map[ports.NodeID][]ports.RepoAlias     `json:"node_grants,omitempty"`
	TaskSources           *sourceConfig                          `json:"task_sources,omitempty"`
	TokenEnv              string                                 `json:"token_env"`
	TokenFile             string                                 `json:"token_file,omitempty"`
	Scopes                []string                               `json:"scopes"`
	ToolProfile           string                                 `json:"tool_profile,omitempty"`
	Repositories          []string                               `json:"repositories"`
	TaskWorkspaces        bool                                   `json:"task_workspaces,omitempty"`
	WorkspaceOwners       []ports.PrincipalID                    `json:"task_workspace_owners,omitempty"`
	WorktreeRepositories  []string                               `json:"worktree_repositories,omitempty"`
	DSHSession            ports.DSHSessionID                     `json:"dsh_session_id"`
	LocalMaintenance      bool                                   `json:"local_task_maintenance,omitempty"`
	NotificationTargets   map[ports.NotificationChannel][]string `json:"notification_targets,omitempty"`
	FeishuOperator        ports.PrincipalID                      `json:"feishu_operator,omitempty"`
	FeishuFollowupTargets []string                               `json:"feishu_followup_targets,omitempty"`
	Personal              bool                                   `json:"personal,omitempty"`
}

func registerDSHSession(p *auth.Principal, id ports.DSHSessionID, seen map[ports.DSHSessionID]bool) bool {
	if id == "" {
		return true
	}
	if !id.Valid() || seen[id] || !p.HasScope(ports.OpStatus) || !p.HasScope(ports.OpSubmit) {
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
	if err := readConfig(path, &file); err != nil || len(file.Principals) == 0 {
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
		if err != nil {
			return auth.Config{}, &ports.APIError{Code: ports.ErrInvalidServerConfig, Message: "Cannot resolve configured Git repository " + key + ". Verify its worktree and the service account’s access to the repository volume."}
		}
		if roots[repo.Root] {
			return auth.Config{}, bad
		}
		roots[repo.Root] = true
		repo.Alias = ports.RepoAlias(key)
		cfg.Repositories[repo.Alias] = repo
	}
	if file.GitHub != nil {
		token := configuredSecret(file.GitHub.TokenEnv, githubSecretName)
		if token == "" || len(file.GitHub.Repositories) == 0 {
			return auth.Config{}, bad
		}
		cfg.GitHub = auth.GitHubConfig{WebhookPort: file.GitHub.WebhookPort, WebhookPrincipal: file.GitHub.WebhookPrincipal, Token: token, Bindings: map[ports.RepoAlias]string{}}
		seen := map[string]bool{}
		for name, fullName := range file.GitHub.Repositories {
			alias := ports.RepoAlias(name)
			if _, ok := cfg.Repositories[alias]; !ok || !validGitHubFullName(fullName) || seen[fullName] {
				return auth.Config{}, bad
			}
			seen[fullName] = true
			cfg.GitHub.Bindings[alias] = fullName
		}
		cfg.CredentialNames = append(cfg.CredentialNames, file.GitHub.TokenEnv)
	}
	tokens := map[string]bool{}
	dshSessions := map[ports.DSHSessionID]bool{}
	for name, entry := range file.Principals {
		token := configuredPrincipalSecret(entry.TokenEnv, entry.TokenFile)
		if !contract.ValidAlias(name) || token == "" || tokens[token] || len(entry.Scopes) == 0 ||
			len(entry.Repositories) == 0 && len(entry.NodeGrants) == 0 && !entry.TaskWorkspaces && len(entry.WorkspaceOwners) == 0 {
			return auth.Config{}, bad
		}
		if !auth.ValidToolProfile(entry.ToolProfile) {
			return auth.Config{}, bad
		}
		tokens[token] = true
		p := auth.Principal{Name: ports.PrincipalID(name), Token: token, Personal: entry.Personal, LocalMaintenance: entry.LocalMaintenance, Authority: ports.LocalAuthority,
			ToolProfile: entry.ToolProfile, Scopes: map[ports.Scope]bool{}, Repos: map[ports.RepoAlias]bool{}}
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
		if entry.TokenEnv != "" {
			cfg.CredentialNames = append(cfg.CredentialNames, entry.TokenEnv)
		}
		if entry.TaskWorkspaces && !p.Scopes[ports.ScopeControl] {
			return auth.Config{}, bad
		}
		for id, repos := range entry.NodeGrants {
			if id == "local" || !contract.ValidAlias(string(id)) || len(repos) == 0 {
				return auth.Config{}, bad
			}
			for _, alias := range repos {
				if !contract.ValidAlias(string(alias)) {
					return auth.Config{}, bad
				}
			}
		}
		p.NodeGrants = entry.NodeGrants
		p.TaskWorkspaces = entry.TaskWorkspaces
		if len(entry.WorkspaceOwners) > 64 || len(entry.WorkspaceOwners) > 0 && !p.Personal {
			return auth.Config{}, bad
		}
		p.WorkspaceOwners = map[ports.PrincipalID]bool{}
		for _, owner := range entry.WorkspaceOwners {
			if owner == p.Name || owner != "@local" && !contract.ValidAlias(string(owner)) || p.WorkspaceOwners[owner] {
				return auth.Config{}, bad
			}
			p.WorkspaceOwners[owner] = true
		}
		if !configureNotificationTargets(&p, entry.NotificationTargets) || !configureFeishuFollowup(&p, entry.FeishuOperator, entry.FeishuFollowupTargets) {
			return auth.Config{}, bad
		}
		if registry := entry.TaskSources; registry != nil {
			if !p.HasScope(ports.OpList) || !contract.ValidAlias(registry.Local) || registry.Local == "all" || validateSources(*registry) != nil {
				return auth.Config{}, bad
			}
			p.TaskSources = &auth.TaskSources{Local: registry.Local}
			for _, c := range registry.Clusters {
				client, err := clusterClient(c)
				secret := configuredPrincipalSecret(c.TokenEnv, c.TokenFile)
				if err != nil || secret == "" || c.ID == "all" {
					return auth.Config{}, bad
				}
				if c.TokenEnv != "" {
					cfg.CredentialNames = append(cfg.CredentialNames, c.TokenEnv)
				}
				p.TaskSources.Clusters = append(p.TaskSources.Clusters, auth.TaskCluster{ID: c.ID, Origin: c.Origin, Token: secret, Client: client})
			}
		}
		cfg.Principals[p.Name] = p
	}
	for _, p := range cfg.Principals {
		if p.FeishuOperator != "" && !cfg.Principals[p.FeishuOperator].Personal {
			return auth.Config{}, bad
		}
		for owner := range p.WorkspaceOwners {
			if owner != "@local" {
				source, ok := cfg.Principals[owner]
				if !ok || !source.Scopes[ports.ScopeControl] {
					return auth.Config{}, bad
				}
			}
		}
	}
	if cfg.StdioPrincipal != "" {
		if _, ok := cfg.Principals[cfg.StdioPrincipal]; !ok {
			return auth.Config{}, bad
		}
	}
	if gh := cfg.GitHub; gh.WebhookPort != 0 || gh.WebhookPrincipal != "" {
		principal, ok := cfg.Principals[gh.WebhookPrincipal]
		if gh.WebhookPort < 1 || gh.WebhookPort > 65535 || !ok || principal.Token == "" || !principal.HasScope(ports.OpStatus) {
			return auth.Config{}, bad
		}
	}
	return cfg, nil
}

func validGitHubFullName(full string) bool {
	owner, name, ok := strings.Cut(full, "/")
	if !ok || strings.Contains(name, "/") {
		return false
	}
	return validGitHubSegment(owner) && validGitHubSegment(name)
}

func validGitHubSegment(s string) bool {
	if s == "" || len(s) > 100 || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

// configuredPrincipalSecret returns an empty value for any invalid selection.
func configuredPrincipalSecret(env, path string) string {
	if (env == "") == (path == "") {
		return ""
	}
	if path != "" {
		return configuredSecretFile(path)
	}
	return configuredSecret(env, serverSecretName)
}

func openRegularNoFollow(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return nil, os.ErrInvalid
	}
	trimmed := strings.TrimPrefix(path, "/")
	if trimmed == "" || strings.HasSuffix(path, "/") {
		return nil, os.ErrInvalid
	}
	parts := strings.Split(trimmed, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, os.ErrInvalid
		}
	}
	dirFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for _, dir := range parts[:len(parts)-1] {
		next, err := unix.Openat(dirFD, dir, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		_ = unix.Close(dirFD)
		if err != nil {
			return nil, err
		}
		dirFD = next
	}
	leafFD, err := unix.Openat(dirFD, parts[len(parts)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	_ = unix.Close(dirFD)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(leafFD), path), nil
}

func configuredSecretFile(path string) string {
	const maxSize = 8192
	f, err := openRegularNoFollow(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxSize {
		return ""
	}
	raw, err := platform.ReadRegular(f, maxSize)
	if err != nil || len(raw) > maxSize {
		return ""
	}
	// Accept surrounding spaces and tabs and a single optional LF or CRLF.
	line := strings.TrimSuffix(string(raw), "\n")
	if len(line) != len(raw) {
		line = strings.TrimSuffix(line, "\r")
	}
	return validSecret(strings.Trim(line, " \t"))
}

func configureNotificationTargets(principal *auth.Principal, targets map[ports.NotificationChannel][]string) bool {
	for channel, values := range targets {
		if !principal.HasScope(ports.OpBoardNotificationRoute) || (channel != ports.ChannelFeishu && channel != ports.ChannelCodex) ||
			len(values) == 0 || len(values) > 64 {
			return false
		}
		for i, target := range values {
			if !application.ValidNotificationTarget(channel, target) || slices.Contains(values[:i], target) {
				return false
			}
		}
	}
	principal.NotificationTargets = targets
	return true
}

func configureFeishuFollowup(p *auth.Principal, operator ports.PrincipalID, targets []string) bool {
	if operator != "" && (!contract.ValidAlias(string(operator)) || p.Personal || p.Scopes[ports.ScopeHuman] || !p.HasScope(ports.OpFeishuAccess)) ||
		len(targets) > 64 || len(targets) > 0 && (!p.HasScope(ports.OpFeishuAccess) || !p.Personal && operator == "") {
		return false
	}
	for i, target := range targets {
		if !application.ValidNotificationTarget(ports.ChannelFeishu, target) || slices.Contains(targets[:i], target) {
			return false
		}
	}
	p.FeishuOperator, p.FeishuFollowupTargets = operator, targets
	return true
}
