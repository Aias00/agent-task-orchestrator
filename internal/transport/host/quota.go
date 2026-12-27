package host

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// SetQuotaGrant is the trusted local CLI operation. The local resume
// permission is checked against the same target as a normal resume.
func (s *Services) SetQuotaGrant(ctx context.Context, id ports.TaskID, run ports.RunID, granted bool) (*ports.QuotaStatus, error) {
	if s.Local == nil || s.App == nil || s.App.NodeStore {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if !contract.ValidID(string(id), "task") || !contract.ValidID(string(run), "run") {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	if _, err := s.App.Authorization.Authorize(ctx, ports.AuthorityRequest{Caller: auth.LocalCaller(), Operation: ports.OpResume,
		Task: &ports.TaskTarget{TaskID: id}}); err != nil {
		return nil, err
	}
	if err := s.Local.SetQuotaGrant(ctx, id, run, granted); err != nil {
		return nil, err
	}
	active, err := s.Local.ActiveRunID(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.Local.QuotaStatus(ctx, id, active, time.Now())
}

func (s *Services) serveQuotaRecovery(ctx context.Context, report func(error)) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			now := time.Now()
			ids, err := s.Local.QuotaCandidates(ctx)
			if err != nil && ctx.Err() == nil {
				report(err)
			}
			for _, id := range ids {
				if err = s.TickQuotaRecovery(ctx, id, now); err != nil && ctx.Err() == nil {
					switch contract.PublicError(err).Code {
					case ports.ErrBusy, ports.ErrStaleRequest, ports.ErrBindingChanged, ports.ErrNotResumable,
						ports.ErrNotFound, ports.ErrStopped, ports.ErrForbidden, ports.ErrRequestConflict, ports.ErrInputPending:
					default:
						report(err)
					}
				}
			}
			timer.Reset(5 * time.Second)
		}
	}
}

// TickQuotaRecovery is a scheduler pass with an explicit observation clock.
// Durable prepares and launch reservations provide the concurrency fence.
func (s *Services) TickQuotaRecovery(ctx context.Context, id ports.TaskID, now time.Time) error {
	if s.Local == nil || s.App == nil || s.App.NodeStore {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	row, active, err := s.Local.WatchdogTarget(ctx, id)
	if err != nil || active == nil || row.Stop || row.Summary.Task.Kind != ports.StandaloneTask {
		return err
	}
	q, err := s.Local.QuotaStatus(ctx, id, &active.Binding.RunID, now)
	if err != nil || q == nil {
		return err
	}
	switch q.Recovery {
	case "due":
		if row.Worktree == nil || active.State != ports.RunSettled {
			return nil
		}
		wt, err := s.App.Worktrees.Verify(ctx, runtime.Worktree(*row.Worktree))
		if err != nil {
			return err
		}
		if s.App.Preflight != nil {
			if err := s.App.Preflight(ctx, row.Spec); err != nil {
				return err
			}
		}
		id, err := contract.NewID("run")
		if err != nil {
			return err
		}
		prep := ports.RunPreparation{Task: row.Summary.Task, RunID: ports.RunID(id), Kind: ports.RunResume, Frozen: row.Spec,
			ExpectedRowRevision: row.Revision, Worktree: &wt, Quota: &ports.QuotaResumeFence{Run: q.Run, Evidence: q.Evidence, Now: now}}
		_, err = s.Local.PrepareRun(ctx, prep)
		// The next pass handles launch, including when this scheduler exits
		// immediately after the write or a second scheduler wins the race.
		return err
	case "input_changed":
		return s.Local.CancelStaleQuotaPreparation(ctx, id, active.Binding.RunID)
	case "prepared", "reconciling":
		if q.ResumedRun == nil || *q.ResumedRun != active.Binding.RunID {
			return nil
		}
		prep := ports.RunPreparation{Task: row.Summary.Task, RunID: active.Binding.RunID, Kind: active.Kind,
			Frozen: row.Spec, Worktree: row.Worktree}
		if active.Launch != nil {
			_, err = s.App.Launcher.ReconcileLaunch(ctx, prep)
		} else if q.Authorization == "granted" && active.State == ports.RunLaunching {
			_, err = s.App.Launcher.Launch(ctx, prep)
		}
		return err
	default:
		return nil
	}
}
