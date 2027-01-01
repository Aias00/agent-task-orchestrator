package host

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/github"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

// Services holds role-specific drivers surfaced to CLI subcommands.
type Services struct {
	Controller   *sqlite.Controller
	localToken   string
	Gateway      *gateway.Gateway
	Layout       Layout
	Local        *sqlite.Local
	Requests     *sqlite.Requests
	Parents      *sqlite.Parents
	ProjectStore *sqlite.ProjectStore
	Projects     *application.Projects
	ParentEngine *parent.Engine
	Executor     *runtime.Executor
	App          *application.Local
	Queries      *LocalQueries
	Runtime      *RuntimeHost
	Node         *cluster.Node
	NodeRPC      cluster.RPCHandler
	GitHub       *github.Service
	waitLedgers  []string
}

// BootstrapReadOnly opens the ledgers needed for task status and structured trace.
func BootstrapReadOnly(ctx context.Context) (*Services, error) {
	return bootstrapReadOnly(ctx, false)
}

// BootstrapSourceReadOnly also wires selectors, questions and status evidence.
func BootstrapSourceReadOnly(ctx context.Context) (*Services, error) {
	return bootstrapReadOnly(ctx, true)
}

func bootstrapReadOnly(ctx context.Context, source bool) (*Services, error) {
	layout, err := migrationExecutionLayout(LayoutFromEnv())
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(layout.TasksDB); err != nil {
		if os.IsNotExist(err) {
			return nil, contract.Error(ports.ErrLocalSchemaMismatch, nil)
		}
		return nil, err
	}
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
	var inspector ports.ProcessInspector
	if source {
		inspector = platform.Inspector{}
	}
	store, err := sqlite.OpenLocal(ctx, layout.TasksDB, codec, "local", true, inspector)
	if err != nil {
		return nil, err
	}
	s := &Services{Layout: layout, Local: store, waitLedgers: []string{layout.TasksDB}}
	root, err := filepath.EvalSymlinks(layout.StateRoot)
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	instance, err := store.ExecutionInstance(ctx)
	if err != nil || instance != "" && !layout.Embedded() {
		return nil, errors.Join(contract.Error(ports.ErrBindingChanged, nil), err, s.Close())
	}
	trust := LocalTrust{Rows: store, WorkspaceDir: layout.workspaceDirectory(root)}
	if source {
		trust.Repos, err = repositoriesFromEnv(ctx, codec)
		if err != nil {
			return nil, errors.Join(err, s.Close())
		}
	}
	s.App = &application.Local{FollowupVersion: Version, RejectMaterial: materialGuard(nil),
		ResolveRepository: codec.ResolveRepository, WorkspaceDir: trust.WorkspaceDir, NodeStore: nodeJournalExists(layout.NodeJournalDB) || layout.Embedded()}
	queries := &LocalQueries{App: s.App, Store: store, Repos: trust.Repos, Runtime: layout.RuntimeRoot, Layout: layout, Git: &gitops.Repository{ArtifactsDir: layout.ArtifactsDir}}
	if !s.App.NodeStore {
		if _, err := os.Stat(sqlite.ParentPath(layout.TasksDB)); err == nil {
			s.Parents, err = sqlite.OpenParents(ctx, layout.TasksDB, codec, true)
			if err != nil {
				return nil, errors.Join(err, s.Close())
			}
			if source {
				if _, err := s.Parents.ReadExistingLifecycle(ctx); err != nil {
					return nil, errors.Join(err, s.Close())
				}
			}
			trust.Parents = s.Parents
			queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: s.Parents, Auth: trust}}
			s.waitLedgers = append(s.waitLedgers, sqlite.ParentPath(layout.TasksDB))
		} else if !os.IsNotExist(err) {
			return nil, errors.Join(err, s.Close())
		}
	}
	queries.Auth = trust
	if source {
		s.App.Rows, s.App.Authorization, s.App.Material = store, trust, store
		s.App.RemoteDeliveryJournal = store
		queries.Git = taskRepository(layout, root, s.App.NodeStore, codec, store)
		if queries.Parent != nil {
			s.App.GlobalInboxQuestions = func(ctx context.Context) ([]ports.Question, error) {
				return store.GlobalInboxQuestions(ctx, s.Parents)
			}
			queries.Parent.Local = s.App
			s.App.Parent = queries.Parent
		}
	}
	s.Queries = queries
	s.Gateway = &gateway.Gateway{Backend: gateway.Backend{
		Authorizer: trust, Queries: queries, Codec: codec, Projector: presentation.New(),
	}}
	if source && !s.App.NodeStore {
		// The board needs the same guest/share policy as the writable host.
		// Only an absent sidecar permits a board without collaboration checks.
		_, err := os.Lstat(sqlite.ProjectPath(layout.TasksDB))
		if err == nil {
			s.ProjectStore, err = sqlite.OpenProjects(ctx, layout.TasksDB, LocalProjectControl(), true)
			if err != nil {
				return nil, errors.Join(err, s.Close())
			}
		} else if !os.IsNotExist(err) {
			return nil, errors.Join(err, s.Close())
		}
	}
	s.configureExecutionBoard(trust)
	return s, nil
}

