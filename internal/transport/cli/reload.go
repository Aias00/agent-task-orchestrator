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

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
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
	// Trust and the launcher are initialized once. Verify no candidate credential
	// name or secret value (whether env-backed or file-backed) remains in the
	// scrubbed launch environment.
	if !maps.Equal(initial.Repositories, next.Repositories) || !reflect.DeepEqual(initial.InsightPricing, next.InsightPricing) ||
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
	if next.DSN != initial.DSN || next.Lease != initial.Lease ||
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
}

func wireProjectConfigReload(projects *application.Projects, store *auth.ConfigStore, clusterBackend *reloadableClusterService) {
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
		if clusterBackend != nil {
			tasks.Backend = clusterBackend
			tasks.Commands = clusterBackend
		}
		return tasks
	}
	if tasks, ok := projects.Tasks.(application.NativeProjectTasks); ok {
		projects.Tasks = update(tasks)
	}
	if tasks, ok := projects.TeamTasks.(application.NativeTeamTasks); ok {
		tasks.NativeProjectTasks = update(tasks.NativeProjectTasks)
		projects.TeamTasks = tasks
	}
	projects.TriggerGrantCurrent = func(c ports.Caller, repo ports.RepoAlias, scope ports.Scope) bool {
		return host.ProjectTriggerGrant(store.Current())(c, repo, scope)
	}
	projects.TriggerGrantCurrentCtx = func(ctx context.Context, c ports.Caller, repo ports.RepoAlias, scope ports.Scope) bool {
		cfg, ok := auth.ConfigFromContext(ctx)
		if !ok {
			cfg = store.Current()
		}
		return host.ProjectTriggerGrant(cfg)(c, repo, scope)
	}
}

// reloadableClusterService keeps cluster grants and durable bindings fixed.
// Each material-bearing operation uses a private service value with the
// credential history, including rotations that happened after authentication.
type reloadableClusterService struct {
	cluster.Service
	config *auth.ConfigStore
}

func (s reloadableClusterService) protectCredentials() cluster.Service {
	service := s.Service
	service.ProtectedValues = slices.Concat(service.ProtectedValues, s.config.Current().ProtectedTokens())
	return service
}

func (s reloadableClusterService) Submit(ctx context.Context, c ports.Caller, q ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	return s.protectCredentials().Submit(ctx, c, q)
}

func (s reloadableClusterService) PrepareProjectSubmission(ctx context.Context, c ports.Caller, q ports.SpecSource) (*ports.Repository, error) {
	return s.protectCredentials().PrepareProjectSubmission(ctx, c, q)
}

func (s reloadableClusterService) InputAdd(ctx context.Context, c ports.Caller, q ports.InputAddRequest) (ports.InputRecord, error) {
	return s.protectCredentials().InputAdd(ctx, c, q)
}

func (s reloadableClusterService) Ask(ctx context.Context, c ports.Caller, q ports.AskRequest) (ports.Question, error) {
	return s.protectCredentials().Ask(ctx, c, q)
}

func (s reloadableClusterService) SetReviewer(ctx context.Context, c ports.Caller, q ports.ReviewerRequest) (ports.ControlReceipt, error) {
	return s.protectCredentials().SetReviewer(ctx, c, q)
}

func (s reloadableClusterService) ReadExecutionBoard(ctx context.Context, c ports.Caller, q ports.ExecutionBoardQuery) (ports.ExecutionBoardSnapshot, error) {
	return s.protectCredentials().ReadExecutionBoard(ctx, c, q)
}
