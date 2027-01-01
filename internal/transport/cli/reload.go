package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"reflect"
	"slices"
	"strings"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

// watchConfigReload subscribes before returning so a running listener can
// receive SIGHUP immediately. The stop function waits for the worker to exit.
func watchConfigReload(ctx context.Context, w io.Writer, store *auth.ConfigStore, load func(context.Context) (auth.Config, error)) func() {
	ctx, cancel := context.WithCancel(ctx)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer signal.Stop(signals)
		for {
			select {
			case <-ctx.Done():
				return
			case <-signals:
				if ctx.Err() != nil {
					return
				}
				version, err := store.Reload(ctx, load)
				if err != nil {
					_, _ = fmt.Fprintf(w, "config reload failed (%s)\n", contract.PublicError(err).Code)
				} else {
					_, _ = fmt.Fprintf(w, "config reload succeeded (generation %d)\n", version)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func reloadStandalone(ctx context.Context, path string, initial auth.Config, launcherEnv []string) (auth.Config, error) {
	next, err := LoadServerConfig(ctx, path)
	if err != nil {
		return auth.Config{}, err
	}
	// Trust, the GitHub client and the launcher are initialized once. Verify no candidate credential
	// name or secret value (whether env-backed or file-backed) remains in the
	// scrubbed launch environment.
	if !maps.Equal(initial.Repositories, next.Repositories) || !reflect.DeepEqual(initial.InsightPricing, next.InsightPricing) ||
		initial.GitHub.WebhookPort != next.GitHub.WebhookPort || initial.GitHub.WebhookPrincipal != next.GitHub.WebhookPrincipal ||
		initial.Principals[initial.GitHub.WebhookPrincipal].Token != next.Principals[next.GitHub.WebhookPrincipal].Token ||
		initial.GitHub.Token != next.GitHub.Token || !maps.Equal(initial.GitHub.Bindings, next.GitHub.Bindings) ||
		initial.StdioPrincipal != next.StdioPrincipal || hasLocalMaintenance(initial) != hasLocalMaintenance(next) {
		return auth.Config{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	tokens := next.ProtectedTokens()
	for _, entry := range launcherEnv {
		name, value, _ := strings.Cut(entry, "=")
		if slices.Contains(next.CredentialNames, name) {
			return auth.Config{}, contract.Error(ports.ErrBindingChanged, nil)
		}
		for _, secret := range tokens {
			if secret != "" && strings.Contains(value, secret) {
				return auth.Config{}, contract.Error(ports.ErrBindingChanged, nil)
			}
		}
	}
	return next, nil
}

func hasLocalMaintenance(cfg auth.Config) bool {
	for _, p := range cfg.Principals {
		if p.Authority == ports.LocalAuthority && p.LocalMaintenance {
			return true
		}
	}
	return false
}

func reloadCluster(ctx context.Context, path string, initial controllerConfig) (auth.Config, error) {
	next, err := reloadControllerSettings(ctx, path, initial.Cluster)
	if err != nil {
		return auth.Config{}, err
	}
	if next.SQLitePath != initial.SQLitePath || next.DSN != initial.DSN || next.Lease != initial.Lease ||
		!reflect.DeepEqual(initial.Nodes, next.Nodes) || !maps.Equal(initial.RPC.Endpoints, next.RPC.Endpoints) ||
		!maps.Equal(initial.NodeCAs, next.NodeCAs) || !reflect.DeepEqual(initial.Grants, next.Grants) ||
		initial.Auth.StdioPrincipal != next.Auth.StdioPrincipal || !reflect.DeepEqual(initial.Auth.InsightPricing, next.Auth.InsightPricing) {
		return auth.Config{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	for id, p := range initial.Auth.Principals {
		if p.DSHSession != next.Auth.Principals[id].DSHSession {
			return auth.Config{}, contract.Error(ports.ErrBindingChanged, nil)
		}
	}
	durablePolicy := next.Policy
	if initial.Local == nil {
		// PostgreSQL has always permitted listener-only bearer rotation.
		// Keep those startup hashes pinned in the execution policy.
		nextDoc, err := contract.ParseObject(next.Policy, ports.ErrInvalidServerConfig)
		if err != nil {
			return auth.Config{}, err
		}
		oldDoc, err := contract.ParseObject(initial.Policy, ports.ErrInvalidServerConfig)
		if err != nil {
			return auth.Config{}, err
		}
		for id, v := range nextDoc["principals"].(map[string]any) {
			prior := oldDoc["principals"].(map[string]any)[id].(map[string]any)
			v.(map[string]any)["token_sha256"] = prior["token_sha256"]
		}
		durablePolicy, err = contract.Encode(nextDoc)
		if err != nil {
			return auth.Config{}, err
		}
	}
	if err := record.ReloadablePolicy(initial.Policy, durablePolicy); err != nil {
		return auth.Config{}, err
	}
	// Publish the durable policy before releasing the new listener snapshot.
	// Both scheduler and HTTP handlers use this same path on SIGHUP.
	if initial.Local != nil {
		err = initial.Local.ReloadPolicy(ctx, durablePolicy)
	} else if initial.Store != nil {
		err = initial.Store.ReloadPolicy(ctx, durablePolicy)
	}
	if err != nil {
		return auth.Config{}, err
	}
	return next.Auth, nil
}

func wireLocalCredentialReload(services *host.Services, store *auth.ConfigStore) {
	startupGuard := services.App.RejectMaterial
	guard := func(raw []byte) bool {
		return startupGuard(raw) || !bytes.Equal(provider.Redact(raw, store.Current().ProtectedTokens()), raw)
	}
	services.App.RejectMaterial = guard
	if services.Queries.Parent != nil {
		services.Queries.Parent.Local.RejectMaterial = guard
	}
	if services.ParentEngine != nil {
		services.ParentEngine.RejectMaterial = guard
	}
}

func wireProjectConfigReload(projects *application.Projects, store *auth.ConfigStore) {
	if projects == nil {
		return
	}
	reload := func(ctx context.Context, caller ports.Caller) (context.Context, error) {
		cfg, ok := auth.ConfigFromContext(ctx)
		if !ok {
			cfg = store.Current()
		}
		return host.ReloadProjectCaller(cfg)(ctx, caller)
	}
	update := func(tasks application.NativeProjectTasks) application.NativeProjectTasks {
		tasks.Reload = reload
		return tasks
	}
	if tasks, ok := projects.Tasks.(application.NativeProjectTasks); ok {
		projects.Tasks = update(tasks)
	}
	if tasks, ok := projects.TeamTasks.(application.NativeTeamTasks); ok {
		tasks.NativeProjectTasks = update(tasks.NativeProjectTasks)
		projects.TeamTasks = tasks
	}
	projects.RepositoryGrant = func(ctx context.Context, c ports.Caller, repo ports.RepoAlias, scope ports.Scope) bool {
		cfg, ok := auth.ConfigFromContext(ctx)
		if !ok {
			cfg = store.Current()
		}
		return host.ProjectRepositoryGrant(cfg)(ctx, c, repo, scope)
	}
}