// BootstrapTraceReadOnly also exposes the existing legacy lifecycle sources.
func BootstrapTraceReadOnly(ctx context.Context) (*Services, error) {
	s, err := BootstrapReadOnly(ctx)
	if err != nil {
		return nil, err
	}
	if s.Parents != nil {
		ready, err := s.Parents.ReadExistingLifecycle(ctx)
		if err != nil {
			return nil, errors.Join(err, s.Close())
		}
		if !ready {
			s.Gateway.Backend.Queries = traceWithoutParentHistory{s.Queries}
		}
	}
	ingress, err := sqlite.OpenTraceIngressReadOnly(ctx, s.Layout.RequestsDB, s.Gateway.Backend.Codec)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	s.Requests = ingress.Requests
	s.Gateway.Backend.Ingress = ingress
	return s, nil
}

func taskRepository(layout Layout, root string, nodeStore bool, codec contract.Codec, store *sqlite.Local) *gitops.Repository {
	git := &gitops.Repository{
		WorktreesDir:  layout.WorktreesDir,
		ArtifactsDir:  layout.ArtifactsDir,
		CanonicalJSON: codec.CanonicalJSON,
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := store.Task(ctx, b.ID)
			if err != nil {
				return ports.FrozenSpec{}, err
			}
			return row.Spec, nil
		},
	}
	if !nodeStore || layout.Embedded() {
		if layout.executionRoot != "" {
			root = layout.executionRoot
		}
		git.WorktreesDir = filepath.Join(root, "worktrees")
		git.LocalStorage = localWorktreeStorage(root)
	}
	return git
}

