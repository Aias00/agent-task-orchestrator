package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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
		for _, path := range []string{l.NodeJournalDB, l.RequestsDB, sqlite.ParentPath(l.TasksDB)} {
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
	return db, token, err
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
	db, token := s.Controller, s.localToken
	closeNode, err := s.bindNode(ctx, NodeConfig{ID: "local", Capacity: embeddedCapacity, Backend: db, Token: token}, db, repo)
	if err != nil {
		return nil, err
	}
	local := &LocalController{Store: db, Node: s.Node, closeNode: closeNode}
	allowed := map[ports.RepoAlias]bool{}
	for alias := range s.Node.Repositories {
		allowed[alias] = true
	}
	grants := map[ports.PrincipalID]cluster.PrincipalGrant{"@local": {
		Scopes:       map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeHuman: true, ports.ScopeMaintain: true},
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{s.Node.Binding.Node: allowed},
	}}
	owner, err := contract.NewID("controller")
	if err != nil {
		return nil, errors.Join(err, local.Close())
	}
	local.Service, local.Scheduler, err = cluster.NewController(db, db, db, s.Node, grants, ports.OwnerID(owner), time.Minute, 15*time.Second)
	if err != nil {
		return nil, errors.Join(err, local.Close())
	}
	local.Service.ActionPolicy = s.App.ActionPolicy
	local.Service.ProtectedValues = provider.Secrets(os.Environ(), nil)
	local.Service.Origin = SubmissionOrigin
	local.Service.ParentNoticePolicy = s.Layout.ParentNotificationPolicy
	return local, nil
}

func (s *Services) submitEmbedded(ctx context.Context, caller ports.Caller, req ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	var empty ports.SubmissionReceipt
	if caller != auth.LocalCaller() || req.Node != nil {
		return empty, contract.Error(ports.ErrForbidden, nil)
	}
	if req.RetryFrom != nil || req.After != "" {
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
	repo, err := s.App.LocalRepository(ctx, caller, req.SpecSource)
	if err != nil {
		return empty, err
	}
	if req.ExpectedRepository != nil && *req.ExpectedRepository != repo {
		return empty, contract.Error(ports.ErrBindingChanged, nil)
	}
	if repo.Root == "" {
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
		repo.Alias = ports.RepoAlias("repo-" + contract.SHA256([]byte(repo.Root))[:24])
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
	if err != nil {
		return result, errors.Join(err, cp.Close())
	}
	if result.Command == nil {
		_, err := cp.Scheduler.Parents.Tick(ctx)
		return result, errors.Join(err, cp.Close())
	}
	if err = cp.Close(); err != nil {
		return result, err
	}
	return s.dispatch(ctx, result, req.Foreground)
}

const EmbeddedSchedulerArgument = "__embedded-scheduler"

// A private CLI child owns the scheduler until this reservation is settled.
// Start it before dispatch, so even failure before the executor claims its
// launch can be observed. Only the existing scheduler may issue a command.
func (s *Services) startScheduler(id ports.TaskID) (<-chan error, error) {
	launcher, ok := s.App.Launcher.(*runtime.Launcher)
	if !ok || launcher == nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	cmd := exec.Command(launcher.Executable, EmbeddedSchedulerArgument, string(id))
	cmd.Env = s.LauncherEnvironment()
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
	var cp *LocalController
	defer func() {
		if cp != nil {
			cp.Close()
		}
	}()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var refresh time.Time
	for {
		task, err := s.Controller.ClusterTask(ctx, id)
		if err != nil || !task.Placement.Reserved {
			return task, err
		}
		if cp == nil || time.Now().After(refresh) {
			if cp != nil {
				cp.Close()
			}
			cp, err = s.OpenLocalController(ctx)
			if err != nil {
				return task, err
			}
			refresh = time.Now().Add(30 * time.Second)
		}
		_, err = cp.Scheduler.TickTask(ctx, id)
		if err != nil && !ports.Is(err, ports.ErrBusy) && !ports.Is(err, ports.ErrLeaseLost) && !ports.Is(err, ports.ErrBindingChanged) {
			return task, err
		}
		if ports.Is(err, ports.ErrBindingChanged) {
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
	if !foreground && task.Placement.Reserved {
		done, err = s.startScheduler(r.Task.ID)
		if err != nil {
			return r, err
		}
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if r.RunID == nil {
			history, err := s.Controller.CommandHistory(ctx, r.Task.ID, ports.InputPage{})
			if err != nil {
				return r, err
			}
			for _, cmd := range history.Items {
				if cmd.ID != *r.Command {
					continue
				}
				var receipt struct {
					Data struct {
						Run *ports.RunID `json:"run_id"`
					} `json:"data"`
					Error *ports.APIError `json:"error"`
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
