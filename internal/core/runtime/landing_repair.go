package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

const landingRepairFeedback = "The host prepared a Git landing against the latest target in this task checkout. Resolve any text conflict markers, preserve the target's changes, and complete the original objective. Report a blocker if the correct resolution is uncertain. The host will verify the resulting product before publication."

type landingRepairProducts interface {
	RepairLanding(context.Context, ports.Worktree, *ports.GitCandidate, bool) (bool, error)
	RequireLandingResolution(context.Context, ports.Worktree) error
}

func (r *execution) landingRepair(ctx context.Context, refresh bool) (bool, error) {
	product, ok := r.engine.Products.(landingRepairProducts)
	if !ok || r.verificationOnly() || !r.task.Spec.Contract.CommitOnCompletion || r.binding.Task.Kind != ports.StandaloneTask {
		return false, nil
	}
	if err := r.requireRunning(ctx); err != nil {
		return false, err
	}
	var prior *ports.GitCandidate
	if !refresh && landingRepairCandidate(r.task.HostGit) {
		prior = &r.task.HostGit.Candidate
	}
	call, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	repair, err := product.RepairLanding(call, r.wt, prior, refresh)
	if err != nil {
		var blocked *ports.APIError
		if errors.As(err, &blocked) && blocked.Code == ports.ErrLandingRepairBlocked && blocked.Message == ports.LandingBudgetExhausted {
			r.noticeEvidence.Landing = "budget"
		}
	}
	if err != nil || !repair {
		return false, err
	}
	if err := r.requireRunning(ctx); err != nil {
		return false, err
	}
	return true, r.event(ctx, "landing_repair_prepared", map[string]any{"attempt": r.binding.Attempt})
}

func (r *execution) requireLandingResolution(ctx context.Context) error {
	product, ok := r.engine.Products.(landingRepairProducts)
	if !ok || !r.task.Spec.Contract.CommitOnCompletion || r.binding.Task.Kind != ports.StandaloneTask {
		return nil
	}
	call, cancel := short(ctx)
	defer cancel()
	return product.RequireLandingResolution(call, r.wt)
}

func (e *Executor) continueLanding(ctx context.Context, b ports.TaskBinding, settled ports.RunID, release func() error) error {
	if b.Kind != ports.StandaloneTask || b.Node != nil || e.HostCheckLauncher == nil {
		return nil
	}
	call, cancel := short(ctx)
	defer cancel()
	row, err := e.Rows.Task(call, b.ID)
	if err != nil {
		return err
	}
	if row.Stop || row.Summary.Blocker == nil ||
		(*row.Summary.Blocker != ports.ErrLandingRepairRequired && *row.Summary.Blocker != ports.ErrHostGitConflict) ||
		!landingRepairCandidate(row.HostGit) ||
		row.HostGit == nil || row.HostGit.Candidate.Run.RunID != settled {
		return nil
	}
	id, err := contract.NewID("run")
	if err != nil {
		return err
	}
	prep := ports.RunPreparation{Task: row.Summary.Task, RunID: ports.RunID(id), Kind: ports.RunResume,
		ExpectedRowRevision: row.Revision, Frozen: row.Spec}
	// PrepareRun acquires the same worktree lock. Its row revision and STOP
	// checks fence concurrent controls once the publishing run releases it.
	if err := release(); err != nil {
		return err
	}
	if _, err := e.Runs.PrepareRun(call, prep); err != nil {
		return err
	}
	result, err := e.HostCheckLauncher.Launch(ctx, prep)
	if result.State == ports.EffectApplied {
		return nil
	}
	return errors.Join(err, invalid(ports.ErrRequestUnresolved))
}

func landingRepairCandidate(h *ports.GitPublication) bool {
	return task.LandingRepairCandidate(h)
}