// Bootstrap wires local services against an initialized task and request ledger.
func Bootstrap(ctx context.Context) (*Services, error) {
	layout, err := migrationExecutionLayout(LayoutFromEnv())
	if err != nil {
		return nil, err
	}
	proj := presentation.New()
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
	services := &Services{Layout: layout, Gateway: &gateway.Gateway{Backend: gateway.Backend{Projector: proj, Codec: codec}}}
	if _, err := os.Stat(layout.TasksDB); err != nil {
		if os.IsNotExist(err) {
			return nil, contract.Error(ports.ErrLocalSchemaMismatch, nil)
		}
		return nil, err
	}
	cfg, err := readSettings(layout)
	if err != nil {
		return nil, err
	}
	store, err := sqlite.OpenLocal(ctx, layout.TasksDB, codec, "local", false, platform.Inspector{})
	if err != nil {
		return services, err
	}
	services.Local = store
	embedded := layout.Embedded()
	instance, err := store.ExecutionInstance(ctx)
	if err != nil || layout.Initializing() || instance != "" && !embedded {
		return nil, errors.Join(contract.Error(ports.ErrBindingChanged, nil), err, services.Close())
	}
	nodeStore := embedded || nodeJournalExists(layout.NodeJournalDB)
	journal, err := sqlite.OpenRequests(ctx, layout.RequestsDB, codec, false)
	if err != nil {
		return nil, errors.Join(err, store.Close())
	}
	services.Requests = journal
	if err := journal.EnsureIngress(ctx); err != nil {
		return nil, errors.Join(err, journal.Close(), store.Close())
	}
	if err := store.EnsureTimelineKeys(); err != nil {
		return nil, errors.Join(err, services.Close())
	}
	repos, err := repositoriesFromEnv(ctx, codec)
	if err != nil {
		return nil, errors.Join(err, journal.Close(), store.Close())
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, errors.Join(err, services.Close())
	}
	root, err := filepath.EvalSymlinks(layout.StateRoot)
	if err != nil {
		return nil, errors.Join(err, services.Close())
	}

	git := taskRepository(layout, root, nodeStore, codec, store)
	workspaces := layout.workspaceDirectory(root)
	auth := LocalTrust{Rows: store, Repos: repos, WorkspaceDir: workspaces}
	app := &application.Local{
		ActionPolicy: cfg.actionPolicy, Rows: store, Runs: store, Control: store, Material: store, Journal: journal,
		RemoteDeliveryJournal: store, RemoteDeliveryOrigin: gitops.RemoteDeliveryOrigin,
		Authorization: auth, Codec: codec, Worktrees: git, Products: git, Launcher: NewLauncher(store, layout, exe),
		Stopper: NewStopper(store, layout), Locks: platform.Locks{}, StateRoot: layout.StateRoot,
		ResolveRepository: codec.ResolveRepository, Origin: SubmissionOrigin, NodeStore: nodeStore,
		RejectMaterial:  materialGuard(nil),
		FollowupVersion: Version, WorkspaceDir: workspaces, CreateWorkspace: gitops.CreateWorkspace,
	}
	if cfg.actionPolicy.Decide(ports.PolicyGitPublication) != ports.PolicyAllow {
		app.Products = landingProducts{Repository: git, policy: cfg.actionPolicy}
		app.Journal = landingJournal{Requests: journal, policy: cfg.actionPolicy}
	}
	queries := &LocalQueries{App: app, Store: store, Git: git, Repos: repos, Auth: auth, Runtime: layout.RuntimeRoot, Layout: layout}
	runtimeHost := &RuntimeHost{App: app, Queries: queries}
	services.App, services.Queries, services.Runtime = app, queries, runtimeHost
	services.Executor = newExecutor(queries, providerAdapter(layout, cfg))
	services.Executor.ActionPolicy = cfg.actionPolicy
	services.Executor.GuestTestConfigured = cfg.Guest != nil
	services.Executor.HostCheckLauncher = app.Launcher
	app.Executor = services.Executor
	app.Preflight = func(ctx context.Context, spec ports.FrozenSpec) error {
		return runtimeHost.ValidatePlacement(ctx, spec, false)
	}
	app.PreflightPreview = func(ctx context.Context, req ports.PreflightPreviewRequest) (*ports.PreflightSummary, error) {
		return PreviewPreflight(ctx, layout, store, req)
	}
	if !app.NodeStore {
		if _, err := os.Stat(sqlite.ParentPath(layout.TasksDB)); err == nil {
			parents, err := sqlite.OpenParents(ctx, layout.TasksDB, codec, false)
			if err != nil {
				return nil, errors.Join(err, services.Close())
			}
			services.Parents = parents
			services.bindExecutionBudget(parents.SuccessorBudgets())
			if err := parents.EnsureLifecycle(ctx); err != nil {
				return nil, errors.Join(err, services.Close())
			}
			services.Executor.ParentStopped = parents.ParentStopped
			app.GlobalInboxQuestions = func(ctx context.Context) ([]ports.Question, error) {
				return store.GlobalInboxQuestions(ctx, parents)
			}
			trust := LocalTrust{Rows: store, Repos: repos, Parents: parents, WorkspaceDir: workspaces}
			app.Authorization, queries.Auth, auth = trust, trust, trust
			services.ParentEngine = parent.NewLocalEngine(parents, parent.LocalBackend{Store: store, Git: git, Launcher: app.Launcher, Runtime: runtimeHost, Live: runtimeHost.SyncMemberLive, AdvanceHostCheck: services.Executor.AdvanceMemberHostCheck}, git, store)
			services.ParentEngine.Integration = parent.GitIntegration{Git: git, Observe: queries.cachePreview}
			services.ParentEngine.RejectMaterial = app.RejectMaterial
			fallback := *app
			if cfg.actionPolicy.Decide(ports.PolicyTaskAdmission) != ports.PolicyAllow {
				fallback.Codec = parentAdmissionCodec{ContractCodec: app.Codec, policy: cfg.actionPolicy}
			}
			commands := &application.ParentCommands{Local: &fallback, Service: parent.Service{Authority: parents, Auth: trust}, Engine: services.ParentEngine}
			app.Parent = commands
			queries.Parent = commands
		} else if !os.IsNotExist(err) {
			return nil, errors.Join(err, services.Close())
		}
	}
	services.Gateway.Backend = gateway.Backend{
		Commands:   app,
		Queries:    queries,
		Health:     queries,
		Authorizer: auth,
		Ingress:    journal,
		Codec:      codec,
		Projector:  proj,
	}
	if embedded {
		binding, err := layout.localBinding(ctx)
		if err != nil || binding.Instance != instance {
			return nil, errors.Join(contract.Error(ports.ErrBindingChanged, nil), err, services.Close())
		}
		db, token, err := layout.localController(binding)
		if err != nil {
			return nil, errors.Join(err, services.Close())
		}
		if err = db.Open(ctx); err != nil {
			return nil, errors.Join(err, services.Close())
		}
		db.BindLocalExecution(store, binding.Instance, Version)
		services.Controller = db
		services.localToken = token
		app.ControllerSubmit = services.submitEmbedded
		services.Gateway.Backend.Ingress = db.Ingress()
		services.Gateway.Backend.OpenTasks = services.openDeployment
		services.Gateway.Backend.DefaultNode = binding.Node
		services.Gateway.Backend.CheckTaskSession = db.Session().CheckSession
		services.Gateway.Backend.ResolveTaskLink = db.ResolveMigrationLink
		services.waitLedgers = []string{layout.controllerPath()}
	}
	if err := services.openProjects(ctx); err != nil {
		return nil, errors.Join(err, services.Close())
	}
	services.configureExecutionBoard(auth)
	return services, nil
}

