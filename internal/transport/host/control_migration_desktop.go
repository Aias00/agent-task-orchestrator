package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

const migrationExecutionRootFile = "migration-execution-root.json"

// Checkout and evidence paths are saved in older receipts. Keep their original
// directory binding during cutover, including workspaces keyed by the owner.
func migrationExecutionLayout(l Layout) (Layout, error) {
	var executionSHA ports.SHA256
	if filepath.Base(l.Home) == "data" && l.Embedded() {
		manifest, err := platform.ReadRegularFile(filepath.Join(filepath.Dir(l.Home), controlMigrationManifest), 64<<20)
		if err == nil {
			var saved struct {
				State        string       `json:"state"`
				ExecutionSHA ports.SHA256 `json:"execution_root_sha256"`
			}
			if json.Unmarshal(manifest, &saved) != nil || saved.State != "ready" || !contract.ValidSHA(saved.ExecutionSHA) {
				return l, contract.Error(ports.ErrBindingChanged, nil)
			}
			executionSHA = saved.ExecutionSHA
		} else if !errors.Is(err, os.ErrNotExist) {
			return l, contract.Error(ports.ErrBindingChanged, nil)
		}
	}
	f, err := openOwnedSettings(filepath.Join(l.StateRoot, migrationExecutionRootFile))
	if errors.Is(err, os.ErrNotExist) && executionSHA == "" {
		return l, nil
	}
	if err != nil {
		return l, contract.Error(ports.ErrBindingChanged, nil)
	}
	defer f.Close()
	raw, err := platform.ReadRegular(f, 16<<10)
	var root string
	if err != nil || json.Unmarshal(raw, &root) != nil || !normalizedMigrationPath(root) || migrationPathsOverlap(root, l.StateRoot) || !l.Embedded() {
		return l, contract.Error(ports.ErrBindingChanged, nil)
	}
	if executionSHA != "" && contract.SHA256([]byte(root)) != executionSHA {
		return l, contract.Error(ports.ErrBindingChanged, nil)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return l, contract.Error(ports.ErrBindingChanged, nil)
	}
	l.executionRoot = root
	l.WorktreesDir = filepath.Join(root, "worktrees")
	l.ArtifactsDir = filepath.Join(root, "artifacts")
	l.RuntimeRoot = filepath.Join(root, "runtime")
	return l, nil
}

func (l Layout) workspaceDirectory(root string) string {
	if l.executionRoot != "" {
		return filepath.Join(l.executionRoot, "task-workspaces")
	}
	return filepath.Join(root, "task-workspaces")
}

