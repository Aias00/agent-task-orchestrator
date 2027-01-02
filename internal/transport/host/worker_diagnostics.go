package host

import (
	"context"
	"os"
	"os/exec"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

// WorkerDoctor is the local operator surface. Filesystem discovery is available
// without executing discovered CLIs. Version probing opts into the existing
// Worker identity and protocol checks before measuring the selected CLI.
func WorkerDoctor(ctx context.Context, layout Layout, versions bool) (ports.DoctorReport, error) {
	cfg, err := readSettings(layout)
	if err != nil {
		return ports.DoctorReport{}, err
	}
	adapter := providerAdapter(layout, cfg)
	report, err := adapter.Diagnose(ctx, ports.DoctorRequest{ProbeVersions: versions, InspectOnly: !versions})
	if err != nil {
		return report, err
	}
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
	repository := contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_repository")
	if os.Getenv("ATO_REPO_ROOT") != "" {
		repos, err := repositoriesFromEnv(ctx, codec)
		state, next := ports.WorkerPassed, "none"
		for _, repo := range repos {
			if err == nil {
				err = (&gitops.Repository{}).VerifyRepository(ctx, repo)
			}
		}
		if err != nil || len(repos) == 0 {
			state, next = ports.WorkerFailedState, "check_repository"
		}
		repository = contract.WorkerFact(state, ports.WorkerRepositorySource, time.Now(), next)
	}
	report.RepositoryAccess = &repository
	report.WorktreeStorage = worktreeStorageFact(layout, cfg.WorktreeStorage)
	if _, err := os.Stat(layout.TasksDB); err == nil && !nodeJournalExists(layout.NodeJournalDB) {
		if store, err := sqlite.OpenLocal(ctx, layout.TasksDB, codec, "local", true); err == nil {
			readCtx, cancel := context.WithTimeout(ctx, time.Second)
			report.WorkerReceipts, _ = store.WorkerDiagnosticReceipts(readCtx, nil, nil)
			cancel()
			store.Close()
		}
	}
	public := record.PublicCapabilities(report, ports.NodeBinding{})
	for i, diagnostic := range report.Diagnostics {
		public.Diagnostics[i].Detail = diagnostic.MissingCodexComponent
	}
	report = public
	now := time.Now()
	for i := range report.WorkerReceipts {
		report.WorkerReceipts[i].Fact = contract.WorkerFactAt(report.WorkerReceipts[i].Fact, now)
	}
	return report, ctx.Err()
}

func worktreeStorageFact(layout Layout, configured gitops.WorktreeStorage) *ports.WorkerDiagnosticFact {
	if configured == (gitops.WorktreeStorage{}) {
		return nil
	}
	storage := localWorktreeStorage(layout.StateRoot)
	target, err := storage.Current()
	state, next := ports.WorkerPassed, "none"
	if err != nil || target != configured || storage.Status(target) != nil {
		state, next = ports.WorkerFailedState, "check_storage"
	}
	fact := contract.WorkerFact(state, ports.WorkerStorageSource, time.Now(), next)
	return &fact
}

// Node worktrees use the service layout. Inspect the directory without
// creating worktrees or testing writes on a repository volume.
func nodeWorktreeStorageFact(layout Layout) *ports.WorkerDiagnosticFact {
	state, next := ports.WorkerPassed, "none"
	root, err := os.OpenRoot(layout.WorktreesDir)
	switch {
	case err == nil:
		root.Close()
	case os.IsNotExist(err):
		state, next = ports.WorkerNotChecked, "check_storage"
		if parent, err := os.OpenRoot(layout.StateRoot); err != nil {
			state = ports.WorkerFailedState
		} else {
			parent.Close()
		}
	default:
		state, next = ports.WorkerFailedState, "check_storage"
	}
	fact := contract.WorkerFact(state, ports.WorkerStorageSource, time.Now(), next)
	return &fact
}

// PreviewPreflight gathers strictly read-only pre-dispatch environment facts
// for local task validation previews. It never reads credentials, triggers
// logins, invokes model APIs, or executes candidate worker CLIs.
func PreviewPreflight(ctx context.Context, layout Layout, store *sqlite.Local, req ports.PreflightPreviewRequest) (*ports.PreflightSummary, error) {
	cfg, err := readSettings(layout)
	if err != nil {
		return nil, err
	}
	adapter := providerAdapter(layout, cfg)
	report, err := adapter.Diagnose(ctx, ports.DoctorRequest{InspectOnly: true, ProbeVersions: false})
	if err != nil {
		return nil, err
	}
	now := time.Now()
	storage := worktreeStorageFact(layout, cfg.WorktreeStorage)
	if storage == nil {
		storage = nodeWorktreeStorageFact(layout)
	}
	report.WorktreeStorage = storage
	if store != nil {
		var repos map[ports.RepoAlias]ports.Repository
		if req.Repo.Alias != "" {
			repos = map[ports.RepoAlias]ports.Repository{req.Repo.Alias: req.Repo}
		}
		readCtx, cancel := context.WithTimeout(ctx, time.Second)
		report.WorkerReceipts, _ = store.WorkerDiagnosticReceipts(readCtx, nil, repos)
		cancel()
	}
	public := record.PublicCapabilities(report, ports.NodeBinding{})

	var specs []ports.FrozenSpec
	var children []ports.ChildDefinition
	var baseCommit ports.GitOID
	switch {
	case req.Parent != nil:
		baseCommit = req.Parent.Spec.Base
		specs = append(specs, req.Parent.Spec)
		children = req.Parent.Children
	case req.Spec != nil:
		baseCommit = req.Spec.Base
		specs = append(specs, *req.Spec)
	}

	var criteria []ports.Criterion
	for _, spec := range specs {
		criteria = append(criteria, spec.Contract.Acceptance...)
	}
	for _, child := range children {
		criteria = append(criteria, child.Spec.Contract.Acceptance...)
	}
	toolFacts := map[string]ports.WorkerDiagnosticFact{}
	for _, tool := range contract.RecognizableCheckTools(criteria) {
		state, next := ports.WorkerPassed, "none"
		if _, err := exec.LookPath(tool); err != nil {
			state, next = ports.WorkerFailedState, "check_installation"
		}
		toolFacts[tool] = contract.WorkerFact(state, ports.WorkerDiscoverySource, now, next)
	}

	repoLabel := string(req.Repo.Alias)
	if repoLabel == "" && req.Workspace {
		repoLabel = "workspace"
	}
	repoAccess := contract.WorkerFact(ports.WorkerPassed, ports.WorkerRepositorySource, now, "none")
	baseline := contract.WorkerFact(ports.WorkerPassed, ports.WorkerRepositorySource, now, "none")
	if req.Workspace {
		repoAccess = contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_repository")
		baseline = contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_repository")
	} else if !contract.ValidOID(baseCommit) {
		baseline = contract.WorkerFact(ports.WorkerUnknown, ports.WorkerRepositorySource, now, "check_repository")
	}
	current, ready := true, true
	summary := contract.BuildPreflightSummary(contract.PreflightInput{
		Target: ports.PreflightTarget{
			Topology:        "local",
			NodeID:          "local",
			ServiceIdentity: "local_host:" + Version,
			SnapshotCurrent: &current,
			SnapshotReady:   &ready,
			Repository:      repoLabel,
			BaseCommit:      baseCommit,
			Workspace:       req.Workspace,
		},
		Specs:            specs,
		VerificationOnly: req.Parent != nil,
		Children:         children,
		Capabilities:     public,
		RepoAccess:       &repoAccess,
		Baseline:         &baseline,
		WorktreeStorage:  storage,
		ToolFacts:        toolFacts,
		SnapshotCurrent:  current,
		SnapshotReady:    ready,
	}, now)
	return &summary, nil
}
