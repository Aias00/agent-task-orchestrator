package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
)

// RuntimeHost adapts local application and storage for cluster.ExecutionHost.
type RuntimeHost struct {
	App     *application.Local
	Queries *LocalQueries
	Node    *ports.NodeBinding
}

var _ cluster.ExecutionHost = (*RuntimeHost)(nil)

func (h *RuntimeHost) bound(ctx context.Context, b ports.TaskBinding) (ports.TaskRecord, *ports.RunRecord, error) {
	row, run, err := h.Queries.Store.WatchdogTarget(ctx, b.ID)
	if err != nil {
		return row, run, err
	}
	if row.Summary.Task.ID != b.ID || !repoMatches(row.Summary.Task.Repository, b.Repository) {
		return row, nil, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	return row, run, nil
}

func (h *RuntimeHost) Inspect(ctx context.Context, b ports.TaskBinding) (ports.StatusView, bool, error) {
	row, run, err := h.bound(ctx, b)
	if err != nil {
		return ports.StatusView{}, false, err
	}
	req := ports.StatusRequest{Target: ports.TaskTarget{TaskID: b.ID}}
	view, err := h.Queries.status(ctx, req, row, run)
	if err != nil {
		return view, false, err
	}
	if run == nil || run.State == ports.RunSettled {
		idle, err := h.Queries.Store.RuntimeIdle(ctx, b.ID, runID(run))
		return view, idle, err
	}
	return view, false, nil
}

func (h *RuntimeHost) Stop(ctx context.Context, b ports.TaskBinding, expected *ports.RunID) error {
	_, active, err := h.bound(ctx, b)
	if err != nil {
		return err
	}
	if !sameRunID(expected, runID(active)) {
		return contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	_, err = h.App.Stopper.Stop(ctx, ports.StopRequest{TaskID: b.ID, ExpectedRun: expected, RequireExpectedRun: true})
	return err
}

// StopDescendants runs on the execution host after the parent has fenced STOP.
// The parent's current member binding and the host's active run must agree.
func (h *RuntimeHost) StopDescendants(ctx context.Context, b ports.TaskBinding, run ports.RunID) (*ports.DescendantCleanup, error) {
	if b.Generation == nil || b.ParentID == nil {
		return nil, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	out := &ports.DescendantCleanup{Run: run, Generation: *b.Generation, Coverage: "unobserved"}
	row, active, err := h.bound(ctx, b)
	if err != nil {
		return nil, err
	}
	currentRun := active != nil && active.Binding.RunID == run
	if currentRun && !row.Stop && active.State != ports.RunSettled {
		out.Coverage = "unavailable"
		return out, nil
	}
	sample, err := h.Queries.Store.ReadDescendantObservation(ctx, b.ID, run)
	if !currentRun {
		out.Coverage = "binding_mismatch"
	}
	if err != nil || sample == nil {
		return out, err
	}
	out.SampledAt = &sample.At
	if !currentRun || sample.Task != b.ID || sample.Run != run ||
		sample.Parent != *b.ParentID || sample.Generation != *b.Generation {
		out.Coverage, out.Unverified = "binding_mismatch", len(sample.Processes)
		return out, nil
	}
	out.Coverage = "sampled"
	if sample.Partial {
		out.Coverage = "partial"
	}
	cleanup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, state := range (platform.Inspector{}).StopObservedProcesses(cleanup, sample.Processes) {
		switch state {
		case ports.ProcessExited, ports.ProcessAbsent:
			out.Exited++
		case ports.ProcessOther:
			out.Replaced++
		default:
			out.Unverified++
		}
	}
	return out, nil
}

func sameRunID(a, b *ports.RunID) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func (h *RuntimeHost) Evidence(ctx context.Context, b ports.TaskBinding, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	if req.Timeline != nil {
		return ports.EvidenceView{}, contract.Error(ports.ErrForbidden, nil)
	}
	row, run, err := h.bound(ctx, b)
	if err != nil {
		return ports.EvidenceView{}, err
	}
	row.Summary.Task = b
	req.Target = ports.TaskTarget{TaskID: b.ID}
	return h.Queries.evidence(ctx, req, row, run)
}

func (h *RuntimeHost) ValidatePlacement(ctx context.Context, spec ports.FrozenSpec, verificationOnly bool) error {
	cfg, err := readSettings(h.Queries.Layout)
	if err != nil {
		return err
	}
	adapter := providerAdapter(h.Queries.Layout, cfg)
	if !contract.ValidOID(spec.Base) || !contract.ValidSHA(spec.Digest) {
		return contract.Error(ports.ErrInvalidSpec, nil)
	}
	if contract.IsWorkspace(h.App.WorkspaceDir, spec.Repo) {
		if spec.Base != contract.WorkspaceBase {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
		// Before admission the seed does not exist. Worktree creation
		// checks the baseline; subsequent runs verify it here.
		if _, err := os.Lstat(spec.Repo.Root); !errors.Is(err, os.ErrNotExist) {
			if err := gitops.VerifyWorkspace(ctx, spec.Repo); err != nil {
				return err
			}
		}
	} else {
		current, err := (contract.Codec{Exec: adapter.Exec, ATOHome: h.Queries.Layout.Home}).ResolveRepository(ctx, spec.Repo.Root)
		if err != nil || !repoMatches(current, spec.Repo) {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
	}
	return adapter.ValidatePlacement(ctx, spec, verificationOnly)
}

func (h *RuntimeHost) ReadEvidence(ctx context.Context, b ports.TaskBinding, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	var out ports.NodeEvidence
	if req.TaskID != b.ID {
		return out, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	if req.Activity != nil {
		if req.Operation != ports.OpStatus || h.Node == nil || b.Node == nil || *h.Node != *b.Node {
			return out, contract.Error(ports.ErrForbidden, &b.ID)
		}
		out.Activity = h.Queries.memberActivity(ctx, b, *req.Activity, h.Node)
		return out, nil
	}
	if req.TimelineOptions() != nil {
		return h.readTimeline(ctx, b.ID, req)
	}
	row, run, err := h.bound(ctx, b)
	if err != nil {
		return out, err
	}
	switch req.Operation {
	case ports.OpStatus:
		if req.Status == nil {
			break
		}
		row.Summary.Task.Node, row.Summary.Task.Generation = b.Node, b.Generation
		row.Summary.Task.Repository.Alias = b.Repository.Alias
		v, err := h.Queries.status(ctx, *req.Status, row, run)
		v.Task.Task = b
		if err == nil && req.LegacyWorkflow && run != nil {
			v.LegacyWorkflow, err = h.observeLegacyMemberRun(ctx, b.ID, *run)
		}
		out.Status = &v
		return out, err
	case ports.OpDiff:
		if req.Diff == nil {
			break
		}
		if row.Worktree == nil {
			return out, contract.Error(ports.ErrNotFound, &b.ID)
		}
		v, err := h.Queries.readDiff(ctx, b, row, !req.Diff.Stat)
		if req.LegacyWorkflow {
			v.LegacyBranch = strings.TrimPrefix(row.Worktree.Ref, "refs/heads/")
			v.LegacyWorktreeState = row.WorktreeState
		}
		out.Diff = &v
		return out, err
	case ports.OpTrace:
		if req.Trace == nil {
			break
		}
		v, err := h.Queries.trace(ctx, *req.Trace, row, run)
		out.Trace = &v
		return out, err
	case ports.OpReviews:
		if req.Reviews == nil {
			break
		}
		v, err := h.Queries.Store.ReadReviews(ctx, b.ID, *req.Reviews)
		out.Reviews = &v
		return out, err
	case ports.OpDecisionReceipt:
		decision, err := h.Queries.Store.ReadDecision(ctx, b.ID, req.DecisionOccurrence)
		if err == nil {
			out.Decision = &decision
		}
		return out, err
	case ports.OpInbox:
		if req.Inbox == nil {
			break
		}
		v, err := h.Queries.inbox(ctx, b.ID, []ports.ChildSnapshot{{Task: b, RunID: runID(run)}}, req.Inbox.Page)
		out.Inbox = &v
		return out, err
	case ports.OpEvidence:
		if req.Evidence == nil {
			break
		}
		if req.Evidence.RunEnvironment != nil {
			v, err := h.Queries.runEnvironment(ctx, *req.Evidence, b, row, run, runID(run))
			return ports.NodeEvidence{Evidence: &v}, err
		}
		row.Summary.Task = b
		v, err := h.Queries.evidence(ctx, *req.Evidence, row, run)
		out.Evidence = &v
		return out, err
	case ports.OpArtifact:
		v, err := h.ExportNodeArtifact(ctx, b, b.ID)
		out.Artifact = &v
		return out, err
	case ports.OpArtifactRead:
		if req.Artifact == nil || req.Artifact.TaskID != b.ID {
			break
		}
		v, err := h.Queries.Git.ReadArtifact(ctx, *req.Artifact)
		out.Chunk = &v
		return out, err
	}
	return out, contract.Error(ports.ErrUsage, &b.ID)
}

// The v1 query distinguishes a pre-run launch marker from a witnessed
// live process. These facts are read-only and do not grant run ownership.
func (h *RuntimeHost) observeLegacyMemberRun(ctx context.Context, id ports.TaskID, run ports.RunRecord) (*ports.WorkflowRunObservation, error) {
	out := &ports.WorkflowRunObservation{}
	var err error
	out.Input, err = h.Queries.Store.LegacyMemberInput(ctx, id, run.Binding.RunID)
	if err != nil {
		return nil, err
	}
	out.RuntimeEvidence, err = h.Queries.Store.RuntimeEvidence(ctx, id, ports.EvidenceRuntime, 0, 10)
	if err != nil {
		return nil, err
	}
	if run.State == ports.RunLaunching {
		if run.Preparation != nil {
			out.LaunchPending = run.Launch == nil
		} else if contract.ValidID(string(id), "task") && contract.ValidID(string(run.Binding.RunID), "run") {
			marker := filepath.Join(h.Queries.Layout.RuntimeRoot, string(id), string(run.Binding.RunID), "workflow-started")
			_, err := os.Lstat(marker)
			out.LaunchPending = os.IsNotExist(err)
		}
	}
	inspector := platform.Inspector{}
	if run.State == ports.RunSettled && run.Child != nil {
		child, err := inspector.Inspect(ctx, *run.Child)
		out.ChildCleanupPending = err != nil || child.Disposition != ports.ProcessAbsent && child.Disposition != ports.ProcessOther
	}
	if run.State != ports.RunSettled && run.Executor != nil && run.Executor.Birth != "" {
		process, err := inspector.Inspect(ctx, *run.Executor)
		out.ExecutorLive = err == nil && process.Identity == *run.Executor && process.Disposition == ports.ProcessLive
		if out.ExecutorLive {
			current, owner, err := h.Queries.Store.RuntimeRun(ctx, id)
			if err != nil {
				return nil, err
			}
			if current == nil || current.Binding.RunID != run.Binding.RunID ||
				!record.Equal(current.Executor, run.Executor) {
				return nil, contract.Error(ports.ErrBindingChanged, &id)
			}
			out.Owner = owner
		}
	}
	return out, nil
}

func (h *RuntimeHost) ExportNodeArtifact(ctx context.Context, b ports.TaskBinding, logical ports.TaskID) (ports.ArtifactManifest, error) {
	if !contract.ValidID(string(logical), "task") || h.Node == nil || b.Node == nil || *h.Node != *b.Node {
		return ports.ArtifactManifest{}, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	return h.exportArtifact(ctx, b, logical)
}

func (h *RuntimeHost) exportArtifact(ctx context.Context, b ports.TaskBinding, logical ports.TaskID) (ports.ArtifactManifest, error) {
	lock, err := runtime.WorktreeLockPath(h.App.StateRoot, b.ID)
	if err != nil {
		return ports.ArtifactManifest{}, err
	}
	lease, err := h.App.Locks.Acquire(ctx, lock, true)
	if err != nil {
		return ports.ArtifactManifest{}, err
	}
	defer lease.Release()
	row, run, err := h.bound(ctx, b)
	if err != nil {
		return ports.ArtifactManifest{}, err
	}
	if row.Worktree == nil {
		return ports.ArtifactManifest{}, contract.Error(ports.ErrNotFound, &b.ID)
	}
	idle, err := h.Queries.Store.RuntimeIdle(ctx, b.ID, runID(run))
	if err != nil || !idle {
		if err == nil {
			err = contract.Error(ports.ErrBusy, &b.ID)
		}
		return ports.ArtifactManifest{}, err
	}
	wt := runtime.Worktree(*row.Worktree)
	wt.Task = b
	product, err := h.Queries.Git.Snapshot(ctx, wt)
	if err != nil {
		return ports.ArtifactManifest{}, err
	}
	product.Run.Task = b
	if run != nil {
		product.Run.RunID = run.Binding.RunID
	}
	evidence := gitops.ArtifactEvidence{LogicalTask: logical, Acceptance: json.RawMessage(`{"disposition":"not_recorded","criteria":[]}`)}
	if h.Node != nil {
		evidence.Node = h.Node.Node
	}
	if row.Product != nil {
		evidence.RecordedProduct = row.Product.ID
		if row.Product.ID == product.ID && !row.LegacyAdvisoryCompletion && row.Acceptance != nil &&
			sameRunID(row.Acceptance.RunID, runID(run)) {
			var saved struct {
				Disposition string          `json:"disposition"`
				Criteria    []string        `json:"criteria"`
				Product     ports.ProductID `json:"product_id"`
				Base        ports.GitOID    `json:"base_commit"`
				Run         *ports.RunID    `json:"run_id"`
				Attachment  *ports.SHA256   `json:"attachment_sha256"`
				RecordedAt  *float64        `json:"recorded_at"`
				Receipt     ports.SHA256    `json:"receipt_id"`
			}
			if json.Unmarshal(row.Acceptance.Detail, &saved) != nil || saved.Disposition != "accepted" ||
				saved.Product != product.ID || saved.Base != wt.Base || !sameRunID(saved.Run, runID(run)) ||
				saved.Receipt != "" && !contract.ValidSHA(saved.Receipt) ||
				saved.Attachment != nil && !contract.ValidSHA(*saved.Attachment) {
				return ports.ArtifactManifest{}, contract.Error(ports.ErrInvalidEvidence, &b.ID)
			}
			evidence.Acceptance, err = contract.Encode(saved)
			if err != nil {
				return ports.ArtifactManifest{}, err
			}
		}
	}
	return h.Queries.Git.ExportArtifactWithEvidence(ctx, wt, product, evidence)
}

func (h *RuntimeHost) SyncLive(ctx context.Context, b ports.TaskBinding, l ports.TaskLease, version int64, rows []ports.InputRecord) error {
	if b.LocalTaskID == nil || b.ID != l.TaskID || h.Node == nil || b.Node == nil || *b.Node != *h.Node || l.Epoch < 1 || version < 1 {
		return contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	b.ID, b.LocalTaskID = *b.LocalTaskID, nil
	return h.syncGrant(ctx, b, nil, l.Epoch, version, rows)
}

func (h *RuntimeHost) SyncMemberLive(ctx context.Context, ex ports.ChildExecution) error {
	b := ex.Child.Task
	if b.ParentID == nil || *b.ParentID != ex.Control.ParentID || b.ChildName != ex.Control.ChildName ||
		ex.Child.Generation != ex.Control.Generation || !sameRunID(ex.Child.RunID, ex.Control.RunID) {
		return contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	if h.Node == nil {
		return h.syncGrant(ctx, b, ex.Child.RunID, 0, 0, ex.Inputs)
	}
	if b.Node == nil || *b.Node != *h.Node || ex.Control.Fence < 1 {
		return contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	return h.syncGrant(ctx, b, ex.Child.RunID, ex.Control.Fence, int64(ex.Control.ControlEpoch)+1, ex.Inputs)
}

func (h *RuntimeHost) syncGrant(ctx context.Context, b ports.TaskBinding, expected *ports.RunID, epoch ports.Epoch, version int64, rows []ports.InputRecord) error {
	row, run, err := h.bound(ctx, b)
	if err != nil {
		return err
	}
	if row.Stop || run == nil || run.State != ports.RunRunning || contract.EffectiveWorker(row.Spec.Contract).Transport != ports.WorkerAppServer ||
		expected != nil && !sameRunID(expected, runID(run)) {
		return nil
	}
	run.Binding.Task = b
	// PG snapshots contain logical input IDs. SyncInputs has already bound
	// the same rows to this physical task. GrantLiveInput checks ID/digest/order.
	grant := ports.LiveInputGrant{Run: run.Binding, Records: rows}
	if b.Node != nil {
		grant.Node, grant.AuthorityEpoch, grant.Version = b.Node, &epoch, &version
	}
	return h.Queries.Store.GrantLiveInput(ctx, grant)
}

func (h *RuntimeHost) Finalize(ctx context.Context, row ports.TaskRecord, fence func(context.Context, ports.RunBinding, ports.InputSnapshot, func(context.Context) (ports.GitPublication, error)) (ports.GitPublication, error)) error {
	executor, ok := h.App.Executor.(*runtime.Executor)
	if !ok || h.Node == nil {
		return contract.Error(ports.ErrHostFinalizationPending, &row.Summary.Task.ID)
	}
	return executor.FinalizeNode(ctx, row, *h.Node, fence)
}

// NewLauncher builds the durable child-process launcher used by local admission.
func NewLauncher(store *sqlite.Local, layout Layout, exe string) *runtime.Launcher {
	env := provider.ControllerEnvironment(os.Environ(), credentialNames())
	return &runtime.Launcher{
		Rows:        store,
		Runs:        store,
		Inspector:   platform.Inspector{},
		Locks:       platform.Locks{},
		RuntimeRoot: layout.RuntimeRoot,
		Executable:  exe,
		Environment: env,
	}
}

// NewStopper provides STOP settlement for local commands.
func NewStopper(store *sqlite.Local, layout Layout) runtime.Stopper {
	return runtime.Stopper{Rows: store, Runs: store, Inspector: platform.Inspector{}, ACP: store, Live: store}
}

// ExecutorTimeout bounds short status reads from the composition root.
const ExecutorTimeout = 5 * time.Second