func (j *migrationJob) migrateDesktop(ctx context.Context, root string) error {
	s := j.plan.Source
	l := layoutForHome(filepath.Join(root, "data"))
	if err := j.copyMigrationHome(ctx, s.ID, l); err != nil {
		return err
	}
	if err := sqlite.InitializeNode(ctx, l.NodeJournalDB); err != nil {
		return err
	}
	binding, err := l.localBinding(ctx)
	if err != nil {
		return err
	}
	if err := sqlite.EnrollMigratedLedger(ctx, l.TasksDB, binding.Instance); err != nil {
		return err
	}
	if j.sourceFile(s.ID+"/requests") == "" {
		if err := sqlite.InitializeRequests(ctx, l.RequestsDB); err != nil {
			return err
		}
	}
	if j.sourceFile(s.ID+"/workflows") == "" {
		if err := sqlite.InitializeParents(ctx, l.TasksDB); err != nil {
			return err
		}
	} else if err := sqlite.MigrateParents(ctx, l.TasksDB, false); err != nil {
		return err
	}
	codec := contract.Codec{ATOHome: l.Home}
	db, _, err := l.localController(binding)
	if err != nil {
		return err
	}
	if _, err := db.Initialize(ctx); err != nil {
		return err
	}
	if err := db.Open(ctx); err != nil {
		return err
	}
	defer db.Close()
	if err := writeMigrationJSON(filepath.Join(l.StateRoot, migrationExecutionRootFile), j.execution); err != nil {
		return err
	}
	l, err = migrationExecutionLayout(l)
	if err != nil {
		return err
	}
	store, err := sqlite.OpenLocal(ctx, l.TasksDB, codec, binding.Instance, false)
	if err != nil {
		return err
	}
	defer store.Close()
	parents, err := sqlite.OpenParents(ctx, l.TasksDB, codec, false)
	if err != nil {
		return err
	}
	defer parents.Close()
	if err := db.ImportMigratedWorkflows(ctx, parents, binding, opaqueLocalAlias); err != nil {
		return err
	}
	inputs, err := store.MigrationLocalTasks(ctx)
	if err != nil {
		return err
	}
	owners, err := sqlite.MigrationLocalOwners(ctx, l.RequestsDB)
	if err != nil {
		return err
	}
	git := taskRepository(l, l.StateRoot, true, codec, store)
	app := &application.Local{Rows: store, Material: store, WorkspaceDir: l.workspaceDirectory(l.StateRoot), NodeStore: true}
	host := &RuntimeHost{App: app, Queries: &LocalQueries{App: app, Store: store, Git: git, Layout: l, Runtime: l.RuntimeRoot}, Embedded: true, Node: &binding}
	runtime := cluster.LocalNodeRuntime{Host: host, Store: store, Git: git, WorkspaceDir: app.WorkspaceDir}

	var rows []sqlite.MigrationStandalone
	for _, in := range inputs {
		if in.Row.Summary.Task.Kind != ports.StandaloneTask {
			continue
		}
		t, err := makeMigratedStandalone(in, owners, app.WorkspaceDir, binding)
		if err != nil {
			return err
		}
		if _, err := db.EmbeddedRepositories(ctx, binding, &t.Task.Repository); err != nil {
			return err
		}
		rows = append(rows, sqlite.MigrationStandalone{Task: t, Inputs: in.Input, FailureMuted: in.FailureMuted})
	}
	if err := store.BindMigratedExecution(ctx, rows); err != nil {
		return err
	}
	for i := range rows {
		t := &rows[i].Task
		view, err := runtime.InspectStandalone(ctx, *t)
		if err != nil {
			return err
		}
		t.Snapshot = &view
		t.ObservedAt = t.Lifecycle.UpdatedAt
	}
	if err := db.ImportMigratedStandalone(ctx, rows); err != nil {
		return err
	}
	if err := sqlite.CopyMigrationNotificationRoutes(ctx, db.Path, l.TasksDB); err != nil {
		return err
	}
	if err := sqlite.ImportMigrationIndexes(ctx, db.Path, l.TasksDB, sqlite.ParentPath(l.TasksDB), l.RequestsDB); err != nil {
		return err
	}
	return sqlite.WriteMigrationLinks(ctx, db.Path, j.links())
}

func makeMigratedStandalone(in sqlite.MigrationLocalTask, owners map[ports.TaskID]ports.PrincipalID,
	workspace string, binding ports.NodeBinding) (ports.ClusterTask, error) {
	row := in.Row
	task := row.Summary.Task
	owner := migrationLocalOwner(row.Origin.Kind, owners[task.ID])
	if owner == "" {
		return ports.ClusterTask{}, contract.Error(ports.ErrBindingChanged, &task.ID)
	}
	if contract.IsWorkspace(workspace, task.Repository) && contract.WorkspaceRepository(workspace, owner, task.ID).Root != task.Repository.Root {
		return ports.ClusterTask{}, contract.Error(ports.ErrBindingChanged, &task.ID)
	}
	repo := task.Repository
	repo.Alias = opaqueLocalAlias(repo)
	task.Repository, row.Spec.Repo = repo, repo
	task.Owner, task.Node = owner, &binding
	task.LocalTaskID = new(task.ID)
	t := ports.ClusterTask{
		Lifecycle: in.Times, Task: task, Placement: ports.Placement{Node: binding, Repo: repo.Alias, LocalTaskID: task.ID},
		Spec: row.Spec, RawSpec: row.Spec.Document, Status: row.Summary.State, Desired: "run", Version: 1,
		Fault: row.Summary.Blocker, MigratedHistory: true,
	}
	if row.Stop {
		t.Desired = "stop"
	}
	return t, nil
}

func migrationLocalOwner(origin string, attributed ports.PrincipalID) ports.PrincipalID {
	if attributed != "" {
		return attributed
	}
	switch origin {
	case "", "cli", "shell", "codex", "cursor", "agy":
		return "@local"
	default:
		return ""
	}
}
