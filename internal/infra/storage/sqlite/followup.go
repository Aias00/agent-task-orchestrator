package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.LocalFollowups = (*Local)(nil)

func (s *Local) recordFollowup(ctx context.Context, tx *sql.Tx, t ports.TaskRecord, intent ports.FollowupIntent) error {
	if !validFollowup(t, intent) || t.Summary.Task.Kind != ports.StandaloneTask {
		return record.Error(ports.ErrBindingChanged)
	}
	prev, err := s.task(ctx, tx, intent.After)
	if err != nil {
		return err
	}
	if !followupRepo(prev.TaskRecord, intent) || prev.Summary.Task.Kind != ports.StandaloneTask {
		return record.Error(ports.ErrBindingChanged)
	}
	_, err = s.event(ctx, tx, t.Summary.Task.ID, nil, "followup_queued", intent)
	return err
}

func validFollowup(t ports.TaskRecord, i ports.FollowupIntent) bool {
	return i.After != t.Summary.Task.ID && contract.ValidID(string(i.After), "task") &&
		contract.ValidID(string(i.Run), "run") && i.Version != "" && i.Spec == t.Spec.Digest && followupRepo(t, i)
}

func followupRepo(t ports.TaskRecord, i ports.FollowupIntent) bool {
	return t.Summary.Task.Repository.Key == i.Repo && t.Summary.Task.Repository.Root == i.Root
}

