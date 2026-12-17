package parent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

type ChildStore interface {
	ports.TaskRows
	ports.LocalRunTx
	ports.TaskMaterialTx
	ports.ProofReader
	CreateChildTask(context.Context, ports.TaskRecord, ports.IntegrationManifest) (ports.TaskRecord, error)
	VerifyChildManifest(context.Context, ports.TaskRecord, ports.IntegrationManifest) error
	ChildManifestMissing(context.Context, ports.TaskRecord, ports.IntegrationManifest) (bool, error)
	PrepareReadmittedChildRun(context.Context, ports.RunPreparation, ports.IntegrationManifest, *ports.RunID) (ports.RunRecord, error)
	ReplaceChildGeneration(context.Context, ports.TaskRecord, ports.TaskRecord, ports.IntegrationManifest) (ports.TaskRecord, error)
	StatusReviews(context.Context, ports.TaskRecord, *ports.RunID) (ports.JSONDocument, ports.JSONDocument, error)
}

// ChildRuntime uses the runtime's status/STOP and evidence paths. Inspect
// exposes the original current run and a positive idle witness, including
// pending dispatch, recovery, and child process state.
type ChildRuntime interface {
	Inspect(context.Context, ports.TaskBinding) (ports.StatusView, bool, error)
	Stop(context.Context, ports.TaskBinding, *ports.RunID) error
	Evidence(context.Context, ports.TaskBinding, ports.EvidenceRequest) (ports.EvidenceView, error)
}

type LocalBackend struct {
	Store    ChildStore
	Git      *gitops.Repository
	Launcher ports.RunLauncher
	Runtime  ChildRuntime
	// LaunchAuthority is supplied by NewLocalEngine for local parents. A
	// cluster node starts the prepared run through its PostgreSQL fence.
	LaunchAuthority LocalLaunchAuthority
	// Live synchronizes only the authorized current native run. It records
	// a grant/offer through the runtime's normal input path.
	Live             func(context.Context, ports.ChildExecution) error
	AdvanceHostCheck func(context.Context, ports.TaskBinding, ports.RunID) error
}

var _ ports.ChildBackend = LocalBackend{}

// SyncChildInputs prepares the generation before syncing the authoritative
// prefix. Callers serialize this with launch and STOP at the task owner.
func (b LocalBackend) SyncChildInputs(ctx context.Context, ex ports.ChildExecution) error {
	if _, err := b.prepare(ctx, ex); err != nil {
		return err
	}
	if err := b.SyncInputs(ctx, ex); err != nil {
		return err
	}
	return b.SyncLive(ctx, ex)
}

func (b LocalBackend) SyncLive(ctx context.Context, ex ports.ChildExecution) error {
	if ex.Child.Task.Kind == ports.FinalTask || ex.Child.State != "running" || ex.Child.RunID == nil ||
		ex.Frozen.Contract.Agent.Transport != ports.WorkerAppServer || len(ex.Inputs) == 0 {
		return nil
	}
	if b.Live == nil {
		return contract.Error(ports.ErrUnsupportedCapability, &ex.Child.Task.ID)
	}
	return b.Live(ctx, ex)
}

func (b LocalBackend) SyncInputs(ctx context.Context, ex ports.ChildExecution) error {
	p := ports.RunBinding{Task: ex.Child.Task}
	if ex.Child.RunID != nil {
		p.RunID = *ex.Child.RunID
	}
	return b.Store.SyncInputs(ctx, p, ex.Inputs)
}

func (b LocalBackend) PrepareChild(ctx context.Context, ex ports.ChildExecution) (ports.IntegrationManifest, error) {
	_, err := b.prepare(ctx, ex)
	return ex.Manifest, err
}

func generationCheckout(ex ports.ChildExecution, generation ports.Generation) ports.TaskID {
	if generation == 0 {
		return ex.Child.Task.ID
	}
	return record.StableTaskID(ex.Parent, fmt.Sprintf("execution/%s/%d", ex.Child.Task.ChildName, generation))
}

