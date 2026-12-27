package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func storeFixture(token string) Config {
	input, output := 1.0, 2.0
	return Config{
		AllowedHosts: map[string]bool{"example.test": true}, AllowedOrigins: map[string]bool{"https://example.test": true},
		Principals: map[ports.PrincipalID]Principal{"operator": {
			Name: "operator", Token: token, Scopes: map[ports.Scope]bool{ports.ScopeRead: true},
			Repos: map[ports.RepoAlias]bool{"demo": true}, WorktreeRepos: map[ports.RepoAlias]bool{"demo": true},
		}},
		Repositories:    map[ports.RepoAlias]ports.Repository{"demo": {Alias: "demo", Root: "/demo"}},
		CredentialNames: []string{"ATO_SERVER_TOKEN_OPERATOR"},
		InsightPricing:  ports.InsightPricing{Rates: []ports.InsightRate{{Input: &input, Output: &output}}},
	}
}

func mutateStoreInput(cfg Config) {
	clear(cfg.AllowedHosts)
	clear(cfg.AllowedOrigins)
	p := cfg.Principals["operator"]
	clear(p.Scopes)
	clear(p.Repos)
	clear(p.WorktreeRepos)
	clear(cfg.Principals)
	clear(cfg.Repositories)
	cfg.CredentialNames[0] = "changed"
	rate := cfg.InsightPricing.Rates[0]
	*rate.Input = 8
	*rate.Output = 9
	cfg.InsightPricing.Rates[0] = ports.InsightRate{}
}

func TestConfigStoreClonesPublishedConfigs(t *testing.T) {
	assertFixture := func(cfg *Config, token string) {
		t.Helper()
		p := cfg.Principals["operator"]
		rate := cfg.InsightPricing.Rates[0]
		if p.Token != token || !cfg.AllowedHosts["example.test"] || !cfg.AllowedOrigins["https://example.test"] ||
			!p.Scopes[ports.ScopeRead] || !p.Repos["demo"] || !p.WorktreeRepos["demo"] ||
			cfg.Repositories["demo"].Root != "/demo" || cfg.CredentialNames[0] != "ATO_SERVER_TOKEN_OPERATOR" ||
			rate.Input == nil || rate.Output == nil || *rate.Input != 1 || *rate.Output != 2 {
			t.Fatal("input mutation changed a published snapshot")
		}
	}

	initial := storeFixture("first")
	store := NewConfigStore(initial)
	first := store.Snapshot()
	if store.Version() != 1 {
		t.Fatal("initial generation must be 1")
	}
	mutateStoreInput(initial)
	assertFixture(first, "first")
	next := storeFixture("second")
	if v := store.Swap(next); v != 2 || store.Version() != 2 {
		t.Fatalf("unexpected swap generation %d", v)
	}
	mutateStoreInput(next)
	assertFixture(store.Snapshot(), "second")
	assertFixture(first, "first")
	current := store.Current()
	tokens := current.ProtectedTokens()
	if !slices.Contains(tokens, "first") || !slices.Contains(tokens, "second") || len(first.ProtectedTokens()) != 1 {
		t.Fatal("credential history did not follow snapshot publication")
	}
}

func TestConfigStoreFailedReloadRetainsSnapshot(t *testing.T) {
	store := NewConfigStore(storeFixture("first"))
	first := store.Snapshot()
	invalid := errors.New("candidate failed validation")
	version, err := store.Reload(t.Context(), func(context.Context) (Config, error) {
		return storeFixture("discarded"), invalid
	})
	if err != invalid || version != 1 || store.Version() != 1 || store.Snapshot() != first {
		t.Fatal("failed load changed the snapshot or generation")
	}
}

func TestConfigStoreConcurrentReadersReloadAndSwap(t *testing.T) {
	const writers, iterations = 4, 100
	candidate := func(token string) Config {
		cfg := storeFixture(token)
		cfg.AllowedHosts = map[string]bool{token: true}
		cfg.AllowedOrigins = map[string]bool{token: true}
		return cfg
	}
	store := NewConfigStore(candidate("initial"))
	var readers, updates sync.WaitGroup
	done := make(chan struct{})
	for range 6 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				cfg := store.Current()
				token := cfg.Principals["operator"].Token
				if !cfg.AllowedHosts[token] || !cfg.AllowedOrigins[token] {
					t.Error("reader observed a partially published configuration")
					return
				}
			}
		})
	}
	for worker := range writers {
		updates.Go(func() {
			for i := range iterations {
				next := candidate(fmt.Sprintf("generation-%d-%d", worker, i))
				if worker%2 == 0 {
					store.Swap(next)
				} else if _, err := store.Reload(t.Context(), func(context.Context) (Config, error) {
					return next, nil
				}); err != nil {
					t.Errorf("reload callback failed: %v", err)
				}
				mutateStoreInput(next)
			}
		})
	}
	updates.Wait()
	close(done)
	readers.Wait()
	if v := store.Version(); v != 1+writers*iterations {
		t.Fatalf("lost a generation, got %d", v)
	}
}