func (s *Services) configureExecutionBoard(trust LocalTrust) {
	if s.Controller != nil {
		s.configureDeploymentDecisions()
		return
	}
	reader := sqlite.ExecutionBoard{Tasks: s.Local, Parents: s.Parents, Projects: s.ProjectStore, Auth: trust,
		AuthorizeBinding: trust.authorizeExecutionBoardBinding, ProtectTitle: protectExecutionBoardTitle,
		CursorKeyFor: newExecutionBoardCursorKey(),
		PolicyGeneration: func(ctx context.Context) uint64 {
			cfg, _ := auth.ConfigFromContext(ctx)
			return cfg.Generation()
		},
	}
	board := application.ExecutionBoard{Reader: reader}
	s.Gateway.Backend.Board = board
	if !s.App.NodeStore {
		notifications := application.BoardNotifications{Store: s.Local.BoardNotifications(), Board: board, AuthorizeTarget: auth.AuthorizeNotificationTarget, CanDecide: auth.NotificationDecisionGrant(trust), QuestionActor: auth.NotificationQuestionActor, CanReadRoute: auth.NotificationOperatorGrant(trust), DeliveryMute: s.Layout.boardDeliveryMute(trust)}
		notifications.ReadCompletionOutcome = s.Local.ReadCompletionOutcome
		notifications.OriginCompletionCovered = s.Local.OriginCompletionCovered
		notifications.CodexReady = s.Layout.codexRouteReady
		if s.Parents != nil {
			outbox := sqlite.LocalOutbox{Local: s.Local, Parents: s.Parents}
			notifications.ParentOrigin = outbox.ParentBlockerDelivery
			notifications.ParentResultCovered = outbox.ParentResultCovered
			notifications.ReadParentOutcome = outbox.ReadParentCompletionOutcome
		}
		notifications.StallCurrent = func(ctx context.Context, at *time.Time) bool {
			report, _ := s.Layout.ObserverStatus(ctx)
			return currentObserverSample(report, at)
		}
		s.Gateway.Backend.Notification = notifications
		s.Gateway.Backend.FailureMuted = s.Local.TaskFailureMuted
		s.Gateway.Backend.PreviewOrigin = SubmissionOrigin
		s.Gateway.Backend.OriginPolicy = s.Layout.submissionOriginPolicy
		s.Gateway.Backend.SubmissionOrigin = func(ctx context.Context, task ports.TaskBinding) (ports.SubmissionOrigin, error) {
			if task.Kind == ports.ParentTask && s.Parents != nil {
				p, err := s.Parents.Parent(ctx, task.ID)
				return record.ParentSubmissionOrigin(p), err
			}
			row, err := s.Local.Task(ctx, task.ID)
			return row.Origin, err
		}
	}
}

func newExecutionBoardCursorKey() func(context.Context, ports.Caller) string {
	var secret [32]byte
	rand.Read(secret[:])
	return func(ctx context.Context, caller ports.Caller) string {
		p, _ := auth.PrincipalFromContext(ctx)
		if p.Name != caller.Principal || p.Authority != caller.Authority {
			return string(secret[:])
		}
		mac := hmac.New(sha256.New, secret[:])
		_ = json.NewEncoder(mac).Encode([]any{auth.ActionItemsCursorKey(ctx, caller, ""),
			p.Scopes, p.Repos, p.WorkspaceOwners, p.TaskWorkspaces})
		return string(mac.Sum(nil))
	}
}

