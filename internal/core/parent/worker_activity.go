package parent

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (b LocalBackend) withWorkerActivity(ctx context.Context, t ports.TaskRecord, report ports.ChildReport) (ports.ChildReport, error) {
	reader, ok := b.Store.(interface {
		ReadWatchdog(context.Context, ports.TaskID) (*ports.WatchdogSample, []ports.WatchdogAlert, error)
	})
	if !ok {
		return report, nil
	}
	w, _, err := reader.ReadWatchdog(ctx, report.Run.Binding.Task.ID)
	if err != nil || w == nil || w.Run == nil || w.Revision != t.Revision ||
		w.At.Before(time.Now().Add(-ports.WorkerActivityTTL)) || w.At.After(time.Now()) ||
		w.Run.RunID != report.Run.Binding.RunID || !ports.Equal(w.Task.Generation, report.Run.Binding.Task.Generation) {
		return report, nil
	}
	fields := record.Get[record.Object](record.Object{"detail": w.Detail}, "detail")
	if record.Get[string](fields, "owner_disposition") != string(ports.ProcessLive) || record.Get[bool](fields, "sample_unavailable") {
		return report, nil
	}
	doc := reportFields(report)
	a := ports.WorkerActivity{Task: w.Task.ID, Run: w.Run.RunID, Generation: w.Task.Generation, At: w.At,
		FullRace: record.Get[*int](fields, "full_race_commands"), WorktreeChangeAt: record.Get[*time.Time](fields, "worktree_change_at")}
	if err := doc.Set("worker_activity", a); err != nil {
		return report, err
	}
	report.Document, err = contract.Encode(doc)
	return report, err
}

func saveWorkerActivity(node record.Object, member ports.ChildSnapshot, report ports.ChildReport) {
	a := record.Get[ports.WorkerActivity](reportFields(report), "worker_activity")
	if report.State != "running" || !a.Binds(member.Task.ID, report.Run.Binding.RunID, member.Generation, time.Now()) {
		return
	}
	previous := record.Get[ports.WorkerActivity](node, "worker_activity")
	if a.Run != previous.Run || a.At.After(previous.At) {
		_ = node.Set("worker_activity", a)
	}
}