func followupIntent(ctx context.Context, tx *sql.Tx, id ports.TaskID) (*ports.FollowupIntent, ports.EventID, error) {
	var raw string
	var seq ports.EventID
	var count int
	err := tx.QueryRowContext(ctx, `SELECT detail_json,id,count(*) OVER () FROM events
		WHERE task_id=? AND kind='followup_queued' LIMIT 1`, id).Scan(&raw, &seq, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	intent, err := record.Decode[ports.FollowupIntent](raw)
	if err != nil || count != 1 {
		return nil, 0, record.Error(ports.ErrStateCorrupt)
	}
	return &intent, seq, nil
}

func (s *Local) followupWait(ctx context.Context, tx *sql.Tx, t taskRow, i ports.FollowupIntent, seq ports.EventID, version string) (string, error) {
	if !validFollowup(t.TaskRecord, i) {
		return "BINDING_CHANGED", nil
	}
	if i.Version != version {
		return "RUNTIME_MISMATCH", nil
	}
	prev, err := s.task(ctx, tx, i.After)
	if err != nil {
		return "", err
	}
	if !followupRepo(prev.TaskRecord, i) || prev.Summary.Task.Kind != ports.StandaloneTask {
		return "BINDING_CHANGED", nil
	}
	if reason, e := s.predecessorReady(ctx, tx, prev); e != nil || reason != "" {
		return reason, e
	}
	var earlier bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN tasks t ON t.id=e.task_id
		WHERE e.kind='followup_queued' AND e.id<? AND t.repo_key=? AND t.active_run_id IS NULL
		AND t.stop_requested=0)`, seq, i.Repo).Scan(&earlier)
	if err != nil || earlier {
		return "EARLIER_FOLLOWUP", err
	}
	return s.followupPeers(ctx, tx, i.Repo, t.Summary.Task.ID, i.After)
}
func (s *Local) predecessorReady(ctx context.Context, tx *sql.Tx, prev taskRow) (string, error) {
	if prev.Stop {
		return "PREDECESSOR_STOPPED", nil
	}
	if prev.Summary.State != "completed" && prev.Summary.State != "awaiting_acceptance" {
		return "PREDECESSOR_" + strings.ToUpper(string(prev.Summary.State)), nil
	}
	if prev.active == nil || prev.Product == nil || prev.Product.Run.RunID != *prev.active ||
		prev.Summary.Blocker != nil {
		return "PREDECESSOR_UNVERIFIED", nil
	}
	if err := s.idle(ctx, tx, prev); err != nil {
		return "PREDECESSOR_UNSETTLED", nil
	}
	run, err := s.run(ctx, tx, prev, *prev.active)
	if err != nil {
		return "", err
	}
	if run.Outcome == nil || *run.Outcome != "completed" || run.FinishedAt == nil || run.Executor == nil || run.Executor.Birth == "" {
		return "PREDECESSOR_UNVERIFIED", nil
	}
	return "", nil
}
func (s *Local) followupPeers(ctx context.Context, tx *sql.Tx, repo ports.RepoKey, id, after ports.TaskID) (string, error) {
	peers, err := readRows(ctx, tx, s.scanTask, "SELECT "+taskColumns+
		" FROM tasks WHERE repo_key=? AND active_run_id IS NOT NULL AND id NOT IN (?,?)", repo, id, after)
	if err != nil {
		return "", err
	}
	for _, peer := range peers {
		if err := s.idle(ctx, tx, peer); err != nil {
			return "REPOSITORY_BUSY", nil
		}
	}
	return "", nil
}

func (s *Local) requireFollowupReady(ctx context.Context, tx *sql.Tx, t taskRow, run ports.RunID, version string) error {
	i, seq, err := followupIntent(ctx, tx, t.Summary.Task.ID)
	if err != nil || i == nil {
		return err
	}
	if t.active == nil && run != i.Run {
		return record.Error(ports.ErrNotResumable)
	}
	reason, err := s.followupWait(ctx, tx, t, *i, seq, version)
	if err == nil && reason != "" {
		return contract.ErrorDetail(ports.ErrBusy, &t.Summary.Task.ID, reason)
	}
	return err
}

func (s *Local) requireInitialFollowupLaunch(ctx context.Context, tx *sql.Tx, t taskRow, i ports.LaunchIntent) error {
	f, seq, err := followupIntent(ctx, tx, t.Summary.Task.ID)
	if err != nil || f == nil || f.Run != i.Run.RunID {
		return err
	}
	reason, err := s.followupWait(ctx, tx, t, *f, seq, i.FollowupVersion)
	if err == nil && reason != "" {
		return contract.ErrorDetail(ports.ErrBusy, &t.Summary.Task.ID, reason)
	}
	return err
}

func (s *Local) Followup(ctx context.Context, id ports.TaskID, version string) (out *ports.FollowupStatus, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		i, seq, err := followupIntent(ctx, tx, id)
		if err != nil || i == nil {
			return err
		}
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		out = &ports.FollowupStatus{After: i.After, Sequence: seq}
		if t.active == nil && !t.Stop {
			out.Reason, err = s.followupWait(ctx, tx, t, *i, seq, version)
		}
		return err
	})
	return
}

func (s *Local) PendingFollowups(ctx context.Context) (ids []ports.TaskID, err error) {
	scan := func(r scanner) (id ports.TaskID, err error) {
		err = r.Scan(&id)
		return
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		ids, err = readRows(ctx, tx, scan, `SELECT t.id FROM tasks t CROSS JOIN events e ON e.task_id=t.id
			WHERE t.status='queued' AND t.stop_requested=0 AND e.kind='followup_queued'
			AND (t.active_run_id IS NULL OR (t.active_run_id=json_extract(e.detail_json,'$.run_id') AND NOT EXISTS(
			SELECT 1 FROM events l WHERE l.task_id=t.id AND l.run_id=t.active_run_id AND l.kind='run_launch_reserved')))
			ORDER BY e.id`)
		return err
	})
	return
}

func (s *Local) PrepareFollowup(ctx context.Context, id ports.TaskID, version string, manual bool) (out ports.RunPreparation, err error) {
	maintenance, err := lock(ctx, s.path+".maintenance.lock", false, true)
	if err != nil {
		return out, err
	}
	defer maintenance.Release()
	worktree, err := s.worktreeLock(ctx, id)
	if err != nil {
		return out, err
	}
	defer worktree.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		i, seq, err := followupIntent(ctx, tx, id)
		if err != nil {
			return err
		}
		if i == nil {
			return record.Error(ports.ErrNotResumable)
		}
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if !t.present || t.Stop && !manual || t.Summary.State != "queued" && !(manual && t.Summary.State == "stopped") {
			return record.Error(ports.ErrNotResumable)
		}
		reason, err := s.followupWait(ctx, tx, t, *i, seq, version)
		if err != nil {
			return err
		}
		if reason != "" {
			return contract.ErrorDetail(ports.ErrBusy, &id, reason)
		}
		if err := admission(ctx, tx); err != nil {
			return err
		}
		out = ports.RunPreparation{Task: t.Summary.Task, RunID: i.Run, Kind: ports.RunInitial,
			ExpectedRowRevision: t.Revision, Frozen: t.Spec, Worktree: t.Worktree, FollowupVersion: version}
		if t.active != nil {
			r, err := s.run(ctx, tx, t, *t.active)
			if err != nil {
				return err
			}
			if r.Binding.RunID != i.Run || r.State != ports.RunLaunching || r.Launch != nil || r.Executor != nil || r.Preparation == nil {
				return record.Error(ports.ErrNotResumable)
			}
			out.Kind = r.Kind
			return nil
		}
		if t.Stop {
			out.Kind = ports.RunResume
		}
		_, err = s.prepareRun(ctx, tx, out)
		return err
	})
	return
}