func (b LocalBackend) prepare(ctx context.Context, ex ports.ChildExecution) (ports.TaskRecord, error) {
	ch := ex.Child
	var empty ports.TaskRecord
	if ch.Task.ParentID == nil || *ch.Task.ParentID != ex.Parent || ch.Task.Generation == nil || *ch.Task.Generation != ch.Generation ||
		ex.Frozen.Base == "" || ex.Manifest.Base == "" ||
		ch.Task.Kind != ports.FinalTask && ex.Frozen.Base != ex.Manifest.Base {
		return empty, contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
	}
	manifest, err := ReadManifest(ex.Manifest.Document)
	if err != nil || manifest.Digest != ex.Manifest.Digest || manifest.Base != ex.Manifest.Base ||
		!record.Equal(manifest.InputTree, ex.Manifest.InputTree) {
		return empty, contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
	}
	ex.Manifest = manifest
	current, err := b.Store.Task(ctx, ch.Task.ID)
	absent := isAbsent(err)
	if err != nil && !absent {
		return empty, err
	}
	checkout := generationCheckout(ex, ch.Generation)
	if !absent {
		if current.Origin.Kind != "child_task" || current.Summary.Task.Repository.Key != ex.Frozen.Repo.Key ||
			current.Summary.Task.Repository.Root != ex.Frozen.Repo.Root || current.Worktree == nil {
			return empty, contract.Error(ports.ErrTaskIDCollision, &ch.Task.ID)
		}
		if filepath.Base(current.Worktree.Path) == string(checkout) {
			if current.Spec.Digest != ex.Frozen.Digest {
				return empty, contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
			}
			current.Summary.Task = ch.Task
			current.Summary.Task.Repository = ex.Frozen.Repo
			if _, err := b.checkExistingAdmission(ctx, ex, current); err != nil {
				return empty, err
			}
			return current, nil
		}
		if err := b.checkGenerationReplacement(ctx, ex, current); err != nil {
			return empty, err
		}
	}
	worktreeTask := ch.Task
	worktreeTask.Repository = ex.Frozen.Repo
	// A replacement keeps the public task ID and uses a generation-scoped branch.
	worktreeTask.LocalTaskID = &checkout
	wt, err := b.Git.ExpectedWorktree(worktreeTask, ex.Manifest.Base)
	if err != nil {
		return empty, err
	}
	if _, err = os.Lstat(wt.Path); os.IsNotExist(err) {
		checkoutSpec := ex.Frozen
		checkoutSpec.Base = ex.Manifest.Base
		wt, err = b.Git.Create(ctx, worktreeTask, checkoutSpec)
	} else if err == nil {
		wt, err = b.Git.Verify(ctx, wt)
	}
	if err != nil {
		return empty, err
	}
	if wt.Head == nil || *wt.Head != ex.Manifest.Base {
		return empty, contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
	}
	if tree, err := localGit(ctx, wt.Path, "rev-parse", "--verify", string(*wt.Head)+"^{tree}"); err != nil ||
		!contract.ValidOID(ports.GitOID(tree)) || ex.Manifest.InputTree != nil && tree != string(*ex.Manifest.InputTree) {
		return empty, contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
	}
	// Final verification runs on the integrated HEAD with the original base
	// in the durable task and product contracts so guardrails see the sum.
	wt.Base = ex.Frozen.Base
	task := ch.Task
	task.LocalTaskID = nil
	task.Repository = ex.Frozen.Repo
	next := ports.TaskRecord{Summary: ports.TaskSummary{Task: task, State: "queued"}, Spec: ex.Frozen,
		Worktree: &wt, Reviewer: ex.Frozen.Reviewer, Origin: ports.SubmissionOrigin{Kind: "child_task"}}
	if absent {
		return b.Store.CreateChildTask(ctx, next, ex.Manifest)
	}
	return b.Store.ReplaceChildGeneration(ctx, current, next, ex.Manifest)
}

