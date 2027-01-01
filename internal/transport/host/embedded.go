package host

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// Use the controller protocol's maximum slot count for an unconfigured
// local site. Existing admission and runtime drain fences remain in effect.
const embeddedCapacity = 1024

func (l Layout) controllerPath() string {
	return filepath.Join(l.StateRoot, "local-controller", "controller.db")
}

func (l Layout) Initializing() bool {
	_, err := os.Lstat(filepath.Join(l.StateRoot, "local-controller.pending"))
	return !os.IsNotExist(err)
}

func (l Layout) Embedded() bool {
	_, err := os.Lstat(filepath.Dir(l.controllerPath()))
	return !os.IsNotExist(err) || l.Initializing()
}

func (l Layout) executionInstance(ctx context.Context) (ports.InstanceID, error) {
	db, err := sqlite.OpenLocal(ctx, l.TasksDB, contract.Codec{Exec: platform.Executor{}, ATOHome: l.Home}, "local", true)
	if err != nil {
		return "", err
	}
	defer db.Close()
	return db.ExecutionInstance(ctx)
}

// Serialize selection with first-run initialization. Never recreate a
// controller once the installation has committed its enrollment.
func InitializeDesktop(ctx context.Context, l Layout) (any, error) {
	if err := os.MkdirAll(l.StateRoot, 0700); err != nil {
		return nil, err
	}
	lock, err := (platform.Locks{}).Acquire(ctx, filepath.Join(l.StateRoot, "local-controller.lock"), true)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	pending := filepath.Join(l.StateRoot, "local-controller.pending")
	fresh := l.Initializing()
	if !fresh && !l.Embedded() {
		if _, err := os.Lstat(l.TasksDB); err == nil {
			instance, err := l.executionInstance(ctx)
			if err != nil {
				return nil, err
			}
			if instance != "" {
				return nil, contract.Error(ports.ErrBindingChanged, nil)
			}
			return Maintenance(ctx, l, "initialize", "local")
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		legacy := filepath.Join(l.Home, "tasks.db")
		for _, path := range []string{
			l.NodeJournalDB, l.RequestsDB, sqlite.ParentPath(l.TasksDB), sqlite.ProjectPath(l.TasksDB),
			sqlite.RequestPath(legacy), sqlite.ParentPath(legacy), sqlite.ProjectPath(legacy),
			filepath.Join(l.Home, "cluster-node", "node-journal.db"), filepath.Join(l.Home, "local-controller"),
		} {
			if _, err := os.Lstat(path); err == nil {
				return nil, contract.Error(ports.ErrBindingChanged, nil)
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		if err := os.Mkdir(pending, 0700); err != nil {
			return nil, err
		}
		fresh = true
	}
	if fresh {
		if err := os.MkdirAll(filepath.Dir(l.controllerPath()), 0700); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(l.NodeJournalDB), 0700); err != nil {
			return nil, err
		}
		if err := sqlite.InitializeNode(ctx, l.NodeJournalDB); err != nil {
			return nil, err
		}
	}
	binding, err := l.localBinding(ctx)
	if err != nil {
		return nil, err
	}
	db, _, err := l.localController(binding)
	if err != nil {
		return nil, err
	}
	if fresh {
		if _, err = db.Initialize(ctx); err != nil {
			return nil, err
		}
	}
	if err = db.Open(ctx); err != nil {
		return nil, err
	}
	defer db.Close()
	if !fresh {
		instance, err := l.executionInstance(ctx)
		if err != nil {
			return nil, err
		}
		if instance != binding.Instance {
			return nil, contract.Error(ports.ErrBindingChanged, nil)
		}
		for _, path := range []string{l.RequestsDB, sqlite.ParentPath(l.TasksDB)} {
			if _, err := os.Stat(path); err != nil {
				return nil, err
			}
		}
		return map[string]int{"local": ports.LocalSchemaVersion, "parent": ports.ParentSchemaVersion}, nil
	}
	if err = sqlite.InitializeExecutionLedger(ctx, l.TasksDB, binding.Instance); err != nil {
		return nil, err
	}
	result, err := Maintenance(ctx, l, "initialize", "local")
	if err != nil {
		return nil, err
	}

	if _, err = db.EmbeddedRepositories(ctx, binding, nil); err != nil {
		return nil, err
	}
	return result, os.Remove(pending)
}

func (l Layout) localController(binding ports.NodeBinding) (*sqlite.Controller, string, error) {
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: l.Home}
	// In-process binding only. No listener or bearer token is published.
	token := "in-process-" + string(binding.Instance)
	db, err := sqlite.EmbeddedController(l.controllerPath(), codec, contract.SHA256([]byte(token)), embeddedCapacity)
	if err == nil {
		db.BindProjectBoard(l.TasksDB, LocalProjectControl())
	}
	return db, token, err
}

// requestSession isolates the mutable node, runtime binding and scrubbed
// launcher. One listener can handle admissions and evidence reads concurrently.
func (s *Services) requestSession() *Services {
	session, app, rt := *s, *s.App, *s.Runtime
	if original, ok := s.App.Launcher.(*runtime.Launcher); ok && original != nil {
		launcher := *original
		launcher.Environment = s.LauncherEnvironment()
		app.Launcher = &launcher
	}
	rt.App = &app
	session.App, session.Runtime = &app, &rt
	return &session
}

type LocalController struct {
	Store     *sqlite.Controller
	Service   cluster.Service
	Scheduler cluster.Scheduler
	Node      *cluster.Node
	closeNode func() error
}

func (c *LocalController) Close() error { return c.closeNode() }

// OpenLocalController reopens the controller over its registered inventory.
// Only authenticated local admission can add a repository to that inventory.
func (s *Services) OpenLocalController(ctx context.Context) (*LocalController, error) {
	return s.openLocalController(ctx, nil)
}

func (s *Services) openLocalController(ctx context.Context, repo *ports.Repository) (*LocalController, error) {
	if s.Controller == nil {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	lock, err := (platform.Locks{}).Acquire(ctx, filepath.Join(s.Layout.StateRoot, "local-controller.lock"), true)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	db, token := s.Controller.Session(), s.localToken
	peers := db.EmbeddedPeers()
	cfg := NodeConfig{ID: "local", Capacity: embeddedCapacity, Backend: db, Token: token}
	for _, p := range peers {
		cfg.Boundary.CredentialNames = append(cfg.Boundary.CredentialNames, p.TokenEnv)
	}
	closeNode, err := s.bindNode(ctx, cfg, db, repo)
	if err != nil {
		return nil, err
	}
	local := &LocalController{Store: db, Node: s.Node, closeNode: closeNode}
	owner, err := contract.NewID("controller")
	if err != nil {
		return nil, errors.Join(err, local.Close())
	}
	nodes, grants, err := s.EmbeddedPlacement(s.Node)
	if err != nil {
		return nil, errors.Join(err, local.Close())
	}
	local.Service, local.Scheduler, err = cluster.NewController(db, db, db, nodes, grants, ports.OwnerID(owner), time.Minute, 15*time.Second)
	if err != nil {
		return nil, errors.Join(err, local.Close())
	}
	// Private schedulers reopen the store without a request or listener.
	// Resolve the originating principal on each probe and transfer.
	local.Scheduler.HostCheckGrant = db.ExecutionGranted
	local.Scheduler.Parents.Backend.HostCheckGrant = db.ExecutionGranted
	local.Scheduler.Parents.Engine.Backend = local.Scheduler.Parents.Backend
	if launcher, ok := s.App.Launcher.(*runtime.Launcher); ok {
		ledger := cluster.LocalExecutionBudget(db, s.Node.Binding, cluster.Grants{Authority: db, Principals: grants})
		launcher.EffectAuthority = launchBudget{ledger, s.Local}
	}
	local.Service.LocalSite = s.Node
	local.Service.Wake = s.wakeScheduler
	local.Service.ActionPolicy = s.App.ActionPolicy
	local.Service.ProtectedValues = provider.Secrets(os.Environ(), nil)
	local.Service.Origin = SubmissionOrigin
	local.Service.ParentNoticePolicy = s.Layout.ParentNotificationPolicy
	return local, nil
}

// EmbeddedPlacement freezes dispatch and authorization from the same
// open policy. Binding enrollment and subsequent leases remain store-owned.
func (s *Services) EmbeddedPlacement(node *cluster.Node) (ports.NodeRPC, map[ports.PrincipalID]cluster.PrincipalGrant, error) {
	db := s.Controller
	if db == nil || node == nil || node.Binding.Cluster != db.Cluster || node.Binding.Node != "local" || node.Binding.Instance == "" {
		return nil, nil, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	peers := db.EmbeddedPeers()
	grants := embeddedOwnerGrant(node.Binding.Node, node.Repositories, peers)
	endpoints := map[ports.NodeID]cluster.NodeEndpoint{}
	for id, peer := range peers {
		// An absent credential is an unavailable endpoint. It cannot
		// prevent dispatch on other nodes or select another placement.
		if token := peerToken(peer); token != "" {
			endpoints[id] = cluster.NodeEndpoint{URL: peer.URL, Token: token}
		}
	}
	var nodes ports.NodeRPC = node
	if len(peers) > 0 {
		nodes = cluster.RPCClient{Cluster: db.Cluster, Local: node, Endpoints: endpoints}
	}
	return nodes, grants, nil
}

func embeddedOwnerGrant(local ports.NodeID, repositories map[ports.RepoAlias]ports.Repository, peers map[ports.NodeID]sqlite.EmbeddedPeer) map[ports.PrincipalID]cluster.PrincipalGrant {
	allowed := map[ports.RepoAlias]bool{}
	for alias := range repositories {
		allowed[alias] = true
	}
	repos := map[ports.NodeID]map[ports.RepoAlias]bool{local: allowed}
	for id, peer := range peers {
		repos[id] = map[ports.RepoAlias]bool{}
		for _, alias := range peer.Grants {
			repos[id][alias] = true
		}
	}
	scopes := map[ports.Scope]bool{}
	for _, scope := range sqlite.EmbeddedScopes() {
		scopes[scope] = true
	}
	return map[ports.PrincipalID]cluster.PrincipalGrant{"@local": {Scopes: scopes, Repositories: repos}}
}

func (s *Services) submitEmbedded(ctx context.Context, caller ports.Caller, req ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	var empty ports.SubmissionReceipt
	if caller != auth.LocalCaller() {
		return empty, contract.Error(ports.ErrForbidden, nil)
	}
	if (req.RetryFrom != nil || req.After != "") && req.Node != nil {
		return empty, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if req.LocalRepoPath != "" && req.RepoAlias != "" {
		return empty, contract.Error(ports.ErrInvalidRepo, nil)
	}
	if req.Key != nil && !contract.ValidRequestKey(string(*req.Key)) {
		return empty, contract.Error(ports.ErrUsage, nil)
	}
	if req.Key == nil {
		id, err := contract.NewID("request")
		if err != nil {
			return empty, err
		}
		req.Key = new(ports.RequestKey(id))
	}
	if s.App.RejectMaterial != nil && s.App.RejectMaterial(req.RawSpec) {
		return empty, contract.Error(ports.ErrInvalidSpec, nil)
	}
	// Parse placement before resolving a host repository. A delegated graph
	// can be entirely remote. Its source directory is CLI metadata only.
	parent, err := contract.IsParentSpec(req.RawSpec)
	if err != nil {
		return empty, err
	}
	if parent {
		if req.After != "" || req.RetryFrom != nil {
			return empty, contract.Error(ports.ErrUsage, nil)
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(req.RawSpec, &fields) != nil {
			return empty, contract.Error(ports.ErrInvalidSpec, nil)
		}
		_, integration := fields["integration_node_id"]
		_, final := fields["final_node_id"]
		if integration || final {
			return s.submitPlacedGraph(ctx, caller, req, fields)
		}
	}
	// Named placements and distributed graphs must use the authenticated
	// alias-only admission path. Never forward a host path to another site.
	if req.Node != nil {
		if req.ExpectedRepository != nil || req.SpecDirectory != "" || req.LocalRepoPath != "" || req.Foreground {
			return empty, contract.Error(ports.ErrUsage, nil)
		}
		cp, err := s.OpenLocalController(ctx)
		if err != nil {
			return empty, err
		}
		caller.Authority = ports.ClusterAuthority
		result, err := cp.Service.Submit(ctx, caller, req)
		if err = errors.Join(err, cp.Close()); err == nil {
			err = s.wakeScheduler(ctx, result.Task.ID)
		}
		return result, err
	}
	repo, err := s.App.LocalRepository(ctx, caller, req.SpecSource)
	if err != nil {
		return empty, err
	}
	if req.ExpectedRepository != nil && *req.ExpectedRepository != repo {
		return empty, contract.Error(ports.ErrBindingChanged, nil)
	}
	if repo.Root == "" {
		if req.After != "" || req.RetryFrom != nil {
			return empty, contract.Error(ports.ErrUsage, nil)
		}
		digest, err := contract.Digest([]any{"local-workspace", caller.Principal, *req.Key})
		if err != nil {
			return empty, err
		}
		repo = contract.WorkspaceRepository(s.App.WorkspaceDir, caller.Principal, ports.TaskID("task-"+digest[:32]))
	}
	if contract.IsWorkspace(s.App.WorkspaceDir, repo) {
		if _, _, err := s.App.WorkspaceSpec(req.SpecSource, repo); err != nil {
			return empty, err
		}
	}
	if repo.Alias == "" {
		// Only a local operator can resolve an arbitrary path. The controller
		// receives an opaque, immutable alias for later lease reconciliation.
		repo.Alias = opaqueLocalAlias(repo)
	}
	if req.ExpectedRepository != nil {
		req.ExpectedRepository = &repo
	}
	req.RepoAlias = repo.Alias
	if req.LocalRepoPath != "" {
		req.LocalRepoPath = repo.Root
	}
	cp, err := s.openLocalController(ctx, &repo)
	if err != nil {
		return empty, err
	}
	caller.Authority = ports.ClusterAuthority
	result, err := cp.Service.SubmitLocal(ctx, caller, req, cp.Node)
	if req.After != "" {
		if err = errors.Join(err, cp.Close()); err != nil {
			return result, err
		}
		if err = s.Controller.ScheduleFollowup(ctx, result.Task.ID); err == nil {
			err = s.wakeScheduler(ctx, result.Task.ID)
		}
		return result, err
	}
	return s.scheduleSubmission(ctx, cp, result, err, req.Foreground)
}

func (s *Services) scheduleSubmission(ctx context.Context, cp *LocalController, result ports.SubmissionReceipt, err error, foreground bool) (ports.SubmissionReceipt, error) {
	if err = errors.Join(err, cp.Close()); err != nil {
		return result, err
	}
	if result.Task.Kind == ports.ParentTask {
		err = s.wakeScheduler(ctx, result.Task.ID)
		return result, err
	}
	return s.dispatch(ctx, result, foreground)
}

const EmbeddedSchedulerArgument = "__embedded-scheduler"

// Replays only need a process when a durable command or observation
// is still outstanding. A concurrent admission sends its own wakeup.
func (s *Services) wakeScheduler(ctx context.Context, id ports.TaskID) error {
	active, err := s.Controller.HasWork(ctx, id)
	if err != nil || !active {
		return err
	}
	_, err = s.startScheduler(id)
	return err
}

// Start before dispatch so even failure before the executor claims
// the launch can be observed. Only the scheduler may issue a command.
func (s *Services) startScheduler(id ports.TaskID) (<-chan error, error) {
	launcher, ok := s.App.Launcher.(*runtime.Launcher)
	if !ok || launcher == nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	cmd := exec.Command(launcher.Executable, EmbeddedSchedulerArgument, string(id))
	cmd.Env = s.LauncherEnvironment()
	// This child is a controller. The execution launcher keeps its own
	// credential-filtered environment.
	for _, p := range s.Controller.EmbeddedPeers() {
		if token := peerToken(p); token != "" {
			cmd.Env = append(cmd.Env, p.TokenEnv+"="+token)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return done, nil
}

func (s *Services) ServeEmbeddedScheduler(ctx context.Context, id ports.TaskID) error {
	if s.Controller == nil || !contract.ValidID(string(id), "task") {
		return contract.Error(ports.ErrUsage, nil)
	}
	_, err := s.driveEmbedded(ctx, id)
	return err
}

// Reopen on inventory changes and renew the observation of long-lived sites.
// Every tick still claims a controller lease and reconciles the node journal.
func (s *Services) driveEmbedded(ctx context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	lock, err := (platform.Locks{}).Acquire(ctx, filepath.Join(filepath.Dir(s.Layout.controllerPath()), string(id)+".scheduler.lock"), true)
	if err != nil {
		return ports.ClusterTask{}, err
	}
	defer lock.Release()
	for {
		task, err := s.driveEnrolled(ctx, id)
		// A release can report the policy fence after an RPC already failed.
		// Inspect the session itself rather than the first cause in a join.
		if err == nil || !ports.Is(s.Controller.CheckSession(ctx), ports.ErrBindingChanged) {
			return task, err
		}
		if err = s.reloadEnrollment(ctx); err != nil {
			return task, err
		}
	}
}

// Used only after the private driver or daemon has drained the old node.
// Open checks the original installation and pinned local execution identity.
func (s *Services) reloadEnrollment(ctx context.Context) error {
	binding, err := s.Layout.localBinding(ctx)
	if err != nil {
		return err
	}
	db, token, err := s.Layout.localController(binding)
	if err != nil {
		return err
	}
	if err = db.Open(ctx); err != nil {
		return err
	}
	db.BindLocalExecution(s.Local, binding.Instance, Version)
	prior := s.Controller
	s.Controller, s.localToken = db, token
	return prior.Close()
}

func (s *Services) driveEnrolled(ctx context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	_, err := s.Controller.Parent(ctx, id)
	workflow := err == nil
	if !workflow && !ports.Is(err, ports.ErrNotFound) {
		return ports.ClusterTask{}, err
	}
	var cp *LocalController
	defer func() {
		if cp != nil {
			// A private scheduler can settle a question or a manual gate and
			// exit before the next periodic sample. Publish node evidence on
			// that same binding. A telemetry failure cannot undo a settlement.
			if ctx.Err() == nil {
				_ = cp.Node.RecordHeartbeat(ctx, cp.Store)
			}
			cp.Close()
		}
	}()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var refresh time.Time
	for {
		var task ports.ClusterTask
		if !workflow {
			task, err = s.Controller.ClusterTask(ctx, id)
			if err != nil {
				return task, err
			}
			active, err := s.Controller.TaskActive(ctx, id)
			if err != nil || !active {
				return task, err
			}
		}
		if cp == nil || time.Now().After(refresh) {
			if cp != nil {
				cp.Close()
			}
			cp, err = s.OpenLocalController(ctx)
			if err != nil {
				return task, err
			}
			// Desktop services may be driven solely by these short-lived
			// schedulers. Keep the active execution sample current even when
			// there is no API listener or observer running.
			_ = cp.Node.RecordHeartbeat(ctx, cp.Store)
			refresh = time.Now().Add(30 * time.Second)
		}
		if workflow {
			var active bool
			active, err = cp.Scheduler.Parents.TickParent(ctx, id)
			if err == nil && !active {
				return task, nil
			}
		} else {
			_, err = cp.Scheduler.TickTask(ctx, id)
		}
		if err != nil && !ports.Is(err, ports.ErrNodeUnavailable) && !ports.Is(err, ports.ErrNodeTimeout) && !ports.Is(err, ports.ErrBusy) && !ports.Is(err, ports.ErrLeaseLost) && !ports.Is(err, ports.ErrStaleRequest) && !ports.Is(err, ports.ErrBindingChanged) {
			return task, err
		}
		if ports.Is(err, ports.ErrBindingChanged) {
			if check := s.Controller.CheckSession(ctx); check != nil {
				return task, check
			}
			refresh = time.Time{}
		}
		select {
		case <-ctx.Done():
			return task, ctx.Err()
		case <-ticker.C:
		}
	}
}

// Never infer an executor exit from the submitting CLI's disappearance.
// The retained launch token and exact PID/birth evidence fence settlement.
func (s *Services) reconcileExecutor(ctx context.Context, t ports.ClusterTask) error {
	run, _, err := s.Local.RuntimeRun(ctx, t.Placement.LocalTaskID)
	if ports.Is(err, ports.ErrNotFound) {
		return nil
	}
	if err != nil || run == nil || run.Executor == nil || run.State != ports.RunRunning || run.Launch == nil || run.Launch.Claimed || run.Launch.Receipt.State != "" {
		return err
	}
	// The ledger rechecks the identity and process group while holding the
	// write transaction. A live or inconclusive witness preserves the run.
	err = s.Local.SettleUnclaimedExecutorExit(ctx, *run)
	if ports.Is(err, ports.ErrCleanupBlocked) || ports.Is(err, ports.ErrBusy) {
		return nil
	}
	return err
}

func (s *Services) dispatch(ctx context.Context, r ports.SubmissionReceipt, foreground bool) (ports.SubmissionReceipt, error) {
	task, err := s.Controller.ClusterTask(ctx, r.Task.ID)
	if err != nil {
		return r, err
	}
	if foreground {
		task, err = s.driveEmbedded(ctx, r.Task.ID)
		if err != nil {
			return r, err
		}
	}
	var done <-chan error
	if !foreground {
		active, e := s.Controller.TaskActive(ctx, r.Task.ID)
		if e != nil {
			return r, e
		}
		if active {
			done, err = s.startScheduler(r.Task.ID)
		}
		if err != nil {
			return r, err
		}
	}
	var cursor *int64
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if r.RunID == nil {
			history, err := s.Controller.CommandHistory(ctx, r.Task.ID, ports.InputPage{Cursor: cursor})
			if err != nil {
				return r, err
			}
			for _, cmd := range history.Items {
				if r.Command == nil {
					return r, contract.Error(ports.ErrInvalidEvidence, &r.Task.ID)
				}
				if cmd.ID != *r.Command {
					cursor = new(cmd.Sequence)
					continue
				}
				var receipt struct {
					Data struct {
						Run *ports.RunID `json:"run_id"`
					} `json:"data"`
					Error *ports.APIError `json:"error"`
				}
				if cmd.State == ports.CommandSuperseded {
					return r, contract.Error(ports.ErrStopped, &r.Task.ID)
				}
				if cmd.State == ports.CommandFailed || cmd.State == ports.CommandAcknowledged {
					if json.Unmarshal(cmd.Result, &receipt) != nil {
						return r, contract.Error(ports.ErrInvalidEvidence, &r.Task.ID)
					}
					if receipt.Error != nil {
						return r, receipt.Error
					}
					if cmd.State != ports.CommandAcknowledged {
						return r, contract.Error(ports.ErrInvalidEvidence, &r.Task.ID)
					}
					r.RunID = receipt.Data.Run
					if r.RunID == nil {
						return r, contract.Error(ports.ErrInvalidEvidence, &r.Task.ID)
					}
				}
				break
			}
			if r.RunID == nil && history.NextCursor != nil && ports.Equal(history.NextCursor, cursor) {
				continue
			}
		}

		if r.RunID != nil {
			r.Detail, err = contract.Encode(map[string]any{"dispatch": "started", "run_id": *r.RunID})
			if foreground {
				// The submission receipt identifies the original launch.
				// Wait on a continuation only when its retained handoff
				// names that exact run as the origin.
				run := *r.RunID
				var snapshot struct {
					Handoff *ports.HostCheckGuidance `json:"host_check_guidance"`
				}
				if task.Snapshot != nil && json.Unmarshal(task.Snapshot.Document, &snapshot) == nil {
					if h := snapshot.Handoff; h != nil && ports.Equal(h.OriginRun, r.RunID) && h.Run != nil {
						run = *h.Run
					}
				}
				r.Detail, err = s.App.AwaitRun(ctx, run)
			}
			return r, err
		}
		if !task.Placement.Reserved {
			if task.Fault != nil {
				return r, contract.Error(*task.Fault, &r.Task.ID)
			}
			return r, contract.Error(ports.ErrInvalidEvidence, &r.Task.ID)
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case exited := <-done:
			if exited != nil {
				return r, errors.Join(contract.Error(ports.ErrLaunchFailed, &r.Task.ID), exited)
			}
			done = nil
		case <-ticker.C:
		}
		task, err = s.Controller.ClusterTask(ctx, r.Task.ID)
		if err != nil {
			return r, err
		}
	}
}

func (l Layout) localBinding(ctx context.Context) (ports.NodeBinding, error) {
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: l.Home}
	journal, err := sqlite.OpenNode(ctx, l.NodeJournalDB, codec, false)
	if err != nil {
		return ports.NodeBinding{}, err
	}
	binding, err := journal.BindNode(ctx, "local", "local")
	if err = errors.Join(err, journal.Close()); err != nil {
		return ports.NodeBinding{}, err
	}

	return binding, nil
}

var embeddedSecretName = regexp.MustCompile("^(?:" + credential.ClusterSecretEnvNamePattern + ")$")

func peerToken(p sqlite.EmbeddedPeer) string {
	if !embeddedSecretName.MatchString(p.TokenEnv) {
		return ""
	}
	u, err := url.Parse(p.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.Scheme != "https" || u.Path != "" && u.Path != "/" {
		return ""
	}
	token := os.Getenv(p.TokenEnv)
	if len(token) < 32 || len(token) > 4096 || contract.SHA256([]byte(token)) != p.TokenSHA ||
		strings.IndexFunc(token, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return ""
	}
	return token
}

// ConfigureExecutionNodes is the trusted host enrollment boundary. A
// successful policy change fences this handle. Reopen before serving RPC.
func (s *Services) ConfigureExecutionNodes(ctx context.Context, expected ports.SHA256, peers map[ports.NodeID]sqlite.EmbeddedPeer) error {
	if s.Controller == nil {
		return contract.Error(ports.ErrClusterUnavailable, nil)
	}
	prior := s.Controller.EmbeddedPeers()
	for id, p := range peers {
		old, exists := prior[id]
		if exists && old.URL == p.URL && old.TokenEnv == p.TokenEnv && old.TokenSHA == p.TokenSHA {
			continue
		}
		if peerToken(p) == "" {
			return contract.Error(ports.ErrInvalidServerConfig, nil)
		}
	}
	return s.Controller.ConfigureEmbeddedPeers(ctx, expected, peers)
}

// EmbeddedProxy exposes only enrolled remote nodes on the existing
// authenticated node-authority handler. Local execution needs no listener.
func (s *Services) EmbeddedProxy(hosts map[string]bool) (*cluster.NodeProxyHandler, error) {
	return s.ExecutionProxy(func() (map[string]bool, int64) { return hosts, 0 })
}

// ExecutionProxy tracks the live HTTP boundary while pinning node tokens to
// the same membership generation as the controller's lease verifier.
func (s *Services) ExecutionProxy(policy func() (map[string]bool, int64)) (*cluster.NodeProxyHandler, error) {
	if s.Controller == nil {
		return nil, contract.Error(ports.ErrClusterUnavailable, nil)
	}
	tokens := map[ports.NodeID]string{}
	for id, p := range s.Controller.EmbeddedPeers() {
		token := peerToken(p)
		if token == "" {
			return nil, contract.Error(ports.ErrInvalidServerConfig, nil)
		}
		tokens[id] = token
	}
	return cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{Backend: s.Controller, PolicySource: policy, NodeTokens: tokens})
}

func usesLocalSite(placement ports.ParentDefinition) bool {
	if *placement.Integration == "local" || *placement.FinalExecution == "local" {
		return true
	}
	return slices.ContainsFunc(placement.Children, func(child ports.ChildDefinition) bool {
		return *child.Execution == "local"
	})
}

// The trusted CLI has already read and bounded the document. Parse the
// alias-only grammar (including children) before discarding the file origin.
// Each selected node will independently freeze its own repository and base.
func (s *Services) submitPlacedGraph(ctx context.Context, caller ports.Caller, req ports.SubmitRequest, fields map[string]json.RawMessage) (ports.SubmissionReceipt, error) {
	var empty ports.SubmissionReceipt
	if req.Node != nil || req.Foreground || req.ExpectedRepository != nil {
		return empty, contract.Error(ports.ErrUsage, nil)
	}
	var label string
	if json.Unmarshal(fields["repo"], &label) != nil || !contract.ValidAlias(label) ||
		req.RepoAlias != "" && req.RepoAlias != ports.RepoAlias(label) {
		return empty, contract.Error(ports.ErrInvalidRepo, nil)
	}
	req.RepoAlias = ports.RepoAlias(label)
	placement, err := contract.ClusterParentPlacement(req.SpecSource)
	if err != nil {
		return empty, err
	}
	here := usesLocalSite(placement)
	var enroll *ports.Repository
	if here {
		source := req.SpecSource
		if source.LocalRepoPath != "" {
			source.RepoAlias = ""
		}
		repo, err := s.App.LocalRepository(ctx, caller, source)
		if err != nil {
			return empty, err
		}
		repo.Alias = req.RepoAlias
		enroll = &repo
	} else if req.LocalRepoPath != "" {
		return empty, contract.Error(ports.ErrInvalidRepo, nil)
	}
	req.SpecDirectory, req.LocalRepoPath = "", ""
	cp, err := s.openLocalController(ctx, enroll)
	if err != nil {
		return empty, err
	}
	caller.Authority = ports.ClusterAuthority
	result, err := cp.Service.Submit(ctx, caller, req)
	return s.scheduleSubmission(ctx, cp, result, err, false)
}
