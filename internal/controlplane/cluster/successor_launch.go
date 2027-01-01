package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func successorSubmit(t ports.ClusterTask, c ports.CommandRecord) (*task.SuccessorSubmit, error) {
	if !t.Successor || c.Kind != ports.CommandSubmit && c.Kind != ports.CommandResume {
		return nil, nil
	}
	bad := contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	var fields map[string]json.RawMessage
	if json.Unmarshal(c.Payload, &fields) != nil {
		return nil, bad
	}
	if _, ok := fields["_successor_head"]; !ok {
		if c.Kind == ports.CommandResume {
			return nil, nil
		}
		return nil, bad
	}
	var sub task.SuccessorSubmit
	if json.Unmarshal(c.Payload, &sub) != nil || !task.ValidBudgetHead(sub.Head) || !contract.ValidSHA(sub.Intent) || !contract.ValidID(string(sub.Run), "run") ||
		sub.Head.Contract != t.Spec.Digest || sub.Head.Fence < 2 || c.TaskID != t.Task.ID || c.Version != t.Version || t.Desired != "run" || !t.Placement.Reserved {
		return nil, bad
	}
	want, err := task.ExecutionLocation(t.Task, sub.Head.Location.Site.Instance)
	if err != nil || sub.Head.Location != want || want.Site.Authority != ports.ClusterAuthority || want.Site.Node != t.Placement.Node || want.Local != t.Placement.LocalTaskID {
		return nil, bad
	}
	if sub.Reviewer != nil {
		doc, err := contract.CanonicalJSON(sub.Reviewer.Document)
		if err != nil {
			return nil, err
		}
		sub.Reviewer, err = contract.ReadFrozenReviewer(doc, sub.Reviewer.Digest)
		if err != nil {
			return nil, err
		}
	} else if t.Spec.Reviewer != nil {
		return nil, bad
	}
	return &sub, nil
}

type executionBudgetStore interface {
	PinnedExecutionBudget(context.Context, ports.TaskID) (*ports.BudgetHead, error)
	PinExecutionBudget(context.Context, ports.BudgetAuthority, ports.BudgetHead) error
}

func (r LocalNodeRuntime) syncBudget(ctx context.Context, t ports.ClusterTask, sub *task.SuccessorSubmit) error {
	store, ok := r.Store.(executionBudgetStore)
	if !ok && sub == nil && !t.Successor {
		return nil
	}
	if !ok {
		return contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
	}
	head, err := store.PinnedExecutionBudget(ctx, t.Placement.LocalTaskID)
	if err != nil {
		return err
	}
	if sub != nil {
		if head != nil && *head != sub.Head {
			return contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		head = &sub.Head
	}
	if head == nil {
		if t.Successor {
			return contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		return nil
	}
	loc, err := task.ExecutionLocation(t.Task, head.Location.Site.Instance)
	if err != nil || head.Location != loc || head.Contract != t.Spec.Digest {
		return contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	launcher, ok := r.Launcher.(interface{ ExecutionBudgetAuthority() ports.BudgetAuthority })
	if !ok {
		return contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
	}
	return store.PinExecutionBudget(ctx, launcher.ExecutionBudgetAuthority(), *head)
}

// The launch reservation is the last point at which a retry can prove that
// the process has never been issued. Anything later goes to reconciliation.
func (r LocalNodeRuntime) retrySuccessor(ctx context.Context, t ports.ClusterTask, j ports.JournalEntry) (bool, error) {
	if j.State != ports.EffectUnknown || !t.Successor || j.PreviousRunID != nil || j.Command.State != ports.CommandUnknown || j.Command.Version != t.Version || t.Desired != "run" {
		return false, nil
	}
	sub, err := successorSubmit(t, j.Command)
	if err != nil || sub == nil {
		return false, err
	}
	if j.RunID != nil && *j.RunID != sub.Run {
		return false, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	run, err := r.Store.Run(ctx, sub.Run)
	if missing(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if j.RunID == nil || run.Binding.Task.ID != t.Placement.LocalTaskID || run.Kind != ports.RunInitial {
		return false, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	return run.State == ports.RunLaunching && run.Launch == nil && run.Executor == nil && run.Child == nil && !run.Stop, nil
}

func (r LocalNodeRuntime) successorWorktree(ctx context.Context, t ports.ClusterTask) (ports.Worktree, error) {
	b := localBinding(t)
	wt, err := r.Git.ExpectedWorktree(b, t.Spec.Base)
	if err != nil {
		return wt, err
	}
	if _, err = os.Lstat(wt.Path); errors.Is(err, os.ErrNotExist) {
		return r.Git.Create(ctx, b, t.Spec)
	}
	if err != nil {
		return wt, err
	}
	return r.Git.VerifyUnstarted(ctx, wt)
}

func (r LocalNodeRuntime) successorPreparation(ctx context.Context, t ports.ClusterTask, sub *task.SuccessorSubmit, admission *StandaloneAdmission) (ports.RunPreparation, bool, error) {
	var empty ports.RunPreparation
	b := localBinding(t)
	bad := contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	row, err := r.localTask(ctx, t)
	existing := err == nil
	if missing(err) {
		err = admission.Prepare(ctx, func(fenced context.Context) error {
			wt, e := r.successorWorktree(fenced, t)
			if e != nil {
				return e
			}
			origin := "cluster"
			if t.Spec.Contract.CommitOnCompletion {
				origin = "cluster_host_git"
			}
			row, e = r.Store.CreateTask(fenced, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: b}, Spec: t.Spec, Reviewer: sub.Reviewer, Worktree: &wt, Origin: ports.SubmissionOrigin{Kind: origin}}})
			return e
		})
	}
	if err != nil {
		return empty, false, err
	}
	if row.Stop || row.Worktree == nil || row.WorktreeState != "present" || (row.Reviewer == nil) != (sub.Reviewer == nil) || row.Reviewer != nil && row.Reviewer.Digest != sub.Reviewer.Digest {
		return empty, false, bad
	}
	wt := *row.Worktree
	wt.Task = b
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	if existing {
		if _, err = r.Git.VerifyUnstarted(ctx, wt); err != nil {
			return empty, false, err
		}
	}
	p := ports.RunPreparation{Task: b, Kind: ports.RunInitial, RunID: sub.Run, Frozen: t.Spec, ExpectedRowRevision: row.Revision, Worktree: &wt}
	run, err := r.Store.Run(ctx, sub.Run)
	if missing(err) {
		if row.Summary.State != "queued" {
			return empty, false, bad
		}
		return p, false, r.syncBudget(ctx, t, sub)
	}
	if err != nil {
		return empty, false, err
	}
	if run.Binding.Task.ID != b.ID || run.Kind != ports.RunInitial || run.State != ports.RunLaunching || run.Launch != nil || run.Executor != nil || run.Child != nil || run.Stop {
		return empty, false, bad
	}
	store, ok := r.Store.(executionBudgetStore)
	if !ok {
		return empty, false, bad
	}
	pinned, err := store.PinnedExecutionBudget(ctx, b.ID)
	if err != nil {
		return empty, false, err
	}
	if pinned == nil || *pinned != sub.Head {
		return empty, false, bad
	}
	return p, true, nil
}
