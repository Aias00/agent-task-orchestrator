package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// ExecutionHost is the runtime/application side of the node binding. All
// effects use the same host task execution and control code as local tasks.
type ExecutionHost interface {
	parent.ChildRuntime
	ValidatePlacement(context.Context, ports.FrozenSpec, bool) error
	ApplyControl(context.Context, ports.TaskBinding, ports.CommandKind, ports.CommandID, ports.PrincipalID, ports.JSONDocument) (ports.ControlReceipt, error)
	ReconcileControl(context.Context, ports.TaskBinding, ports.CommandKind, ports.CommandID, ports.PrincipalID, ports.JSONDocument, *ports.RunID) (*ports.ControlReceipt, error)
	PrepareRecheck(context.Context, ports.TaskRecord, bool) (ports.RunPreparation, error)
	ReadEvidence(context.Context, ports.TaskBinding, ports.NodeEvidenceRequest) (ports.NodeEvidence, error)
	ExportNodeArtifact(context.Context, ports.TaskBinding, ports.TaskID) (ports.ArtifactManifest, error)
	// These write local grants only. Native delivery and its
	// acknowledgement happen outside the caller's shared authority transaction.
	SyncLive(context.Context, ports.TaskBinding, ports.TaskLease, int64, []ports.InputRecord) error
	SyncMemberLive(context.Context, ports.ChildExecution) error
	Finalize(context.Context, ports.TaskRecord, func(context.Context, ports.RunBinding, ports.InputSnapshot, func(context.Context) (ports.GitPublication, error)) (ports.GitPublication, error)) error
}

type NodeTaskStore interface {
	ports.TaskRows
	ports.LocalRunTx
	ports.TaskMaterialTx
	RevokeLiveInput(context.Context, ports.RunBinding) error
}

type verificationStore interface {
	VerificationSnapshot(context.Context, ports.TaskBinding, bool) ([]ports.CheckReceipt, []ports.CriterionEvidence, error)
}

func (r LocalNodeRuntime) verification(ctx context.Context, target ports.TaskBinding, status *ports.StatusView, history bool) error {
	if store, ok := r.Store.(verificationStore); ok && status != nil {
		checks, criteria, err := store.VerificationSnapshot(ctx, target, history)
		if err != nil {
			return err
		}
		status.Checks, status.Criteria = checks, criteria
	}
	if store, ok := r.Store.(ports.VerificationLedgerReader); ok && status != nil {
		ledger, err := store.ReadVerificationLedger(ctx, target, history)
		if err != nil {
			return err
		}
		status.Execution.Verification = ledger
	}
	return nil
}

type LocalNodeRuntime struct {
	WorkspaceDir string
	Store        NodeTaskStore
	Journal      ports.NodeJournal
	Git          *gitops.Repository
	Host         ExecutionHost
	Launcher     ports.RunLauncher
	GitAuthority ports.ClusterGitFence
}

var _ StandaloneRuntime = LocalNodeRuntime{}
var _ ParentNodeRuntime = LocalNodeRuntime{}

func localBinding(t ports.ClusterTask) ports.TaskBinding {
	b := t.Task
	b.ID = t.Placement.LocalTaskID
	b.LocalTaskID = nil
	b.Node = &t.Placement.Node
	return b
}

