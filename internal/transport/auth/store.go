package auth

import (
	"context"
	"crypto/sha256"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
)

// ConfigStore publishes read-only configurations. Its zero value is not ready to use.
type ConfigStore struct {
	active atomic.Pointer[Config]
	mu     sync.Mutex
}

// NewConfigStore publishes a copy of initial as generation 1.
func NewConfigStore(initial Config) *ConfigStore {
	s := &ConfigStore{}
	s.publish(initial)
	return s
}

// Current returns the active configuration. Its maps and slices are read-only.
func (s *ConfigStore) Current() Config { return *s.Snapshot() }

// Snapshot returns the active configuration as a read-only pointer.
func (s *ConfigStore) Snapshot() *Config { return s.active.Load() }

// Version reports the latest published generation.
func (s *ConfigStore) Version() uint64 {
	if cfg := s.Snapshot(); cfg != nil {
		return cfg.Generation()
	}
	return 0
}

// Generation identifies the policy snapshot pinned to a request.
func (c Config) Generation() uint64 { return c.generation }

// Swap copies and publishes next, returning its generation.
func (s *ConfigStore) Swap(next Config) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publish(next)
}

// Reload serializes loading and publishing. A load error retains the old snapshot.
func (s *ConfigStore) Reload(ctx context.Context, load func(context.Context) (Config, error)) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := load(ctx)
	if err != nil {
		return s.Version(), err
	}
	return s.publish(next), nil
}

func (s *ConfigStore) publish(next Config) uint64 {
	next = cloneConfig(next)
	next.protectedTokens = make(map[string]struct{}, len(next.Principals))
	previous := s.active.Load()
	if previous != nil {
		maps.Copy(next.protectedTokens, previous.protectedTokens)
	}
	keptClients := make(map[*http.Client]struct{})
	for _, p := range next.Principals {
		if p.TaskSources != nil {
			for _, cluster := range p.TaskSources.Clusters {
				if cluster.Token != "" {
					next.protectedTokens[cluster.Token] = struct{}{}
				}
				if cluster.Client != nil {
					keptClients[cluster.Client] = struct{}{}
				}
			}
		}
		if p.Token != "" {
			next.protectedTokens[p.Token] = struct{}{}
		}
	}
	if next.GitHub.Token != "" {
		next.protectedTokens[next.GitHub.Token] = struct{}{}
	}
	next.generation = s.Version() + 1
	s.active.Store(&next)
	if previous != nil {
		closed := make(map[*http.Client]struct{})
		for _, p := range previous.Principals {
			if p.TaskSources == nil {
				continue
			}
			for _, cluster := range p.TaskSources.Clusters {
				if cluster.Client == nil {
					continue
				}
				if _, keep := keptClients[cluster.Client]; keep {
					continue
				}
				if _, done := closed[cluster.Client]; done {
					continue
				}
				cluster.Client.CloseIdleConnections()
				closed[cluster.Client] = struct{}{}
			}
		}
	}
	return next.generation
}

// ProtectedTokens returns a copy of the active and previously published
// principal tokens for credential filtering. A plain Config has no history.
func (c Config) ProtectedTokens() []string {
	if c.protectedTokens != nil {
		return slices.Collect(maps.Keys(c.protectedTokens))
	}
	tokens := make([]string, 0, len(c.Principals)+1)
	for _, p := range c.Principals {
		if p.Token != "" {
			tokens = append(tokens, p.Token)
		}
		if p.TaskSources != nil {
			for _, cluster := range p.TaskSources.Clusters {
				if cluster.Token != "" {
					tokens = append(tokens, cluster.Token)
				}
			}
		}
	}
	if c.GitHub.Token != "" {
		tokens = append(tokens, c.GitHub.Token)
	}
	return tokens
}

func cloneConfig(cfg Config) Config {
	cfg.AllowedHosts = maps.Clone(cfg.AllowedHosts)
	cfg.AllowedOrigins = maps.Clone(cfg.AllowedOrigins)
	cfg.TrustedProxies = slices.Clone(cfg.TrustedProxies)
	cfg.Principals = maps.Clone(cfg.Principals)
	for name, p := range cfg.Principals {
		if p.TaskSources != nil {
			registry := *p.TaskSources
			registry.Clusters = slices.Clone(registry.Clusters)
			p.TaskSources = &registry
		}
		p.Scopes = maps.Clone(p.Scopes)
		p.Repos = maps.Clone(p.Repos)
		p.NodeGrants = maps.Clone(p.NodeGrants)
		for node, aliases := range p.NodeGrants {
			p.NodeGrants[node] = slices.Clone(aliases)
		}
		p.WorkspaceOwners = maps.Clone(p.WorkspaceOwners)
		p.WorktreeRepos = maps.Clone(p.WorktreeRepos)
		p.FeishuFollowupTargets = slices.Clone(p.FeishuFollowupTargets)
		p.NotificationTargets = maps.Clone(p.NotificationTargets)
		for channel, targets := range p.NotificationTargets {
			p.NotificationTargets[channel] = slices.Clone(targets)
		}
		p.tokenDigest = sha256.Sum256([]byte(p.Token))
		p.hasTokenDigest = true
		cfg.Principals[name] = p
	}
	cfg.Repositories = maps.Clone(cfg.Repositories)
	cfg.GitHub.Bindings = maps.Clone(cfg.GitHub.Bindings)
	cfg.CredentialNames = slices.Clone(cfg.CredentialNames)
	cfg.InsightPricing.Rates = slices.Clone(cfg.InsightPricing.Rates)
	for i, rate := range cfg.InsightPricing.Rates {
		cfg.InsightPricing.Rates[i].Input = copyRate(rate.Input)
		cfg.InsightPricing.Rates[i].Output = copyRate(rate.Output)
	}
	return cfg
}

func copyRate(rate *float64) *float64 {
	if rate == nil {
		return nil
	}
	value := *rate
	return &value
}