func (b LocalBackend) PrepareRun(ctx context.Context, ex ports.ChildExecution, kind ports.RunKind, run ports.RunID) (ports.RunPreparation, error) {
	t, err := b.prepare(ctx, ex)
	if err != nil {
		return ports.RunPreparation{}, err
	}
	ch := ex.Child
	task := ch.Task
	task.LocalTaskID = nil
	task.Repository = ex.Frozen.Repo
	wt := *t.Worktree
	wt.Task = task
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	checkout := generationCheckout(ex, ch.Generation)
	wt.Task.LocalTaskID = &checkout
	p := ports.RunPreparation{Task: task, RunID: run, Kind: kind, ExpectedRowRevision: t.Revision, Frozen: ex.Frozen, Worktree: &wt,
		VerificationOnly: ch.Task.Kind == ports.FinalTask}
	if kind == ports.RunRecheck {
		fields := record.Get[record.Object](record.Object{"child": ch.Document}, "child")
		p.ChecksOnly = record.Get[bool](fields, "checks_only")
	}
	missing, err := b.Store.ChildManifestMissing(ctx, t, ex.Manifest)
	if err != nil {
		return p, err
	}
	if missing {
		_, err = b.Store.PrepareReadmittedChildRun(ctx, p, ex.Manifest, ch.RunID)
	} else if kind == ports.RunResume && t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrHostCheckHandoffPending {
		err = b.prepareHostCheckResume(ctx, ex, t, p)
	} else {
		_, err = b.Store.PrepareRun(ctx, p)
	}
	return p, err
}