func (r LocalNodeRuntime) localTask(ctx context.Context, t ports.ClusterTask) (ports.TaskRecord, error) {
	found, err := r.Store.Task(ctx, t.Placement.LocalTaskID)
	if err != nil {
		return found, err
	}
	if found.Summary.Task.Kind != ports.StandaloneTask || found.Spec.Digest != t.Spec.Digest || found.Spec.Base != t.Spec.Base ||
		found.Summary.Task.Repository.Root != t.Spec.Repo.Root || found.Summary.Task.Repository.Key != t.Spec.Repo.Key {
		return ports.TaskRecord{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	if t.MigratedHistory {
		store, ok := r.Store.(interface {
			MigratedExecutionOwner(context.Context, ports.TaskBinding) (ports.PrincipalID, error)
		})
		if !ok {
			return ports.TaskRecord{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		owner, err := store.MigratedExecutionOwner(ctx, localBinding(t))
		if err != nil {
			return ports.TaskRecord{}, err
		}
		if owner == "" || owner != t.Task.Owner {
			return ports.TaskRecord{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
	} else if found.Origin.Kind != "cluster" && found.Origin.Kind != "cluster_host_git" && found.Origin.Kind != "api" ||
		found.Origin.SessionID != nil || found.Worktree == nil ||
		found.Worktree.Path != filepath.Join(r.Git.WorktreesDir, string(t.Placement.LocalTaskID)) {
		return ports.TaskRecord{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	return found, nil
}

func (r LocalNodeRuntime) InspectStandalone(ctx context.Context, t ports.ClusterTask) (ports.StatusView, error) {
	var out ports.StatusView
	b := localBinding(t)
	var runID *ports.RunID
	row, err := r.localTask(ctx, t)
	idle := false
	if missing(err) {
		out.Task = ports.TaskSummary{Task: b, State: "reconciling"}
		// A node-local absence is positive only when there is no earlier
		// authoritative run to account for.
		runID = t.PublishRun
		idle = runID == nil
		if t.Snapshot != nil {
			var old struct {
				Execution struct {
					Run *ports.RunID `json:"run_id"`
				} `json:"execution"`
			}
			if json.Unmarshal(t.Snapshot.Document, &old) != nil {
				idle = false
			} else if old.Execution.Run != nil {
				idle = false
				if runID == nil {
					runID = old.Execution.Run
				}
			}
		}
		if runID == nil && r.Journal != nil {
			runID, err = r.Journal.LastRun(ctx, t.Task.ID)
			if err != nil {
				return out, err
			}
			idle = idle && runID == nil
		}
		if idle {
			out.Task.State = "queued"
		} else {
			code := ports.ErrBindingChanged
			out.Task.Blocker = &code
		}
		if t.Desired == "stop" && idle {
			out.Task.State = "stopped"
			row.Stop = true
		}
	} else if err != nil {
		return out, err
	} else {
		out, idle, err = r.Host.Inspect(ctx, b)
		if err != nil {
			return out, err
		}
		if out.Task.Task.ID != b.ID {
			return out, contract.Error(ports.ErrInvalidEvidence, &t.Task.ID)
		}
	}
	state := "unknown"
	if out.Run != nil {
		runID = &out.Run.Binding.RunID
	}
	if idle {
		state = "idle"
	} else if out.Run != nil && out.Run.State == ports.RunRunning &&
		out.Execution.Current && out.Execution.Activity == ports.ObservationWitnessed {
		state = "running"
	}
	out.Task.Task.Repository.Alias = t.Placement.Repo
	out.Execution.Policy = ports.ObserverOnly
	out.Execution.Inputs.Covered = rowInput(row)
	fields := record.Object{}
	if len(out.Document) > 0 && (json.Unmarshal(out.Document, &fields) != nil || fields == nil) {
		return out, contract.Error(ports.ErrInvalidEvidence, &t.Task.ID)
	}
	_ = fields.Set("task_id", t.Task.ID)
	_ = fields.Set("status", out.Task.State)
	_ = fields.Set("reason", out.Task.Blocker)
	_ = fields.Set("input", map[string]any{"covered_revision": out.Execution.Inputs.Covered, "stored_revision": out.Execution.Inputs.Stored})
	_ = fields.Set("execution", map[string]any{"state": state, "verified": idle || state == "running", "stop_requested": row.Stop, "run_id": runID})
	_ = fields.Set("execution_policy", ports.ObserverOnly)
	_ = fields.Set("execution_deadline", nil)
	// The authority stores Document only. Carry the bounded settlement, never
	// the node's raw stage, and discard any earlier checkpoint on a retry.
	delete(fields, "notice_evidence")
	if idle && !row.Stop && out.Task.State == "blocked" && out.Run != nil && out.Run.Binding.Task.ID == b.ID {
		if facts := notice.RunFacts(out.Run, out.Task.Blocker); facts.Reason != "" {
			_ = fields.Set("notice_evidence", notice.Observation{Run: *runID, Evidence: facts})
		}
	}
	if out.Intervention != nil {
		_ = fields.Set("intervention_notice", out.Intervention)
	}
	if out.Execution.Verification != nil {
		ledger := *out.Execution.Verification
		ledger.History = nil
		ledger.Rechecks = nil
		if err := fields.Set("verification_ledger", ledger); err != nil {
			return out, err
		}
	}
	if out.Execution.HostCheck != nil {
		if err := fields.Set("host_check_handoff", out.Execution.HostCheck); err != nil {
			return out, err
		}
	}
	if out.HostCheckHandoff != nil {
		if err := fields.Set("host_check_guidance", out.HostCheckHandoff); err != nil {
			return out, err
		}
	}
	details := standaloneActionDetails{}
	if row.Product != nil && runID != nil && row.Product.Run.RunID == *runID {
		details.InputSHA = row.Product.InputSHA256
		manual := task.ManualDecisionPending(row, *runID)
		details.ManualPending = &manual
	}
	if row.Summary.Task.ID != "" && (state == "unknown" || task.UnknownActionState(string(out.Task.State), out.Task.Blocker)) {
		details.RecoveryEvent = task.ActionRecoveryEvent(out.Document, runID)
	}
	if details.ManualPending != nil || details.RecoveryEvent != nil {
		_ = fields.Set("action_item_details", details)
	}
	out.Document, err = contract.Encode(fields)
	return out, err
}

func rowInput(t ports.TaskRecord) *ports.Revision {
	if t.Product == nil {
		return nil
	}
	return t.Product.InputRevision
}

func (r LocalNodeRuntime) createStandalone(ctx context.Context, t ports.ClusterTask, b ports.TaskBinding) (ports.TaskRecord, error) {
	if _, err := os.Lstat(filepath.Join(r.Git.WorktreesDir, string(b.ID))); !errors.Is(err, os.ErrNotExist) {
		return ports.TaskRecord{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	if contract.IsWorkspace(r.WorkspaceDir, t.Spec.Repo) {
		if t.Spec.Base != contract.WorkspaceBase || contract.WorkspaceRepository(r.WorkspaceDir, b.Owner, b.ID).Root != t.Spec.Repo.Root {
			return ports.TaskRecord{}, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		if err := gitops.CreateWorkspace(ctx, t.Spec.Repo); err != nil {
			return ports.TaskRecord{}, err
		}
	}
	ref := "refs/heads/" + ports.TaskBranch(b.ID)
	if _, err := bundleGitText(ctx, t.Spec.Repo.Root, "show-ref", "--verify", "--quiet", ref); !gitExit(err, 1) {
		return ports.TaskRecord{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	wt, err := r.Git.Create(ctx, b, t.Spec)
	if err != nil {
		return ports.TaskRecord{}, err
	}
	origin := "cluster"
	if t.Spec.Contract.CommitOnCompletion {
		origin = "cluster_host_git"
	}
	return r.Store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: b}, Spec: t.Spec, Worktree: &wt, Origin: ports.SubmissionOrigin{Kind: origin}}})
}

func (r LocalNodeRuntime) prepareStandalone(ctx context.Context, t ports.ClusterTask, kind ports.RunKind, automatic bool, admission *StandaloneAdmission) (ports.RunPreparation, error) {
	var empty ports.RunPreparation
	b := localBinding(t)
	// Placement, journal and publication keep the node fence. Only the
	// in-process host can issue a non-delegated protected check. Never infer
	// this capability from a caller-supplied node name or repository path.
	if t.Spec.CheckFiles != nil {
		if r.WorkspaceDir == "" {
			return empty, contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
		}
		b.Node = nil
	}
	row, err := r.localTask(ctx, t)
	first := missing(err)
	if err != nil && !first {
		return empty, err
	}
	if first {
		view, err := r.InspectStandalone(ctx, t)
		if err != nil {
			return empty, err
		}
		if view.Task.State != "queued" {
			return empty, contract.Error(ports.ErrExecutionUnknown, &t.Task.ID)
		}
		err = admission.Prepare(ctx, func(fenced context.Context) error {
			var err error
			row, err = r.createStandalone(fenced, t, b)
			return err
		})
		if err != nil {
			return empty, err
		}
		kind = ports.RunInitial
	} else if kind == ports.RunResume && !automatic && row.Summary.State == "queued" && !row.Stop && row.WorktreeState == "present" {
		// An idle initial task can survive a rejected, pre-launch admission.
		kind = ports.RunInitial
	} else if kind == ports.RunInitial {
		return empty, contract.Error(ports.ErrTaskIDCollision, &t.Task.ID)
	}
	if automatic {
		if row.Stop {
			return empty, contract.Error(ports.ErrStopped, &t.Task.ID)
		}
		if first || row.Summary.State != "blocked" {
			return empty, contract.Error(ports.ErrNotResumable, &t.Task.ID)
		}
		view, err := r.InspectStandalone(ctx, t)
		if err != nil {
			return empty, err
		}
		if !view.Execution.Current || view.Execution.Explanation.State != "idle" {
			return empty, contract.Error(ports.ErrExecutionUnknown, &t.Task.ID)
		}
		open := "open"
		questions, err := r.Store.Questions(ctx, &b.ID, &open)
		if err != nil {
			return empty, err
		}
		if len(questions) != 0 {
			return empty, contract.Error(ports.ErrNotResumable, &t.Task.ID)
		}
	}
	id, err := record.ID("run")
	if err != nil {
		return empty, err
	}
	if row.Worktree == nil || row.WorktreeState != "present" {
		return empty, contract.Error(ports.ErrNotResumable, &b.ID)
	}
	wt := *row.Worktree
	wt.Task = b
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	prep := ports.RunPreparation{Task: b, RunID: ports.RunID(id), Kind: kind, ExpectedRowRevision: row.Revision, Frozen: t.Spec, Worktree: &wt}
	return prep, nil
}

func appliedReceipt(data any) (ports.JSONDocument, error) {
	doc, err := canonicalStruct(data)
	if err != nil {
		return nil, err
	}
	return contract.Encode(map[string]any{"schema_version": ports.EnvelopeVersion, "ok": true, "data": doc, "error": nil})
}

func launchReceipt(t ports.ClusterTask, run ports.RunID) (ports.JSONDocument, error) {
	return appliedReceipt(map[string]any{"local_task_id": t.Placement.LocalTaskID, "run_id": run})
}

func (r LocalNodeRuntime) ApplyStandalone(ctx context.Context, t ports.ClusterTask, c ports.CommandRecord, admission *StandaloneAdmission) (ports.JSONDocument, error) {
	ctx = ports.WithLifecycleCommand(ctx, c.ID)
	if c.Kind.LaunchesStandalone() && (admission == nil || admission.Launch == nil || admission.Prepare == nil) {
		return nil, contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
	}
	switch c.Kind {
	case ports.CommandRecheck:
		return r.applyRecheck(ctx, t, c, admission.Launch)
	case ports.CommandSubmit, ports.CommandResume:
		kind := ports.RunInitial
		if c.Kind == ports.CommandResume {
			kind = ports.RunResume
		}
		var opts struct {
			Automatic bool `json:"automatic"`
		}
		if c.Kind == ports.CommandResume && len(c.Payload) > 0 && json.Unmarshal(c.Payload, &opts) != nil {
			return nil, contract.Error(ports.ErrInvalidJSON, &t.Task.ID)
		}
		if gate, ok := r.Store.(interface {
			IsDraining(context.Context) (bool, error)
		}); ok {
			draining, e := gate.IsDraining(ctx)
			if e != nil {
				return nil, e
			}
			if draining {
				return nil, contract.Error(ports.ErrRuntimeDraining, &t.Task.ID)
			}
		}
		sub, err := successorSubmit(t, c)
		if err != nil {
			return nil, err
		}
		var p ports.RunPreparation
		var prepared bool
		if sub != nil {
			p, prepared, err = r.successorPreparation(ctx, t, sub, admission)
		} else {
			p, err = r.prepareStandalone(ctx, t, kind, opts.Automatic, admission)
			if err == nil && c.Kind == ports.CommandResume {
				err = r.syncBudget(ctx, t, nil)
			}
		}
		if err != nil {
			return nil, err
		}
		err = admission.Launch(ctx, p.RunID, func(fenced context.Context) error {
			// The controller admission gate encloses both durable run creation
			// and the only launch. A revoked issue cannot strand a prepared run.
			if !prepared {
				if _, err := r.Store.PrepareRun(fenced, p); err != nil {
					return err
				}
			}
			launched, err := r.Launcher.Launch(fenced, p)
			if err != nil {
				return err
			}
			if launched.State != ports.EffectApplied {
				return contract.Error(ports.ErrExecutionUnknown, &t.Task.ID)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return launchReceipt(t, p.RunID)
	case ports.CommandStop:
		status, err := r.InspectStandalone(ctx, t)
		if err != nil {
			return nil, err
		}
		if _, err = r.localTask(ctx, t); err != nil {
			if !missing(err) {
				return nil, err
			}
			if status.Task.State != "stopped" {
				return nil, contract.Error(ports.ErrExecutionUnknown, &t.Task.ID)
			}
		} else {
			var expected *ports.RunID
			if status.Run != nil {
				expected = &status.Run.Binding.RunID
			}
			if err = r.Host.Stop(ctx, localBinding(t), expected); err != nil {
				return nil, err
			}
		}
		return appliedReceipt(map[string]any{"stop_acknowledged": true, "local_task_id": t.Placement.LocalTaskID})
	case ports.CommandAnswer, ports.CommandRecover, ports.CommandAccept:
		if _, err := r.localTask(ctx, t); err != nil {
			return nil, err
		}
		out, err := r.Host.ApplyControl(ctx, localBinding(t), c.Kind, c.ID, c.Principal, c.Payload)
		if err != nil {
			if c.Kind == ports.CommandRecover && recoveryRefused(err) {
				return failureReceipt(errorCode(err))
			}
			if (c.Kind == ports.CommandAnswer || c.Kind == ports.CommandAccept || c.Kind == ports.CommandRecover) && task.DecisionRejection(err) {
				return failureReceipt(errorCode(err))
			}
			return nil, err
		}
		return controlEnvelope(t, out)
	case ports.CommandLand, ports.CommandCleanup, ports.CommandAsk, ports.CommandSetReviewer:
		if _, err := r.localTask(ctx, t); err != nil {
			if missing(err) {
				return failureReceipt(ports.ErrNotFound)
			}
			return nil, err
		}
		out, err := r.Host.ApplyControl(ctx, localBinding(t), c.Kind, c.ID, c.Principal, c.Payload)
		if err != nil {
			return settledMaintenanceError(err)
		}
		if c.Kind == ports.CommandAsk {
			return appliedReceipt(out.Detail)
		}
		out.Task = publicTask(t.Task)
		return controlEnvelope(t, out)
	default:
		return failureReceipt(ports.ErrUsage)
	}
}

func recoveryRefused(err error) bool {
	switch errorCode(err) {
	case ports.ErrBindingChanged, ports.ErrRequestConflict, ports.ErrUsage, ports.ErrStaleRequest, ports.ErrNotFound:
		return true
	}
	return false
}

func controlEnvelope(t ports.ClusterTask, c ports.ControlReceipt) (ports.JSONDocument, error) {
	if c.Task.ID != t.Placement.LocalTaskID && c.Task.ID != t.Task.ID {
		return nil, contract.Error(ports.ErrInvalidEvidence, &t.Task.ID)
	}
	switch c.State {
	case ports.EffectApplied:
		return appliedReceipt(c)
	case ports.EffectRejected, ports.EffectNotIssued:
		return failureReceipt(ports.ErrDecisionConflict)
	default:
		return nil, contract.Error(ports.ErrRequestUnresolved, &t.Task.ID)
	}
}

func (r LocalNodeRuntime) ReconcileStandalone(ctx context.Context, t ports.ClusterTask, j ports.JournalEntry) (ports.EffectState, *ports.RunID, ports.JSONDocument, error) {
	switch j.Command.Kind {
	case ports.CommandRecheck:
		return r.reconcileRecheck(ctx, t, j)
	case ports.CommandSubmit, ports.CommandResume:
		return r.reconcileWorkerLaunch(ctx, t, j)
	case ports.CommandStop:
		row, err := r.localTask(ctx, t)
		if err != nil && !missing(err) {
			return ports.EffectUnknown, nil, nil, err
		}
		if err == nil && !row.Stop && row.Summary.State != "completed" {
			if t.Version != j.Command.Version && t.Desired == "stop" {
				doc, e := failureReceipt(ports.ErrStopped)
				return ports.EffectRejected, nil, doc, e
			}
			return ports.EffectUnknown, nil, nil, nil
		}
		if missing(err) && t.Desired != "stop" {
			return ports.EffectUnknown, nil, nil, nil
		}
		doc, e := appliedReceipt(map[string]any{"stop_acknowledged": true, "local_task_id": t.Placement.LocalTaskID})
		return ports.EffectApplied, nil, doc, e
	case ports.CommandAccept, ports.CommandAnswer, ports.CommandRecover:
		if j.Command.Kind == ports.CommandAccept {
			if _, err := r.localTask(ctx, t); err != nil {
				return ports.EffectUnknown, nil, nil, err
			}
		}
		b := localBinding(t)
		receipt, err := r.Host.ReconcileControl(ctx, b, j.Command.Kind, j.Command.ID, j.Command.Principal, j.Command.Payload, j.PreviousRunID)
		if err != nil {
			if j.Command.Kind == ports.CommandRecover && recoveryRefused(err) {
				doc, e := failureReceipt(errorCode(err))
				return ports.EffectRejected, nil, doc, e
			}
			return ports.EffectUnknown, nil, nil, err
		}
		if receipt == nil {
			// A journaled recovery is bound to immutable run evidence. Under a
			// superseding STOP, a mismatching receipt must never be reissued.
			if j.Command.Kind == ports.CommandRecover && t.Desired == "stop" && j.Command.Version < t.Version {
				doc, e := failureReceipt(ports.ErrStopped)
				return ports.EffectRejected, nil, doc, e
			}
			return ports.EffectUnknown, nil, nil, nil
		}
		if receipt.State == ports.EffectNotIssued {
			data, err := failureReceipt(ports.ErrLaunchFailed)
			return receipt.State, nil, data, err
		}
		data, err := controlEnvelope(t, *receipt)
		return receipt.State, nil, data, err
	case ports.CommandLand, ports.CommandCleanup, ports.CommandAsk, ports.CommandSetReviewer:
		receipt, err := r.Host.ReconcileControl(ctx, localBinding(t), j.Command.Kind, j.Command.ID, j.Command.Principal, j.Command.Payload, j.PreviousRunID)
		if err != nil || receipt == nil {
			return ports.EffectUnknown, nil, nil, err
		}
		if j.Command.Kind == ports.CommandAsk && receipt.State == ports.EffectApplied {
			data, err := appliedReceipt(receipt.Detail)
			return receipt.State, nil, data, err
		}
		if receipt.State == ports.EffectNotIssued {
			data, err := failureReceipt(ports.ErrLaunchFailed)
			return receipt.State, nil, data, err
		}
		receipt.Task = publicTask(t.Task)
		data, err := controlEnvelope(t, *receipt)
		return receipt.State, nil, data, err
	default:
		return ports.EffectUnknown, nil, nil, contract.Error(ports.ErrUsage, &t.Task.ID)
	}
}

func (r LocalNodeRuntime) SyncStandalone(ctx context.Context, t ports.ClusterTask, inputs []ports.InputRecord, l ports.TaskLease) error {
	_, err := r.localTask(ctx, t)
	if missing(err) && l.Epoch != 0 {
		return nil
	}
	if err != nil {
		return err
	}
	b := t.Task
	b.LocalTaskID = &t.Placement.LocalTaskID
	if err = r.Store.SyncInputs(ctx, ports.RunBinding{Task: b}, inputs); err != nil {
		return err
	}
	if l.Epoch == 0 || t.Spec.Contract.Agent.Transport != ports.WorkerAppServer {
		return nil
	}
	if t.Desired == "stop" {
		status, _, err := r.Host.Inspect(ctx, localBinding(t))
		if err != nil || status.Run == nil {
			return err
		}
		run := status.Run.Binding
		if run.Task.ID != t.Placement.LocalTaskID || run.RunID == "" {
			return contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		return r.Store.RevokeLiveInput(ctx, run)
	}
	if t.Desired != "run" || !t.Placement.Reserved {
		return nil
	}
	return r.Host.SyncLive(ctx, b, l, t.Version, inputs)
}

func (r LocalNodeRuntime) FinalizeStandalone(ctx context.Context, t ports.ClusterTask, l ports.TaskLease) error {
	row, err := r.localTask(ctx, t)
	if err != nil {
		return err
	}
	if r.GitAuthority == nil || t.Desired != "run" || !t.Placement.Reserved || row.Stop {
		return contract.Error(ports.ErrHostFinalizationPending, &t.Task.ID)
	}
	return r.Host.Finalize(ctx, row, func(c context.Context, run ports.RunBinding, input ports.InputSnapshot, update func(context.Context) (ports.GitPublication, error)) (ports.GitPublication, error) {
		if update == nil || run.Task.ID != t.Placement.LocalTaskID || run.RunID == "" || task.CoveredInput(row.Product) != input.Revision {
			return ports.GitPublication{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		logical := run
		logical.Task = t.Task
		logical.Task.LocalTaskID = &t.Placement.LocalTaskID
		if err := r.GitAuthority.BeginInputPublication(c, l, logical, input); err != nil {
			return ports.GitPublication{}, err
		}
		return r.GitAuthority.WithInputPublication(c, l, logical, update)
	})
}

func (r LocalNodeRuntime) EvidenceStandalone(ctx context.Context, t ports.ClusterTask, q ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	if q.Operation == ports.OpArtifactRead {
		if q.Artifact == nil || q.Artifact.TaskID != t.Task.ID {
			return ports.NodeEvidence{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		chunk, err := r.Git.ReadArtifact(ctx, *q.Artifact)
		if err != nil {
			return ports.NodeEvidence{}, err
		}
		var manifest struct {
			Node ports.NodeID    `json:"node_id"`
			Repo ports.RepoAlias `json:"repo"`
			Task ports.TaskID    `json:"local_task_id"`
			Spec ports.SHA256    `json:"spec_sha256"`
		}
		if json.Unmarshal(chunk.Manifest.Document, &manifest) != nil || manifest.Node != t.Placement.Node.Node ||
			manifest.Repo != t.Placement.Repo || manifest.Task != t.Placement.LocalTaskID || manifest.Spec != t.Spec.Digest ||
			chunk.Manifest.Base != t.Spec.Base {
			return ports.NodeEvidence{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		return ports.NodeEvidence{Chunk: &chunk}, nil
	}

	if _, err := r.localTask(ctx, t); err != nil {
		if q.TimelineOptions() != nil && missing(err) {
			return unobservedTimeline(q)
		}
		if q.Status != nil && missing(err) {
			view, err := r.InspectStandalone(ctx, t)
			if err != nil {
				return ports.NodeEvidence{}, err
			}
			return ports.NodeEvidence{Status: &view}, nil
		}
		return ports.NodeEvidence{}, err
	}
	local := localBinding(t)
	if q.Operation == ports.OpArtifact {
		manifest, err := r.Host.ExportNodeArtifact(ctx, local, t.Task.ID)
		return ports.NodeEvidence{Artifact: &manifest}, err
	}
	q.TaskID = local.ID
	out, err := r.Host.ReadEvidence(ctx, local, bindEvidence(q))
	if err != nil {
		return out, err
	}
	if out.Diff != nil && out.Diff.Attempt != nil {
		if out.Diff.Attempt.Task != local.ID {
			return ports.NodeEvidence{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		out.Diff.Attempt.Task = t.Task.ID
	}
	if out.Evidence != nil {
		if q.Evidence != nil && q.Evidence.Attempt != nil {
			var fields map[string]json.RawMessage
			var diff ports.AttemptDiff
			if json.Unmarshal(out.Evidence.Document, &fields) != nil || json.Unmarshal(fields["attempt_diff"], &diff) != nil ||
				diff.Task != local.ID || diff.AttemptSelector != *q.Evidence.Attempt {
				return ports.NodeEvidence{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
			}
			diff.Task = t.Task.ID
			fields["task_id"], err = json.Marshal(t.Task.ID)
			if err != nil {
				return ports.NodeEvidence{}, err
			}
			fields["attempt_diff"], err = json.Marshal(diff)
			if err != nil {
				return ports.NodeEvidence{}, err
			}
			out.Evidence.Document, err = json.Marshal(fields)
			if err != nil {
				return ports.NodeEvidence{}, err
			}
		}
		if out.Evidence.Section == ports.EvidenceChecks {
			var check ports.CheckExecution
			if json.Unmarshal(out.Evidence.Document, &check) != nil || check.Task != local.ID {
				return ports.NodeEvidence{}, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
			}
			check.Task = t.Task.ID
			out.Evidence.Document, err = json.Marshal(check)
			if err != nil {
				return ports.NodeEvidence{}, err
			}
		}
		out.Evidence.Target = t.Task
	}
	if q.Status != nil {
		err = r.verification(ctx, local, out.Status, q.Status.CheckHistory)
	}
	return out, err
}

func (r LocalNodeRuntime) ApplyMemberControl(ctx context.Context, ex ports.ChildExecution, c ports.ParentCommand) (ports.ControlReceipt, error) {
	return r.Host.ApplyControl(ctx, ex.Child.Task, c.Kind, c.ID, c.Principal, c.Arguments)
}
func (r LocalNodeRuntime) ReconcileMemberControl(ctx context.Context, ex ports.ChildExecution, c ports.ParentCommand) (*ports.ControlReceipt, error) {
	return r.Host.ReconcileControl(ctx, ex.Child.Task, c.Kind, c.ID, c.Principal, c.Arguments, ex.Child.RunID)
}
func (r LocalNodeRuntime) ReadMemberEvidence(ctx context.Context, ex ports.ChildExecution, q ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	if q.Evidence != nil && q.Evidence.Section != nil && *q.Evidence.Section == ports.EvidenceVersionDiff && q.TimelineOptions() == nil {
		reader, ok := r.Host.(interface {
			ReadAcceptanceDelta(context.Context, ports.ChildSnapshot) (ports.EvidenceView, error)
		})
		if !ok {
			return ports.NodeEvidence{}, contract.Error(ports.ErrUnsupportedCapability, &ex.Child.Task.ID)
		}
		view, err := reader.ReadAcceptanceDelta(ctx, ex.Child)
		return ports.NodeEvidence{Evidence: &view}, err
	}
	q.TaskID = ex.Child.Task.ID
	if q.TimelineOptions() != nil {
		if _, err := r.Store.Task(ctx, q.TaskID); missing(err) {
			return unobservedTimeline(q)
		} else if err != nil {
			return ports.NodeEvidence{}, err
		}
	}
	out, err := r.Host.ReadEvidence(ctx, ex.Child.Task, bindEvidence(q))
	if err == nil && out.Diff != nil && out.Diff.Attempt != nil && !currentMemberAttempt(*out.Diff.Attempt, ex.Child) {
		out.Diff.Attempt.CurrentProduct, out.Diff.Attempt.CurrentRun = "", ""
	}
	if err == nil && q.Evidence != nil && q.Evidence.Attempt != nil && out.Evidence != nil {
		var fields map[string]json.RawMessage
		var diff ports.AttemptDiff
		if json.Unmarshal(out.Evidence.Document, &fields) != nil || json.Unmarshal(fields["attempt_diff"], &diff) != nil {
			return ports.NodeEvidence{}, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
		}
		if !currentMemberAttempt(diff, ex.Child) {
			diff.CurrentProduct, diff.CurrentRun = "", ""
			fields["attempt_diff"], err = json.Marshal(diff)
			if err != nil {
				return ports.NodeEvidence{}, err
			}
			out.Evidence.Document, err = json.Marshal(fields)
		}
	}
	if err != nil || q.Status == nil || out.Status == nil {
		return out, err
	}
	if err = r.verification(ctx, ex.Child.Task, out.Status, q.Status.CheckHistory); err != nil {
		return out, err
	}
	status := out.Status
	if status.Run == nil || ex.Child.RunID == nil || status.Run.Binding.RunID != *ex.Child.RunID ||
		status.Run.Binding.Task.ID != ex.Child.Task.ID {
		return out, nil
	}
	// The local run ledger carries the task ID. Its generation comes from the
	// exact PG run binding checked by the node before this read.
	run := *status.Run
	run.Binding.Task = ex.Child.Task
	status.Run = &run
	if proof := status.Execution.Handoff; proof != nil && proof.Binding.RunID == run.Binding.RunID && proof.Binding.Task.ID == run.Binding.Task.ID {
		bound := *proof
		bound.Binding.Task = ex.Child.Task
		status.Execution.Handoff = &bound
	}
	return out, nil
}

func currentMemberAttempt(diff ports.AttemptDiff, child ports.ChildSnapshot) bool {
	return child.RunID != nil && *child.RunID == diff.CurrentRun && diff.Generation != nil && *diff.Generation == child.Generation
}
