package cli

import (
	"encoding/json"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type configFile struct {
	AllowedHosts   []string `json:"allowed_hosts"`
	AllowedOrigins []string `json:"allowed_origins"`
	MaxBodyBytes   int64    `json:"max_body_bytes"`
	Principals     []struct {
		Name      string   `json:"name"`
		Token     string   `json:"token"`
		Scopes    []string `json:"scopes"`
		Repos     []string `json:"repos"`
		Authority string   `json:"authority"`
	} `json:"principals"`
	Repositories map[string]struct {
		Key  string `json:"key"`
		Root string `json:"root"`
	} `json:"repositories"`
}

// LoadServerConfig reads the JSON server config referenced by serve/mcp commands.
func LoadServerConfig(path string) (auth.Config, error) {
	if path == "" {
		return auth.Config{}, &ports.APIError{Code: ports.ErrInvalidServerConfig}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return auth.Config{}, &ports.APIError{Code: ports.ErrInvalidServerConfig}
	}
	var file configFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return auth.Config{}, &ports.APIError{Code: ports.ErrInvalidServerConfig}
	}
	cfg := auth.Config{
		AllowedHosts:   map[string]bool{},
		AllowedOrigins: map[string]bool{},
		MaxBodyBytes:   file.MaxBodyBytes,
		Principals:     map[ports.PrincipalID]auth.Principal{},
		Repositories:   map[ports.RepoAlias]ports.Repository{},
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 1024 * 1024
	}
	for _, h := range file.AllowedHosts {
		cfg.AllowedHosts[h] = true
	}
	for _, o := range file.AllowedOrigins {
		cfg.AllowedOrigins[o] = true
	}
	for _, p := range file.Principals {
		scopes := map[ports.Scope]bool{}
		for _, s := range p.Scopes {
			scopes[ports.Scope(s)] = true
		}
		repos := map[ports.RepoAlias]bool{}
		for _, r := range p.Repos {
			repos[ports.RepoAlias(r)] = true
		}
		authz := ports.LocalAuthority
		if p.Authority == "cluster" {
			authz = ports.ClusterAuthority
		}
		cfg.Principals[ports.PrincipalID(p.Name)] = auth.Principal{
			Name:      ports.PrincipalID(p.Name),
			Token:     p.Token,
			Scopes:    scopes,
			Repos:     repos,
			Authority: authz,
		}
	}
	for alias, repo := range file.Repositories {
		cfg.Repositories[ports.RepoAlias(alias)] = ports.Repository{
			Alias: ports.RepoAlias(alias),
			Key:   ports.RepoKey(repo.Key),
			Root:  repo.Root,
		}
	}
	return cfg, nil
}