func (b LocalBackend) LaunchChild(ctx context.Context, ex ports.ChildExecution, kind ports.RunKind) (ports.RunID, error) {
	if b.LaunchAuthority == nil || b.Launcher == nil {
		return "", contract.Error(ports.ErrUnsupportedCapability, &ex.Child.Task.ID)
	}
	if ex.Control.Owner != "" || ex.Control.Fence != 0 || ex.Child.Task.Node != nil || ex.Control.ParentID != ex.Parent ||
		ex.Control.ChildName != ex.Child.Task.ChildName || ex.Control.Generation != ex.Child.Generation ||
		!record.Equal(ex.Control.RunID, ex.Child.RunID) || ex.Control.ManifestSHA == nil || *ex.Control.ManifestSHA != ex.Manifest.Digest ||
		(ex.Child.State != "launching" && ex.Child.State != "resuming") {
		return "", contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	id, err := record.ID("run")
	if err != nil {
		return "", err
	}
	run := ports.RunID(id)
	err = b.LaunchAuthority.WithLocalLaunchFence(ctx, ex.Control, ex.Child.Task.ID, func(c context.Context, snapshot ports.ParentSnapshot) error {
		current, err := Execution(snapshot, ex.Child.Task.ChildName, nil)
		if err != nil {
			return err
		}
		p, err := b.PrepareRun(c, current, kind, run)
		if err != nil {
			return err
		}
		launch, err := b.Launcher.Launch(c, p)
		if err != nil {
			return err
		}
		if launch.State != ports.EffectApplied {
			return contract.Error(ports.ErrExecutionUnknown, &ex.Child.Task.ID)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return run, nil
}

func (b LocalBackend) QueryChild(ctx context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	return b.queryChild(ctx, ex, false)
}

func (b LocalBackend) QueryLegacyChild(ctx context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	return b.queryChild(ctx, ex, true)
}

func (b LocalBackend) queryChild(ctx context.Context, ex ports.ChildExecution, legacy bool) (ports.ChildReport, error) {
	// The remote parent can wait using the same bound read as the local scheduler.
	if !legacy && ex.Authority != nil && ex.Authority.Stop && ex.Child.State == "unknown" {
		if run := b.boundStopRecoveryRun(ctx, ex); run != nil {
			reason := ports.ErrExecutionUnknown
			report, err := childReport("unknown", run, nil, ports.InputProgress{}, false, false, &reason)
			if err != nil {
				return report, err
			}
			fields := reportFields(report)
			if err := fields.Set(stopRecoveryPendingField, true); err != nil {
				return report, err
			}
			report.Document, err = contract.Encode(fields)
			return report, err
		}
	}
	t, err := b.Store.Task(ctx, ex.Child.Task.ID)
	if isAbsent(err) {
		return childReport("absent", nil, nil, ports.InputProgress{}, true, false, nil)
	}
	if err != nil {
		return ports.ChildReport{}, err
	}
	if legacy {
		if t.Origin.Kind != "child_task" {
			return ports.ChildReport{}, contract.Error(ports.ErrTaskIDCollision, &ex.Child.Task.ID)
		}
		replaced, err := b.legacyQueryBinding(ex, t)
		if err != nil {
			return ports.ChildReport{}, err
		}
		if replaced {
			status, idle, err := b.Runtime.Inspect(ctx, ex.Child.Task)
			if err != nil {
				return ports.ChildReport{}, err
			}
			if !idle || status.Run != nil && status.Run.State != ports.RunSettled {
				reason := ports.ErrCleanupBlocked
				return childReport("unknown", nil, nil, ports.InputProgress{}, false, false, &reason)
			}
			return childReport("prepared", nil, nil, ports.InputProgress{}, true, false, nil)
		}
	}
	if t.Origin.Kind != "child_task" || t.Worktree == nil || t.Summary.Task.Repository.Key != ex.Frozen.Repo.Key {
		return ports.ChildReport{}, contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	checkout := generationCheckout(ex, ex.Child.Generation)
	if filepath.Base(t.Worktree.Path) != string(checkout) {
		if ex.Child.RunID == nil && ex.Child.Generation > 0 {
			return childReport("absent", nil, nil, ports.InputProgress{}, true, false, nil)
		}
		return ports.ChildReport{}, contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	if ex.Manifest.Base != "" && t.Spec.Digest != ex.Frozen.Digest {
		return ports.ChildReport{}, contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	status, idle, err := b.Runtime.Inspect(ctx, ex.Child.Task)
	if err != nil {
		return ports.ChildReport{}, err
	}
	r := status.Run
	inputs := status.Execution.Inputs
	if r == nil {
		if !idle {
			return childReport("unknown", nil, nil, inputs, false, false, status.Task.Blocker)
		}
		return childReport("prepared", nil, nil, inputs, true, false, nil)
	}
	// The physical row was verified above against the generation checkout.
	copy := *r
	copy.Binding.Task = ex.Child.Task
	r = &copy
	reportForRun := func(state string, p *ports.Product, notIssued, open bool, reason *ports.ErrorCode) (ports.ChildReport, error) {
		report, err := childReport(state, r, p, inputs, notIssued, open, reason)
		if err != nil || legacy {
			return report, err
		}
		if g := status.HostCheckHandoff; g.BindsRun(&r.Binding.RunID) && g.Phase != "" {
			summary := g.Summary()
			report.HostCheck = &summary
		}
		report, err = withActionItems(report, status)
		if err == nil && state == "blocked" && ex.Child.Task.Kind == ports.FinalTask {
			report, err = withFinalCandidate(t.Product, status, ex.Manifest, report)
		}
		if err != nil || state != "running" {
			return report, err
		}
		return b.withWorkerActivity(ctx, t, report)
	}
	if !idle || r.State != ports.RunSettled {
		state := "unknown"
		if r.State == ports.RunRunning && status.Execution.Current && status.Execution.Activity == ports.ObservationWitnessed {
			state = "running"
		}
		return reportForRun(state, nil, false, false, status.Task.Blocker)
	}
	verifiedState := status.Task.State == "completed" || status.Task.State == "awaiting_acceptance" ||
		status.Task.Blocker != nil && *status.Task.Blocker == "MANUAL_REQUIRED"
	if legacy {
		verifiedState = status.Task.State == "completed" && status.Task.Blocker == nil && r.Outcome != nil && *r.Outcome == "completed"
	}
	if (!t.Stop || legacy) && verifiedState {
		if t.Product == nil || t.Product.Run.RunID != r.Binding.RunID {
			reason := ports.ErrInvalidEvidence
			return reportForRun("blocked", nil, false, false, &reason)
		}
		product := *t.Product
		if product.Run.Attempt != 0 && product.Run.Attempt != r.Binding.Attempt {
			reason := ports.ErrInvalidEvidence
			return reportForRun("blocked", nil, false, false, &reason)
		}
		if err = b.requirePass(ctx, ex, t, r, &product, legacy); err != nil {
			reason := code(err)
			return childReport("blocked", r, nil, inputs, false, false, &reason)
		}
		// The verified settled run supplies the logical task, owner and attempt.
		product.Run = r.Binding
		report, err := reportForRun("verified", &product, false, false, nil)
		if err != nil {
			return report, err
		}
		if ex.Child.Task.Kind == ports.FinalTask && ex.Manifest.InputTree == nil {
			tree, err := localGit(ctx, ex.Frozen.Repo.Root, "rev-parse", "--verify", string(ex.Manifest.Base)+"^{tree}")
			if err != nil || !contract.ValidOID(ports.GitOID(tree)) {
				return report, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
			}
			fields := reportFields(report)
			_ = fields.Set("legacy_input_tree", tree)
			report.Document, err = contract.Encode(fields)
			return report, err
		}
		return report, nil
	}
	var open bool
	if status.Task.State == "waiting_input" {
		state := "open"
		qs, err := b.Store.Questions(ctx, &ex.Child.Task.ID, &state)
		if err != nil {
			return ports.ChildReport{}, err
		}
		open = len(qs) > 0
	}
	state := string(status.Task.State)
	if state != "waiting_input" && state != "stopped" {
		state = "blocked"
	}
	fields := record.Get[record.Object](record.Object{"child": ex.Child.Document}, "child")
	prior := record.Get[ports.RunID](fields, "resume_from")
	notIssued := ex.Control.Owner == "" && prior != "" && prior == r.Binding.RunID
	return reportForRun(state, nil, notIssued, open, status.Task.Blocker)
}

func (b LocalBackend) requirePass(ctx context.Context, ex ports.ChildExecution, t ports.TaskRecord, run *ports.RunRecord, p *ports.Product, legacy bool) error {
	id := ex.Child.Task.ID
	bad := contract.Error(ports.ErrChecksRequired, &id)
	if run.FinishedAt == nil || run.Outcome == nil || *run.Outcome != "completed" || run.Stop && !legacy {
		return bad
	}
	qs, err := b.Store.Questions(ctx, &id, nil)
	if err != nil {
		return err
	}
	for _, q := range qs {
		if q.State == "open" {
			return bad
		}
	}
	wt := childWorktree(ex, t)
	if err := verification.RequireCheckFiles(ctx, b.Git, wt, t.Spec); err != nil {
		return err
	}
	current, err := b.Git.Snapshot(ctx, wt)
	if err != nil {
		return err
	}
	if current.ID != p.ID {
		return contract.Error(ports.ErrProductChanged, &id)
	}
	if rules := ex.Frozen.Guardrails; len(rules.ProtectedPaths) > 0 || len(rules.ForbidDeletePaths) > 0 {
		diff, err := b.Git.FullDiff(ctx, wt)
		if err != nil {
			return err
		}
		if len(gitops.GuardrailViolations(rules, diff.Files)) > 0 {
			return contract.Error(ports.ErrGuardrailViolation, &id)
		}
	}
	criteria := map[string]bool{}
	for _, c := range ex.Frozen.Contract.Acceptance {
		if c.Kind == ports.CommandCriterion {
			criteria[c.ID] = true
		}
	}
	checks, err := b.Store.CurrentChecks(ctx, id, &run.Binding.RunID)
	if err != nil {
		return err
	}
	if len(checks) != len(criteria) {
		return bad
	}
	receipts := make([]string, 0, len(checks))
	for _, check := range checks {
		proof := check.Proof
		bind := proof.Binding
		if !criteria[check.Criterion] || check.State != "passed" || check.Superseded || proof.Source != ports.ProofHostCheck ||
			proof.ReceiptID == "" || bind.TaskID != id || !record.Equal(bind.RunID, &run.Binding.RunID) ||
			run.Binding.Attempt > 0 && !record.Equal(bind.Attempt, &run.Binding.Attempt) ||
			bind.ProductID != nil && *bind.ProductID != p.ID || bind.Base != nil && *bind.Base != p.Base ||
			bind.Generation != nil && *bind.Generation != ex.Child.Generation {
			return bad
		}
		if t.Spec.CheckFiles != nil && (check.CheckFilesSHA256 != t.Spec.CheckFilesDigest() || check.Delegated != nil ||
			proof.Event == nil || bind.ProductID == nil || bind.Base == nil || !record.Equal(bind.Generation, &ex.Child.Generation) ||
			bind.Input == nil || p.InputRevision == nil || p.InputSHA256 == nil ||
			bind.Input.Revision != *p.InputRevision || bind.Input.Digest != *p.InputSHA256) {
			return bad
		}
		delete(criteria, check.Criterion)
		receipts = append(receipts, proof.ReceiptID)
	}
	digest, err := contract.ProductChecksDigest(receipts)
	if err != nil || digest != p.ChecksSHA256 && !(len(receipts) == 0 && p.ChecksSHA256 == "") {
		return bad
	}
	if t.Reviewer != nil {
		if len(t.Reviewer.Members) == 0 {
			review, _, err := b.Store.StatusReviews(ctx, t, &run.Binding.RunID)
			if err != nil {
				return err
			}
			fields := record.Get[record.Object](record.Object{"review": review}, "review")
			if !record.Get[bool](fields, "approval_usable") ||
				legacy && !record.Get[bool](fields, "current") {
				return bad
			}
			return nil
		}
		group, err := b.Store.ReadReviewGroup(ctx, id, nil)
		if err != nil {
			return err
		}
		if group == nil || group.Binding.Run.Task.ID != id || group.Binding.Product != p.ID ||
			group.Binding.ConfigSHA != t.Reviewer.Digest || group.State != "completed" ||
			group.Verdict == nil || group.Verdict.Verdict != "approve" {
			return bad
		}
		if legacy && group.Binding.Run.RunID != run.Binding.RunID {
			return bad
		}
		_, panel, err := b.Store.StatusReviews(ctx, t, &run.Binding.RunID)
		if err != nil {
			return err
		}
		fields := record.Get[record.Object](record.Object{"panel": panel}, "panel")
		if !record.Get[bool](fields, "approval_usable") {
			return bad
		}
	}
	return nil
}

func childWorktree(ex ports.ChildExecution, t ports.TaskRecord) ports.Worktree {
	wt := *t.Worktree
	wt.Task = ex.Child.Task
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	checkout := generationCheckout(ex, ex.Child.Generation)
	wt.Task.LocalTaskID = &checkout
	return wt
}

func childReport(state string, r *ports.RunRecord, p *ports.Product, inputs ports.InputProgress, notIssued, open bool, reason *ports.ErrorCode) (ports.ChildReport, error) {
	fields := map[string]any{"state": state, "dispatch_not_issued": notIssued, "open_questions": open, "error": reason}
	if r != nil {
		fields["run_id"] = r.Binding.RunID
		if r.State == ports.RunSettled && r.FinishedAt != nil {
			fields["settled_at"] = float64(r.FinishedAt.UnixNano()) / 1e9
		}
	}
	doc, err := contract.Encode(fields)
	return ports.ChildReport{State: state, Run: r, Product: p, Inputs: inputs, Document: doc}, err
}

func (b LocalBackend) StopChild(ctx context.Context, ex ports.ChildExecution) error {
	t, err := b.Store.Task(ctx, ex.Child.Task.ID)
	if isAbsent(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if t.Origin.Kind != "child_task" || t.Worktree == nil || t.Summary.Task.Repository.Key != ex.Frozen.Repo.Key {
		return contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	expected := ex.Child.RunID
	gen := ex.Child.Generation
	if ex.Child.State == "resetting" {
		fields := record.Get[record.Object](record.Object{"child": ex.Child.Document}, "child")
		history := record.Get[[]record.Object](fields, "history")
		if len(history) == 0 || gen == 0 {
			return contract.Error(ports.ErrStateCorrupt, &ex.Child.Task.ID)
		}
		expected = record.Get[*ports.RunID](history[len(history)-1], "run_id")
		gen--
	}
	// A member can be rebuilt more than once without ever materializing every
	// intermediate generation. Only STOP a row that is actually active.
	if filepath.Base(t.Worktree.Path) != string(generationCheckout(ex, gen)) {
		status, idle, err := b.Runtime.Inspect(ctx, ex.Child.Task)
		if err != nil {
			return err
		}
		if idle && (status.Run == nil || status.Run.State == ports.RunSettled) {
			return nil
		}
		return contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	// STOP can follow a resumed spawn before the parent committed the new
	// run ID. Resolve the active generation under the caller's parent/host
	// task lock and pass the observed run to the runtime's STOP compare-and-set.
	if ex.Child.State == "resuming" || ex.Child.State == "unknown" || ex.Child.State == "launching" {
		report, err := b.QueryChild(ctx, ex)
		if err != nil {
			return err
		}
		if report.Run != nil {
			if !reportBinds(ex, report) {
				return contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
			}
			expected = &report.Run.Binding.RunID
		}
	}
	if err = b.Runtime.Stop(ctx, ex.Child.Task, expected); err != nil {
		return err
	}
	status, idle, err := b.Runtime.Inspect(ctx, ex.Child.Task)
	if err != nil {
		return err
	}
	if !idle || (status.Run != nil && status.Run.State != ports.RunSettled) {
		return contract.Error(ports.ErrCleanupBlocked, &ex.Child.Task.ID)
	}
	return nil
}

func (b LocalBackend) StopDescendants(ctx context.Context, ex ports.ChildExecution) (*ports.DescendantCleanup, error) {
	runtime, ok := b.Runtime.(interface {
		StopDescendants(context.Context, ports.TaskBinding, ports.RunID) (*ports.DescendantCleanup, error)
	})
	if !ok || ex.Child.RunID == nil {
		return nil, nil
	}
	t, err := b.Store.Task(ctx, ex.Child.Task.ID)
	if isAbsent(err) {
		return &ports.DescendantCleanup{Run: *ex.Child.RunID, Generation: ex.Child.Generation, Coverage: "unobserved"}, nil
	}
	if err != nil {
		return nil, err
	}
	if t.Origin.Kind != "child_task" || t.Worktree == nil || t.Summary.Task.Repository.Key != ex.Frozen.Repo.Key ||
		filepath.Base(t.Worktree.Path) != string(generationCheckout(ex, ex.Child.Generation)) {
		return &ports.DescendantCleanup{Run: *ex.Child.RunID, Generation: ex.Child.Generation, Coverage: "binding_mismatch"}, nil
	}
	return runtime.StopDescendants(ctx, ex.Child.Task, *ex.Child.RunID)
}

func (b LocalBackend) ExportChild(ctx context.Context, ex ports.ChildExecution) (ports.DependencyProduct, error) {
	var a ports.DependencyProduct
	r, err := b.QueryChild(ctx, ex)
	if err != nil {
		return a, err
	}
	if r.State != "verified" || !reportBinds(ex, r) || r.Run.State != ports.RunSettled {
		return a, contract.Error(ports.ErrProductChanged, &ex.Child.Task.ID)
	}
	if err = verifyProduct(ex, r); err != nil {
		return a, err
	}
	t, err := b.Store.Task(ctx, ex.Child.Task.ID)
	if err != nil {
		return a, err
	}
	if t.Worktree == nil || t.Stop || t.Product == nil || t.Product.ID != r.Product.ID ||
		t.Product.Run.RunID != r.Run.Binding.RunID || t.Spec.Digest != ex.Frozen.Digest {
		return a, contract.Error(ports.ErrProductChanged, &ex.Child.Task.ID)
	}
	wt := childWorktree(ex, t)
	legacy := false
	if pinned := ex.Child.Artifact; pinned != nil {
		if !artifactMatches(ex.Child, *pinned) || pinned.ProductID != r.Product.ID ||
			(r.Product.Tree != nil && pinned.Tree != *r.Product.Tree) {
			return a, contract.Error(ports.ErrProductChanged, &ex.Child.Task.ID)
		}
		child := record.Get[record.Object](record.Object{"child": ex.Child.Document}, "child")
		fields := record.Get[record.Object](child, "artifact")
		legacy = fields != nil && fields["generation"] == nil
	}
	p, err := b.Git.RetainWorkflowProduct(ctx, wt, *r.Product, ex.Child.Artifact, legacy)
	if err != nil {
		return a, err
	}
	if p.Commit == nil || p.Tree == nil {
		return a, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
	}
	if err = verification.RequireCheckFiles(ctx, b.Git, wt, t.Spec); err != nil {
		return a, err
	}
	if err = gitops.VerifyCheckTree(ctx, wt.Task.Repository, *p.Tree, t.Spec.CheckFiles); err != nil {
		return a, err
	}
	return ports.DependencyProduct{ChildName: ex.Child.Task.ChildName, TaskID: ex.Child.Task.ID, Generation: ex.Child.Generation, RunID: p.Run.RunID,
		ProductID: p.ID, Commit: *p.Commit, Tree: *p.Tree}, nil
}

func (b LocalBackend) SyncChildAcceptance(ctx context.Context, ex ports.ChildExecution, a ports.AcceptanceBinding) error {
	if ex.Child.Artifact == nil || !accepts(ex.Child, *ex.Child.Artifact, ex.Manifest) || *ex.Child.Approval != a {
		return contract.Error(ports.ErrBindingChanged, &ex.Child.Task.ID)
	}
	// The DAG's current acceptance receipt remains authoritative. The local task
	// proof producer reads it through parent membership rather than recording a
	// second human acceptance.
	return nil
}

func (b LocalBackend) ReadChildEvidence(ctx context.Context, ex ports.ChildExecution, r ports.EvidenceRequest) (ports.EvidenceView, error) {
	return b.Runtime.Evidence(ctx, ex.Child.Task, r)
}

func isAbsent(err error) bool {
	return code(err) == ports.ErrNotFound || errors.Is(err, sql.ErrNoRows)
}

// LocalLaunchAuthority holds the local parent's write boundary across the
// short start callback. RunID in the fence binds the checkpoint's prior run.
// Launch prepares the new run before entering and accounts for it separately.
// The callback must avoid parent storage operations and waiting for child ACK.
type LocalLaunchAuthority interface {
	WithLocalLaunchFence(context.Context, ports.ParentFence, ports.TaskID, func(context.Context, ports.ParentSnapshot) error) error
}
