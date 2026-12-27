package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// TaskBriefScope narrows discovery before any read limit. The host still
// authorizes each returned binding against the caller's current policy.
type TaskBriefScope struct {
	All           bool
	Repos         []ports.Repository
	WorkspaceDirs []string
}

type TaskBriefCandidate struct {
	Binding         ports.TaskBinding
	State           string
	Updated         time.Time
	Blocker         ports.ErrorCode
	Run             ports.RunID
	Phase           ports.RunState
	Observed        *time.Time
	Witnessed       bool
	Quiet           bool
	Stop            bool
	ManualCandidate bool
}

func (s *Local) TaskBriefCandidates(ctx context.Context, scope TaskBriefScope, limit int) (out []TaskBriefCandidate, err error) {
	repos, err := record.JSON(scope.Repos)
	if err != nil {
		return nil, err
	}
	workspaces, err := record.JSON(scope.WorkspaceDirs)
	if err != nil {
		return nil, err
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		history, err := hasTaskHistory(ctx, tx)
		if err != nil {
			return err
		}
		visibility := ""
		if history {
			visibility = ` AND COALESCE((SELECT action FROM task_history WHERE task_id=t.id AND axis='visibility' ORDER BY id DESC LIMIT 1),'')<>'archive'`
		}
		out, err = readRows(ctx, tx, func(row scanner) (r TaskBriefCandidate, err error) {
			r.Binding.Kind = ports.StandaloneTask
			var updated *float64
			var sampled *float64
			err = row.Scan(&r.Binding.ID, &r.Binding.Repository.Root, &r.Binding.Repository.Key,
				&r.State, &r.Blocker, &updated, &r.Run, &r.Phase, &r.Stop, &sampled, &r.Witnessed, &r.Quiet, &r.ManualCandidate)
			if updated != nil {
				r.Updated = record.Time(*updated)
			}
			r.Observed = record.StoredTime(sampled)
			return
		}, `SELECT t.id,t.repo_root,t.repo_key,t.status,COALESCE(t.reason,''),t.updated_at,
			COALESCE(r.id,''),COALESCE(r.phase,''),t.stop_requested,w.sampled_at,COALESCE(w.evidence_complete=1 AND w.sample_error IS NULL,0),
			EXISTS(SELECT 1 FROM watchdog_alerts a WHERE a.task_id=t.id AND a.run_id=r.id
				AND a.code='EXECUTION_STALLED' AND a.state='active' AND a.last_seen=w.sampled_at),
				CASE WHEN t.status='completed' AND r.id IS NOT NULL AND NOT t.stop_requested AND t.product_json IS NOT NULL THEN
					EXISTS(SELECT 1 FROM json_each(t.spec_json,'$.worker_contract.acceptance') c WHERE json_extract(c.value,'$.kind')='manual')
				ELSE 0 END AS manual_candidate
			FROM tasks t LEFT JOIN runs r ON r.id=t.active_run_id AND r.task_id=t.id
			LEFT JOIN watchdog_state w ON w.task_id=t.id AND w.run_id=r.id AND w.revision=t.revision
			WHERE t.origin_kind NOT IN ('child_task','cluster_workflow','cluster','cluster_host_git')
			AND (? OR EXISTS(SELECT 1 FROM json_each(?) v WHERE json_extract(v.value,'$.Root')=t.repo_root
				AND json_extract(v.value,'$.Key')=t.repo_key)
				OR EXISTS(SELECT 1 FROM json_each(?) v WHERE t.repo_root=v.value||'/'||t.id
					AND t.repo_key=t.repo_root||'/.git'))`+visibility+`
			ORDER BY CASE
				WHEN t.status IN ('waiting_input','needs_input','awaiting_acceptance') OR t.reason='MANUAL_REQUIRED' OR manual_candidate THEN 0
				WHEN t.status IN ('blocked','failed','unknown','dispatch_unknown') THEN 1
				WHEN t.status IN ('completed','passed','stopped','cancelled') THEN 3 ELSE 2 END,
				t.updated_at DESC,t.id LIMIT ?`, scope.All, repos, workspaces, limit)
		return err
	})
	return
}

func (s *Parents) TaskBriefParents(ctx context.Context, scope TaskBriefScope, limit int) (out []ports.TaskID, err error) {
	repos, err := record.JSON(scope.Repos)
	if err != nil {
		return nil, err
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = readRows(ctx, tx, func(row scanner) (id ports.TaskID, err error) {
			err = row.Scan(&id)
			return
		}, `SELECT id FROM workflows WHERE id LIKE 'task-%' AND COALESCE(json_extract(state_json,'$.cluster_mirror'),0)=0
			AND (? OR EXISTS(SELECT 1 FROM json_each(?) v WHERE json_extract(v.value,'$.Root')=
				COALESCE(NULLIF(json_extract(spec_json,'$.repo_root'),''),json_extract(spec_json,'$.parent.repo'))
				AND json_extract(v.value,'$.Key')=CASE WHEN COALESCE(json_extract(spec_json,'$.repo_root'),'')<>''
				THEN json_extract(spec_json,'$.repo_key') ELSE json_extract(spec_json,'$.parent.repo_key') END))
			ORDER BY CASE WHEN status IN ('waiting_input','awaiting_acceptance','blocked','failed') THEN 0
				WHEN status IN ('completed','passed','stopped','cancelled') THEN 2 ELSE 1 END,updated_at DESC,id LIMIT ?`,
			scope.All, repos, limit)
		return err
	})
	return
}

// LatestTaskEvent returns a reference without fetching any event payload.
func (s *Local) LatestTaskEvent(ctx context.Context, selection TaskEventSelection) (out int64, err error) {
	query := "SELECT COALESCE((SELECT id" + taskEventRows(selection)
	err = s.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, query+" ORDER BY id DESC LIMIT 1),0)", selection.Owner).Scan(&out)
	})
	return
}

func (s *Parents) LatestTaskEvent(ctx context.Context, selection TaskEventSelection) (out int64, err error) {
	subjects, err := record.JSON(selection.Subjects)
	if err != nil {
		return 0, err
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='lifecycle_parent')`).Scan(&exists); err != nil || !exists {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM lifecycle_parent WHERE parent=?
			AND task IN (SELECT value FROM json_each(?)) ORDER BY seq DESC LIMIT 1),0)`, selection.Owner, subjects).Scan(&out)
	})
	return
}
