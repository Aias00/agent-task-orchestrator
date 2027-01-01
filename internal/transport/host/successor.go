package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type SuccessorRequest = task.SuccessorRequest
type SuccessorPreview = task.SuccessorPreview

type successorAccess struct {
	target          ports.TaskBinding
	site            ports.ExecutionSite
	principal       ports.PrincipalID
	history         []ports.Participation
	policy, lineage ports.SHA256
	validate        func(context.Context, ports.FrozenSpec) error
}

func (a successorAccess) History(_ context.Context, b ports.TaskBinding, lineage ports.SHA256) ([]ports.Participation, ports.SHA256, error) {
	if !reflect.DeepEqual(a.target, b) || lineage != a.lineage {
		return nil, "", contract.Error(ports.ErrBindingChanged, nil)
	}
	hash, err := task.EvidenceDigest("successor_history/v1", []any{a.history, lineage})
	return a.history, hash, err
}

func (a successorAccess) Grant(_ context.Context, b ports.TaskBinding, slot ports.ParticipantSlot) (ports.RoleGrant, error) {
	if !reflect.DeepEqual(b, a.target) {
		return ports.RoleGrant{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	return ports.RoleGrant{ParticipantSlot: slot, Policy: a.policy, Principal: a.principal, Site: a.site, Repository: b.Repository.Key}, nil
}

func (a successorAccess) CheckPlacement(ctx context.Context, c ports.Caller, b ports.TaskBinding, spec ports.FrozenSpec, grant ports.RoleGrant) (ports.SHA256, error) {
	if c.Principal != a.principal || !reflect.DeepEqual(a.target, b) || spec.Repo.Key != b.Repository.Key || grant.Site != a.site || a.validate == nil {
		return "", contract.Error(ports.ErrForbidden, nil)
	}
	return a.policy, a.validate(ctx, spec)
}

func (q *LocalQueries) successorRead(ctx context.Context, c ports.Caller, b ports.TaskBinding) (sqlite.SuccessorRead, task.StandaloneSuccessorRead, successorAccess, error) {
	var read task.StandaloneSuccessorRead
	var access successorAccess
	src, err := q.Store.ReadStandaloneSuccessor(ctx, b)
	if err != nil {
		return src, read, access, err
	}
	if err = q.checkSuccessorExit(ctx, src.TakeoverRead); err != nil {
		return src, read, access, err
	}
	obs, err := q.stallObservation(ctx, b, nil)
	if err != nil {
		return src, read, access, err
	}
	if obs.Facts.Binding.Revision == nil || !reflect.DeepEqual(stallFence(obs), src.Snapshot.Version) {
		return src, read, access, contract.Error(ports.ErrStaleRequest, nil)
	}
	obs.Facts.Binding = src.Evidence.Binding
	view, err := presentation.StallView(b, obs, nil)
	if err != nil {
		return src, read, access, err
	}
	// The authenticated execution principal and placement are supplied by the
	// host. Neither one can be selected in the request document.
	policy, err := task.EvidenceDigest("successor_policy/v1", []any{c.Principal, c.Authority, c.Origin, b, src.Evidence.Location.Site, q.App.ActionPolicy.Decide(ports.PolicyTaskAdmission)})
	if err != nil {
		return src, read, access, err
	}
	history := append([]ports.Participation{}, src.Prior.Inventory...)
	history = append(history, src.Inventory...)
	access = successorAccess{target: b, principal: c.Principal, site: src.Evidence.Location.Site, policy: policy, lineage: src.Evidence.Version.History, history: history, validate: q.App.Preflight}
	read = task.StandaloneSuccessorRead{Record: src.Task, Facts: obs.Facts, Evidence: src.Evidence, Projection: view, Policy: policy}
	return src, read, access, nil
}

func (q *LocalQueries) Successor(ctx context.Context, c ports.Caller, action string, r SuccessorRequest) (any, error) {
	bad := contract.Error(ports.ErrUsage, nil)
	if q == nil || q.App == nil || q.Store == nil || q.App.NodeStore || c.Authority != ports.LocalAuthority {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	if !reflect.DeepEqual(c, auth.LocalCaller()) {
		return nil, contract.Error(ports.ErrForbidden, nil)
	}
	if action == "create" && (q.App.Locks == nil || q.App.Worktrees == nil || q.App.Launcher == nil) {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if !contract.ValidID(string(r.Task), "task") || r.Child != "" && !contract.ValidID(string(r.Child), "task") {
		return nil, bad
	}
	switch action {
	case "preview":
		if r.Expected != nil || r.Request != "" || r.Agent == nil {
			return nil, bad
		}
	case "create":
		if r.Expected == nil || r.Expected.Task != r.Task || r.Agent == nil || !contract.ValidRequestKey(string(r.Request)) {
			return nil, bad
		}
	case "lookup":
		if len(r.HandoffRefs) > 0 || r.Agent != nil || r.Reviewer != nil || r.Expected != nil || !contract.ValidRequestKey(string(r.Request)) {
			return nil, bad
		}
	default:
		return nil, bad
	}
	ctx = WithoutExecutionReplicas(ctx)
	target := ports.TaskTarget{TaskID: r.Task}
	if r.Child != "" {
		return q.memberSuccessor(ctx, c, action, r)
	}
	scope, err := q.authorizeScope(ctx, c, ports.OpEvidence, &target, nil)
	if err != nil {
		return nil, err
	}
	if scope.Task == nil || scope.Task.ID != r.Task || scope.Task.Kind != ports.StandaloneTask {
		return nil, contract.Error(ports.ErrParentTaskControl, &r.Task)
	}
	b := *scope.Task
	change := contract.SuccessorChange{Agent: r.Agent, Reviewer: r.Reviewer}
	intent, err := task.EvidenceDigest("successor_request/v1", []any{c.Authority, c.Principal, r.Request})
	if err != nil {
		return nil, err
	}
	id := ports.TaskID("task-" + intent[:32])
	digest, err := task.EvidenceDigest("successor_args/v1", r)
	if err != nil {
		return nil, err
	}
	if action != "preview" {
		if action == "create" {
			lock, err := runtime.WorktreeLockPath(q.App.StateRoot, id)
			if err != nil {
				return nil, err
			}
			lease, err := q.App.Locks.Acquire(ctx, lock+".admission", true)
			if err != nil {
				return nil, err
			}
			defer lease.Release()
			sourceLock, err := runtime.WorktreeLockPath(q.App.StateRoot, b.ID)
			if err != nil {
				return nil, err
			}
			sourceLease, err := q.App.Locks.Acquire(ctx, sourceLock+".successor", true)
			if err != nil {
				return nil, err
			}
			defer sourceLease.Release()
		}
		receipt, err := q.Store.SuccessorReceipt(ctx, id, intent)
		if err == nil {
			if receipt.Source != b.ID || action == "create" && receipt.Digest != digest {
				return nil, contract.Error(ports.ErrRequestConflict, nil)
			}
			if err = q.authorize(ctx, c, ports.OpEvidence, &ports.TaskTarget{TaskID: id}, nil); err != nil {
				return nil, err
			}
			if action == "create" {
				if err = task.CheckSuccessorScope(ctx, q.Auth, c, b, r.Reviewer != nil); err != nil {
					return nil, err
				}
				if err = q.recoverSuccessorLaunch(ctx, receipt); err != nil {
					return receipt, err
				}
			}
			return receipt, nil
		}
		if action == "lookup" || !ports.Is(err, ports.ErrNotFound) {
			return nil, err
		}
	}
	if err = q.App.ActionPolicy.Require(ports.PolicyTaskAdmission, &b.ID); err != nil {
		return nil, err
	}
	src, read, access, err := q.successorRead(ctx, c, b)
	if err != nil {
		return nil, err
	}
	if err = task.CheckTransferBudget(src.Budget); err != nil {
		return nil, err
	}
	if len(r.HandoffRefs) > 0 {
		witness, err := task.FreezeSuccessor(ctx, q.Auth, access, c, b, read.Record, change, read.Evidence.Version.History, read.Policy)
		if err != nil {
			return nil, err
		}
		if err = q.selectHandoff(ctx, c, &read, witness, r.HandoffRefs); err != nil {
			return nil, err
		}
	}
	if action == "preview" {
		expected, err := read.Preview(ctx, q.Auth, access, c, change)
		if err != nil {
			return nil, err
		}
		diff, err := contract.FreezeSuccessor(read.Record.Spec, read.Record.Reviewer, change, read.Policy)
		if err != nil {
			return nil, err
		}
		out := SuccessorPreview{Expected: expected, BudgetVersion: src.Budget.Version}
		for _, ref := range read.Evidence.References {
			if deliverable(ref) {
				out.HandoffOptions = append(out.HandoffOptions, ref)
			}
		}
		for _, field := range diff.Changes {
			out.Fields = append(out.Fields, field.Path)
		}
		return out, nil
	}
	seal, w, err := read.Confirm(ctx, q.Auth, access, c, change, *r.Expected)
	if err != nil {
		return nil, err
	}
	next := ports.TaskBinding{ID: id, Repository: b.Repository, Kind: ports.StandaloneTask, Owner: c.Principal}
	run, err := contract.NewID("run")
	if err != nil {
		return nil, err
	}
	spec := w.Contract.Spec
	wt, err := q.successorCheckout(ctx, next, spec, digest)
	if err != nil {
		return nil, err
	}
	prep := ports.RunPreparation{Task: next, Kind: ports.RunInitial, RunID: ports.RunID(run), Frozen: spec, Worktree: &wt}
	creation := ports.TaskCreation{Submitter: c, Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: next, State: "queued"}, Spec: spec, Reviewer: w.Contract.Reviewer, Origin: src.Task.Origin, Worktree: &wt}, Run: &prep}
	transfer := budget.FrozenTransfer{Intent: intent, Current: seal, Preview: seal, Old: src.Task, Change: change, Witness: w}
	receipt, err := q.Store.CreateSuccessor(ctx, src, creation, transfer, digest)
	if err != nil {
		return nil, err
	}
	ports.BindIngress(ctx, next, &prep.RunID, nil)
	_, err = q.App.Launcher.Launch(context.WithoutCancel(ctx), prep)
	if err != nil {
		return receipt, err
	}
	return receipt, nil
}

// Execution grants are recomputed inside the executor on every provider call.
// A persisted identity is evidence of who was selected, never a bearer token.
func (q *LocalQueries) RecheckExecutionGrant(ctx context.Context, run ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) error {
	loc := run.Head.Location
	if loc.Site.Authority == ports.ClusterAuthority {
		return q.RecheckClusterGrant(ctx, run, stage, member, config)
	}
	if loc.Key.Parent != "" {
		return q.RecheckMemberGrant(ctx, run, stage, member, config)
	}
	_, err := q.standaloneInvocation(ctx, run, stage, member, config)
	return err
}

func (q *LocalQueries) standaloneInvocation(ctx context.Context, run ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) ([]task.AttachmentItem, error) {
	loc := run.Head.Location
	ctx = WithoutExecutionReplicas(ctx)
	prior, current, err := q.Store.StandaloneGrant(ctx, run)
	if err != nil {
		return nil, err
	}
	c := auth.LocalCaller()
	if err = q.App.ActionPolicy.Require(ports.PolicyTaskAdmission, &loc.Local); err != nil {
		return nil, err
	}
	if c.Principal != prior.Operator {
		return nil, contract.Error(ports.ErrForbidden, nil)
	}
	old, err := q.Store.Task(ctx, prior.Subject.ID)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(old.Summary.Task, prior.Subject) || current.Summary.Task.Repository != prior.Subject.Repository {
		return nil, contract.Error(ports.ErrBindingChanged, nil)
	}
	var doc struct {
		Worker struct {
			Agent ports.JSONDocument `json:"agent"`
		} `json:"worker_contract"`
	}
	if json.Unmarshal(current.Spec.Document, &doc) != nil {
		return nil, contract.Error(ports.ErrStateCorrupt, nil)
	}
	change := contract.SuccessorChange{Agent: doc.Worker.Agent}
	if prior.ReplacedReviewer && current.Reviewer != nil {
		change.Reviewer = current.Reviewer.Document
	}
	policy, err := task.EvidenceDigest("successor_policy/v1", []any{c.Principal, c.Authority, c.Origin, prior.Subject, loc.Site, q.App.ActionPolicy.Decide(ports.PolicyTaskAdmission)})
	if err != nil {
		return nil, err
	}
	access := successorAccess{target: prior.Subject, principal: c.Principal, site: loc.Site, policy: policy, lineage: prior.Lineage, history: prior.Inventory, validate: q.App.Preflight}
	w, err := task.FreezeSuccessor(ctx, q.Auth, access, c, prior.Subject, old, change, prior.Lineage, policy)
	if err != nil {
		return nil, err
	}
	if (current.Reviewer == nil) != (w.Contract.Reviewer == nil) {
		return nil, contract.Error(ports.ErrBindingChanged, nil)
	}
	if current.Reviewer != nil {
		// Stored records use a compact representation. Reparse the frozen
		// bytes before comparing them with the expanded contract.
		current.Reviewer, err = contract.ReadFrozenReviewer(current.Reviewer.Document, current.Reviewer.Digest)
		if err != nil {
			return nil, err
		}
	}
	if !reflect.DeepEqual(prior, w.IdentityArchive()) || w.Contract.Spec.Digest != current.Spec.Digest || !reflect.DeepEqual(w.Contract.Reviewer, current.Reviewer) {
		return nil, contract.Error(ports.ErrBindingChanged, nil)
	}
	if stage == ports.BudgetWorker && member == "" && w.Author.Config == config {
		return q.successorLeaves(ctx, c, access, run, w, w.Author)
	}
	if stage == ports.BudgetReviewCall {
		for _, grant := range w.Reviewers {
			if grant.Member != member {
				continue
			}
			config, err = successorReviewDigest(current.Reviewer, member, config)
			if err != nil {
				return nil, err
			}
			if grant.Config == config {
				return q.successorLeaves(ctx, c, access, run, w, grant)
			}
		}
	}
	return nil, contract.Error(ports.ErrForbidden, nil)
}

// Replaying create may complete an interrupted hand-off to the launcher.
// Once a launch token exists, only the original launch can be reconciled.
func (q *LocalQueries) recoverSuccessorLaunch(ctx context.Context, receipt sqlite.SuccessorReceipt) error {
	run, err := q.Store.Run(ctx, receipt.Run)
	if err != nil {
		return err
	}
	if run.State != ports.RunLaunching || run.Stop {
		return nil
	}
	if run.Binding.Task.ID != receipt.Target || run.Kind != ports.RunInitial || run.Preparation == nil || run.Preparation.Admission == nil || run.Preparation.Admission.Group != receipt.Group {
		return contract.Error(ports.ErrBindingChanged, &receipt.Target)
	}
	prep := ports.RunPreparation{Task: run.Binding.Task, RunID: receipt.Run, Kind: run.Kind}
	if run.Launch != nil || run.Executor != nil {
		_, err = q.App.Launcher.ReconcileLaunch(ctx, prep)
		return err
	}
	row, err := q.Store.Task(ctx, receipt.Target)
	if err != nil {
		return err
	}
	active, err := q.Store.ActiveRunID(ctx, receipt.Target)
	if err != nil {
		return err
	}
	if active == nil || *active != receipt.Run || row.Stop || row.Worktree == nil || row.Spec.Digest != run.Preparation.Admission.Head.Contract || !reflect.DeepEqual(row.Summary.Task, prep.Task) {
		return contract.Error(ports.ErrBindingChanged, &receipt.Target)
	}
	if err = q.App.ActionPolicy.Require(ports.PolicyTaskAdmission, &receipt.Target); err != nil {
		return err
	}
	placement := row.Spec
	placement.Reviewer = row.Reviewer
	if q.App.Preflight == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err = q.App.Preflight(ctx, placement); err != nil {
		return err
	}
	wt, err := q.verifyUnstarted(ctx, runtime.Worktree(*row.Worktree))
	if err != nil {
		return err
	}
	if wt.Head == nil || *wt.Head != row.Spec.Base {
		return contract.Error(ports.ErrBindingChanged, &receipt.Target)
	}
	prep.Frozen, prep.Worktree = row.Spec, &wt
	ports.BindIngress(ctx, prep.Task, &prep.RunID, nil)
	_, err = q.App.Launcher.Launch(context.WithoutCancel(ctx), prep)
	return err
}

func (q *LocalQueries) verifyUnstarted(ctx context.Context, wt ports.Worktree) (ports.Worktree, error) {
	v, ok := q.App.Worktrees.(interface {
		VerifyUnstarted(context.Context, ports.Worktree) (ports.Worktree, error)
	})
	if !ok {
		return wt, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return v.VerifyUnstarted(ctx, wt)
}

// Only the holder of the target admission lock can record a successful
// checkout. A failed database commit may leave it behind for exact replay.
func (q *LocalQueries) successorCheckout(ctx context.Context, b ports.TaskBinding, spec ports.FrozenSpec, digest ports.SHA256) (ports.Worktree, error) {
	lock, err := runtime.WorktreeLockPath(q.App.StateRoot, b.ID)
	if err != nil {
		return ports.Worktree{}, err
	}
	marker := lock + ".checkout"
	previous, err := platform.ReadRegularFile(marker, 64)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return ports.Worktree{}, err
	}
	if err == nil && string(previous) != string(digest) {
		return ports.Worktree{}, contract.Error(ports.ErrRequestConflict, nil)
	}
	wt, err := q.App.Worktrees.Create(ctx, b, spec)
	if ports.Is(err, ports.ErrBusy) && string(previous) == string(digest) {
		return q.verifyUnstarted(ctx, wt)
	}
	if err != nil {
		return wt, err
	}
	return wt, platform.WriteAtomicFile(marker, []byte(digest), true)
}

func successorReviewDigest(cfg *ports.ReviewerConfig, member string, config ports.SHA256) (ports.SHA256, error) {
	if cfg != nil && contract.ValidSHA(config) {
		if member == "" && len(cfg.Members) == 0 && cfg.Digest == config {
			return config, nil
		}
		for _, m := range cfg.Members {
			if member != "" && m.ID == member && m.ConfigSHA == config {
				return contract.Digest([]any{cfg.Digest, member, config})
			}
		}
	}
	return "", contract.Error(ports.ErrBindingChanged, nil)
}

func (q *LocalQueries) checkSuccessorExit(ctx context.Context, read sqlite.TakeoverRead) error {
	return q.Store.VerifySuccessorExit(ctx, read)
}

// Successor follows the same deployment selection as submission. Never fall
// back to a node ledger when a controller read or admission fails.
func (s *Services) Successor(ctx context.Context, c ports.Caller, action string, r SuccessorRequest) (any, error) {
	if s.Controller == nil {
		return s.Queries.Successor(ctx, c, action, r)
	}
	if c != auth.LocalCaller() {
		return nil, contract.Error(ports.ErrForbidden, nil)
	}
	cp, err := s.requestSession().OpenLocalController(ctx)
	if err != nil {
		return nil, err
	}
	c.Authority = ports.ClusterAuthority
	result, err := cp.Service.Successor(ctx, c, action, r)
	if err = errors.Join(err, cp.Close()); err != nil {
		return result, err
	}
	if receipt, ok := result.(task.ClusterSuccessorReceipt); ok && action == "create" {
		submission, e := s.dispatch(ctx, ports.SubmissionReceipt{Task: ports.TaskBinding{ID: receipt.Target}, Command: &receipt.Command}, false)
		if e != nil {
			return result, e
		}
		if !ports.Equal(submission.RunID, &receipt.Run) {
			return result, contract.Error(ports.ErrBindingChanged, &receipt.Target)
		}
	}
	return result, err
}
