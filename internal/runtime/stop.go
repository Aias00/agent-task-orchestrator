package runtime

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// Stopper settles a durable STOP after the owner and its recorded children have
// exited. It never signals a group whose identity cannot be established.
type Stopper struct {
	Rows      ports.TaskRows
	Runs      ports.LocalRunTx
	Inspector ports.ProcessInspector
	ACP       ports.ACPJournal
	Live      ports.LiveInputTx
}

func cleaned(s ports.ProcessDisposition) bool {
	return s == ports.ProcessAbsent || s == ports.ProcessExited || s == ports.ProcessOther
}

func stopGroup(ctx context.Context, inspector ports.ProcessInspector, g ports.ProcessGroup) (ports.ProcessDisposition, error) {
	if g.Leader.PID < 1 || g.Leader.Birth == "" || g.PGID < 1 {
		return ports.ProcessUnknown, invalid(ports.ErrCleanupBlocked)
	}
	obs, err := inspector.Inspect(ctx, g.Leader)
	if err != nil {
		return ports.ProcessUnknown, err
	}
	if obs.Disposition == ports.ProcessLive || obs.Disposition == ports.ProcessExited {
		if obs.GroupID == nil || *obs.GroupID != g.PGID {
			return ports.ProcessUnknown, invalid(ports.ErrCleanupBlocked)
		}
	}
	res, err := inspector.StopOwnedGroup(ctx, g, time.Second)
	if err != nil || !cleaned(res) {
		return ports.ProcessUnknown, invalid(ports.ErrCleanupBlocked)
	}
	return res, nil
}

func stopIdentity(ctx context.Context, inspector ports.ProcessInspector, id *ports.ProcessIdentity) error {
	if id == nil {
		return nil
	}
	_, err := stopGroup(ctx, inspector, ports.ProcessGroup{Leader: *id, PGID: id.PID})
	return err
}

func (s Stopper) Stop(ctx context.Context, req ports.StopRequest) (ports.ControlReceipt, error) {
	receipt, err := s.Runs.RequestStop(ctx, req)
	if err != nil {
		return receipt, err
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupWindow)
	defer cancel()
	task, err := s.Rows.Task(settle, req.TaskID)
	if err != nil || task.Summary.State == "completed" {
		return receipt, err
	}
	req.ExpectedRun = receipt.RunID
	if req.ExpectedRun == nil {
		return receipt, s.Runs.SettleStop(settle, req, ports.ProcessAbsent)
	}
	id := *req.ExpectedRun
	r, err := s.Rows.Run(settle, id)
	if err != nil {
		return receipt, err
	}
	if r.Binding.Task.ID != req.TaskID || !r.Stop {
		return receipt, invalid(ports.ErrBindingChanged)
	}
	// Give the protocol owner a bounded opportunity to interrupt, reap and
	// finish its pending receipts before using process-group cleanup.
	appServer := contract.EffectiveWorker(task.Spec.Contract).Transport == ports.WorkerAppServer
	grace := 250 * time.Millisecond
	if appServer || s.ACP != nil && hasACP(task.Reviewer) {
		grace = 4 * time.Second
	}
	until := time.Now().Add(grace)
	for r.State != ports.RunSettled && r.Executor != nil && time.Now().Before(until) {
		observation, observeErr := s.Inspector.Inspect(settle, *r.Executor)
		if observeErr != nil || observation.Disposition != ports.ProcessLive {
			break
		}
		if err = wait(settle, poll); err != nil {
			return receipt, err
		}
		r, err = s.Rows.Run(settle, id)
		if err != nil {
			return receipt, err
		}
	}
	if tx, ok := s.Runs.(ports.RunLaunchTx); ok && r.Launch != nil && !r.Launch.Claimed && r.Launch.Receipt.State == "" {
		launcher := r.Launch.Intent.Launcher
		observation, err := s.Inspector.Inspect(settle, launcher)
		if err == nil && observation.Identity == launcher && cleaned(observation.Disposition) {
			if _, err = tx.SettleRunLaunch(settle, ports.LaunchSettlement{Intent: r.Launch.Intent, State: ports.EffectUnknown, Process: r.Executor}); err == nil {
				r, err = s.Rows.Run(settle, id)
				if err != nil {
					return receipt, err
				}
			}
		}
	}
	if r.Executor == nil && (r.State == ports.RunLaunching && r.Preparation == nil ||
		r.Launch != nil && !r.Launch.Claimed && r.Launch.Receipt.State != ports.EffectNotIssued) {
		receipt.State = ports.EffectUnknown
		return receipt, s.Runs.SettleStop(settle, req, ports.ProcessUnknown)
	}
	if r.State != ports.RunSettled || r.Launch != nil && !r.Launch.Claimed && r.Launch.Receipt.State == ports.EffectUnknown && r.Executor != nil {
		// Check the recorded child while the executor can still help reap it,
		// then reconcile the latest child after shutting down the executor.
		_ = stopIdentity(settle, s.Inspector, r.Child)
		err = stopIdentity(settle, s.Inspector, r.Executor)
		if err == nil && r.Executor == nil && r.State != ports.RunLaunching {
			err = invalid(ports.ErrCleanupBlocked)
		}
	}
	if err == nil {
		r, err = s.Rows.Run(settle, id)
		if err == nil {
			err = stopIdentity(settle, s.Inspector, r.Child)
		}
	}
	if err == nil && s.ACP != nil && hasACP(task.Reviewer) {
		err = s.cleanACP(settle, req.TaskID, id)
	}
	if err != nil {
		receipt.State = ports.EffectUnknown
		return receipt, s.Runs.SettleStop(settle, req, ports.ProcessUnknown)
	}
	if exit, ok := s.Runs.(ports.VerificationExitTx); ok && r.Executor != nil {
		ref, attempt, err := exit.PendingVerification(settle, r.Binding)
		if err != nil {
			return receipt, err
		}
		if ref != nil {
			b := r.Binding
			b.Attempt = attempt
			if err = exit.SettleVerificationExit(settle, ports.VerificationExit{Run: b, Dispatch: *ref, Executor: *r.Executor, Reason: ports.ErrStopped}); err != nil {
				receipt.State = ports.EffectUnknown
			}
		}
	}
	if s.Live != nil && appServer {
		if err = s.Live.RevokeLiveInput(settle, r.Binding); err != nil {
			return receipt, err
		}
	}
	return receipt, s.Runs.SettleStop(settle, req, ports.ProcessExited)
}

func hasACP(cfg *ports.ReviewerConfig) bool {
	if cfg == nil {
		return false
	}
	if cfg.Agent.Kind == ports.ProviderACPX {
		return true
	}
	for _, m := range cfg.Members {
		if m.Agent.Kind == ports.ProviderACPX {
			return true
		}
	}
	return false
}

func (s Stopper) cleanACP(ctx context.Context, task ports.TaskID, run ports.RunID) error {
	pending, err := s.ACP.UnsettledACP(ctx, task)
	if err != nil || pending == nil {
		return err
	}
	d := pending.Dispatch
	if d.Intent.Binding.Run.RunID != run || d.Intent.Binding.Run.Task.ID != task ||
		d.LaunchID == "" || d.Process.Leader.Birth == "" {
		return invalid(ports.ErrCleanupBlocked)
	}
	process, err := stopGroup(ctx, s.Inspector, d.Process)
	if err != nil {
		return err
	}
	return s.ACP.RecordACPCleanup(ctx, d.Intent.RequestID, process, true)
}