func protectExecutionBoardTitle(ctx context.Context, title string) string {
	cfg, _ := auth.ConfigFromContext(ctx)
	return string(provider.Redact([]byte(title), cfg.ProtectedTokens()))
}

func repositoriesFromEnv(ctx context.Context, codec contract.Codec) (map[ports.RepoAlias]ports.Repository, error) {
	out := map[ports.RepoAlias]ports.Repository{}
	if root := os.Getenv("ATO_REPO_ROOT"); root != "" {
		alias := ports.RepoAlias(os.Getenv("ATO_REPO_ALIAS"))
		if alias == "" {
			alias = "default"
		}
		if !contract.ValidAlias(string(alias)) {
			return nil, contract.Error(ports.ErrInvalidServerConfig, nil)
		}
		repo, err := codec.ResolveRepository(ctx, root)
		if err != nil {
			return nil, err
		}
		repo.Alias = alias
		out[alias] = repo
	}
	return out, nil
}

func nodeJournalExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ServeInternalExecutor handles the private executor and embedded scheduler
// child roles before normal CLI parsing.
func ServeInternalExecutor(ctx context.Context, argv []string, s *Services) (handled bool, err error) {
	if len(argv) == 2 && argv[0] == EmbeddedSchedulerArgument && s != nil {
		return true, s.ServeEmbeddedScheduler(ctx, ports.TaskID(argv[1]))
	}
	if len(argv) == 0 || argv[0] != runtime.ExecutorArgument {
		return false, nil
	}
	if s == nil || s.Local == nil || s.Executor == nil {
		return true, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return runtime.ServeExecutor(ctx, argv, s.Local, s.Executor)
}

func (s *Services) Close() error {
	var err error
	if s.Controller != nil {
		err = s.Controller.Close()
	}
	if s.ProjectStore != nil {
		err = errors.Join(err, s.ProjectStore.Close())
	}
	if s.Parents != nil {
		err = errors.Join(err, s.Parents.Close())
	}
	if s.Requests != nil {
		err = errors.Join(err, s.Requests.Close())
	}
	if s.Local != nil {
		err = errors.Join(err, s.Local.Close())
	}
	if s.GitHub != nil {
		err = errors.Join(err, s.GitHub.Close())
		s.GitHub = nil
	}
	return err
}

// ConfigureLocal installs process-local dependencies. CLI readers can load
// their own config without changing the policy used by independent drivers.
func (s *Services) ConfigureLocal(cfg auth.Config) error {
	if s == nil || s.Local == nil || s.App.NodeStore && s.Controller == nil {
		return contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	trust := LocalTrust{Rows: s.Local, Repos: cfg.Repositories, WorkspaceDir: s.App.WorkspaceDir}
	if s.Queries.Parent != nil {
		trust.Parents = s.Parents
		s.Queries.Parent.Service.Auth = trust
		s.Queries.Parent.Local.Authorization = trust
	}
	s.App.Authorization = trust
	s.App.RejectMaterial = materialGuard(cfg.CredentialNames, cfg.ProtectedTokens()...)
	if s.Queries.Parent != nil {
		s.Queries.Parent.Local.RejectMaterial = s.App.RejectMaterial
	}
	if s.ParentEngine != nil {
		s.ParentEngine.RejectMaterial = s.App.RejectMaterial
	}
	s.Queries.Auth, s.Queries.Repos = trust, cfg.Repositories
	s.Gateway.Backend.Authorizer = trust
	s.Gateway.Backend.Pricing = cfg.InsightPricing
	s.configureProjects(cfg)
	s.configureExecutionBoard(trust)
	if err := s.configureGitHub(cfg); err != nil {
		return err
	}
	s.stripLauncherCredentials(cfg.CredentialNames, cfg.ProtectedTokens()...)
	return nil
}

func (s *Services) configureGitHub(cfg auth.Config) error {
	if cfg.GitHub.Token == "" || len(cfg.GitHub.Bindings) == 0 {
		if s.GitHub != nil {
			_ = s.GitHub.Close()
			s.GitHub = nil
		}
		s.Gateway.Backend.GitHub = nil
		return nil
	}
	bindings := make([]github.Binding, 0, len(cfg.GitHub.Bindings))
	for alias, fullName := range cfg.GitHub.Bindings {
		bindings = append(bindings, github.Binding{Alias: string(alias), FullName: fullName})
	}
	svc, err := github.Open(github.Config{
		Token:    cfg.GitHub.Token,
		Bindings: bindings,
		DBPath:   filepath.Join(s.Layout.StateRoot, "github-cache.db"),
	})
	if err != nil {
		return contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	if s.GitHub != nil {
		_ = s.GitHub.Close()
	}
	s.GitHub = svc
	s.Gateway.Backend.GitHub = application.GitHub{
		Service:         svc,
		ProjectEvidence: s.Queries.githubProjection(cfg),
		Local:           s.App,
		Repos:           s.Queries.repositoriesFor,
	}
	return nil
}

// LauncherEnvironment returns a copy of the scrubbed launch environment.
func (s *Services) LauncherEnvironment() []string {
	if s == nil || s.App == nil {
		return nil
	}
	launcher, ok := s.App.Launcher.(*runtime.Launcher)
	if !ok || launcher == nil {
		return nil
	}
	return slices.Clone(launcher.Environment)
}

func materialGuard(configured []string, protected ...string) func([]byte) bool {
	values := slices.Clone(protected)
	for _, name := range append(credentialNames(), configured...) {
		values = append(values, os.Getenv(name))
	}
	secrets := provider.Secrets(os.Environ(), values)
	return func(input []byte) bool {
		return !bytes.Equal(provider.Redact(input, secrets), input)
	}
}

// CLIMaterialGuard applies the host's default protection to forwarded input
// even when a standalone CLI command has no local service open.
func CLIMaterialGuard(protected []string) func([]byte) bool {
	return materialGuard(nil, protected...)
}

func (s *Services) stripLauncherCredentials(configured []string, extraValues ...string) {
	launcher := s.App.Launcher.(*runtime.Launcher)
	names := append(credentialNames(), configured...)
	env := provider.ControllerEnvironment(launcher.Environment, names)
	var values []string
	for _, name := range names {
		if value := os.Getenv(name); value != "" {
			values = append(values, value)
		}
	}
	for _, secret := range extraValues {
		if secret != "" {
			values = append(values, secret)
		}
	}
	launcher.Environment = slices.DeleteFunc(env, func(entry string) bool {
		name, value, _ := strings.Cut(entry, "=")
		switch name {
		case "CODEX_THREAD_ID", "ATO_SUBMISSION_KIND", "ANTIGRAVITY_CONVERSATION_ID", "ATO_ACTOR_FILE",
			"CLAUDE_CODE_SESSION_ID":
			return true
		}
		return slices.ContainsFunc(values, func(secret string) bool { return strings.Contains(value, secret) })
	})
}

func (s *Services) ServeParentScheduler(ctx context.Context, report func(error)) error {
	if s.Controller != nil {
		if report == nil {
			return contract.Error(ports.ErrUsage, nil)
		}
		for ctx.Err() == nil {
			err := s.serveEnrolled(ctx, report)
			if !ports.Is(err, ports.ErrBindingChanged) {
				return err
			}
			if err = s.reloadEnrollment(ctx); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if s.ParentEngine == nil {
		return contract.Error(ports.ErrLocalSchemaMismatch, nil)
	}
	scheduler, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.serveQuotaRecovery(scheduler, report)
	}()
	err := s.ParentEngine.RunLocal(scheduler, 2*time.Second, report)
	cancel()
	<-done
	return err
}

// Cancel and join all pollers before replacing their frozen placement,
// credentials and authority. The next claim reconciles outstanding dispatches.
func (s *Services) serveEnrolled(ctx context.Context, report func(error)) error {
	local, err := s.OpenLocalController(ctx)
	if err != nil {
		return err
	}
	defer local.Close()
	loop, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	var reporting sync.Mutex
	notify := func(err error) {
		reporting.Lock()
		defer reporting.Unlock()
		report(err)
	}
	go func() { result <- local.Scheduler.Run(loop, 2*time.Second, notify) }()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case err := <-result:
			return err
		case <-tick.C:
			repos, e := local.Store.EmbeddedRepositories(loop, local.Node.Binding, nil)
			if e == nil && len(repos) != len(local.Node.Repositories) {
				e = contract.Error(ports.ErrBindingChanged, nil)
			}
			err = e
		case <-heartbeat.C:
			err = local.Node.RecordHeartbeat(loop, local.Store)
		}
		if ports.Is(err, ports.ErrBindingChanged) {
			cancel()
			<-result
			return err
		}
		if err != nil && ctx.Err() == nil {
			notify(err)
		}
	}
}
