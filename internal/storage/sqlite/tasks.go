package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var _ ports.TaskRows = (*Local)(nil)

const taskColumns = `id,repo_root,repo_key,base_commit,branch,worktree_path,worktree_state,spec_json,spec_sha256,
	origin_kind,origin_session_id,status,reason,stop_requested,revision,active_run_id,product_json,acceptance_json,reviewer_json,stage_json,updated_at,
	spec_timeout_source,reviewer_sources_json,` + foregroundClosureColumn + `,created_at`

type taskRow struct {
	ports.TaskRecord
	times   ports.TaskLifecycleTimes
	active  *ports.RunID
	stage   *string
	present bool
	removed bool
}

func (s *Local) scanTask(row scanner) (taskRow, error) {
	var t taskRow
	var worktreeState, branch, spec string
	var path, product, acceptance, reviewer, reviewerSources, foregroundClosure *string
	var created, updated *float64
	err := row.Scan(&t.Summary.Task.ID, &t.Summary.Task.Repository.Root, &t.Summary.Task.Repository.Key, &t.Spec.Base, &branch, &path, &worktreeState,
		&spec, &t.Spec.Digest, &t.Origin.Kind, &t.Origin.SessionID, &t.Summary.State, &t.Summary.Blocker, &t.Stop, &t.Revision, &t.active,
		&product, &acceptance, &reviewer, &t.stage, &updated, &t.LegacySpecTimeoutSource, &reviewerSources, &foregroundClosure, &created)
	if err != nil {
		return t, err
	}
	if foregroundClosure != nil {
		closure, err := record.Decode[ports.ForegroundClosure](*foregroundClosure)
		if err != nil || closure.Version != 1 || closure.TaskID != t.Summary.Task.ID || t.active == nil || closure.RunID != *t.active ||
			closure.Source != "operator_attestation" || closure.Actor != "@local" || closure.RunOutcome == "" {
			return t, record.Error(ports.ErrStateCorrupt)
		}
		t.Summary.ForegroundClosure = &closure
	}
	if reviewerSources != nil {
		sources, e := record.Decode[record.Object](*reviewerSources)
		if e != nil {
			return t, e
		}
		t.LegacyReviewerSourcesRaw = record.Document(*reviewerSources)
		if sources != nil {
			t.LegacyReviewerSources = make(map[string]string, len(sources))
			for member, raw := range sources {
				var source *string
				if json.Unmarshal(raw, &source) == nil && source != nil {
					t.LegacyReviewerSources[member] = *source
				}
			}
		}
	}
	t.Summary.Task.Kind = ports.StandaloneTask
	if t.Origin.Kind == "child_task" || t.Origin.Kind == "cluster_workflow" {
		t.Summary.Task.Kind = ports.ChildTask
	}
	t.Spec, err = record.Frozen(s.codec, t.Summary.Task.Repository, t.Spec.Base, t.Spec.Digest, record.Document(spec))
	if err != nil {
		return t, err
	}
	t.times = ports.TaskLifecycleTimes{CreatedAt: record.StoredTime(created), UpdatedAt: record.StoredTime(updated)}
	if updated != nil {
		t.Summary.Updated = record.Time(*updated)
	}
	t.LegacyAdvisoryCompletion = t.Summary.State == "completed" && t.Summary.Blocker != nil && *t.Summary.Blocker == "CHECKS_FAILED"
	t.WorktreeState = worktreeState
	t.present = worktreeState == "present" && path != nil
	t.removed = worktreeState == "removed"
	if path != nil {
		t.Worktree = &ports.Worktree{Task: t.Summary.Task, Path: *path, Ref: "refs/heads/" + branchName(branch), Base: t.Spec.Base}
	}
	if reviewer != nil && *reviewer != "null" {
		t.Reviewer, err = record.Reviewer(s.codec, record.Document(*reviewer))
		if err != nil {
			return t, err
		}
	}
	if product != nil && *product != "null" {
		var wire struct {
			ID           ports.ProductID `json:"product_id"`
			RunID        ports.RunID     `json:"run_id"`
			ProducingRun ports.RunID     `json:"producing_run_id"`
			Attempt      ports.Attempt   `json:"attempt"`
			Base         ports.GitOID    `json:"base"`
			Tree         *ports.GitOID   `json:"tree"`
			Commit       *ports.GitOID   `json:"commit"`
			Retained     *ports.GitOID   `json:"retained_commit"`
			Fingerprint  ports.SHA256    `json:"checks_sha256"`
			Worktree     string          `json:"worktree"`
			Input        *struct {
				Revision ports.Revision `json:"revision"`
				SHA      ports.SHA256   `json:"sha256"`
				RunID    ports.RunID    `json:"run_id"`
			} `json:"task_input"`
		}
		if err = json.Unmarshal([]byte(*product), &wire); err != nil {
			return t, record.Error(ports.ErrStateCorrupt)
		}
		// Python child products recorded the producing run in task_input.
		// A recheck may retain a previous run's input snapshot.
		if wire.RunID == "" && t.Origin.Kind == "child_task" && path != nil && wire.Worktree == *path &&
			wire.Input != nil && t.active != nil && wire.Input.RunID == *t.active {
			wire.RunID = wire.Input.RunID
		}
		t.Product = &ports.Product{ID: wire.ID, Run: ports.RunBinding{Task: t.Summary.Task, RunID: wire.RunID},
			ProducingRun: wire.ProducingRun, ProducingAttempt: wire.Attempt, Base: wire.Base, Tree: wire.Tree, Commit: wire.Commit,
			RetainedCommit: wire.Retained, Branch: branch, ChecksSHA256: wire.Fingerprint, Document: record.Document(*product)}
		if wire.Input != nil {
			t.Product.InputRevision = &wire.Input.Revision
			t.Product.InputSHA256 = &wire.Input.SHA
		}
		if h, e := receiptFromProduct(t.Product); e == nil {
			state := ports.EffectUnknown
			switch h.State {
			case "completed":
				if !completedLandingMatches(t, h) {
					return t, record.Error(ports.ErrInvalidEvidence)
				}
				state = ports.EffectApplied
			case "blocked":
				state = ports.EffectRejected
			case "pending":
				if h.Commit == "" {
					state = ports.EffectPrepared
				}
			}
			t.HostGit = &ports.GitPublication{Candidate: ports.GitCandidate{Run: ports.RunBinding{Task: t.Summary.Task, RunID: h.Run}, Product: *t.Product, Ref: "refs/heads/" + h.Branch,
				Expected: h.Expected, Tree: h.Tree, Commit: h.Commit}, State: state, RefHead: h.Published, Reason: h.Reason,
				Landing: h.Landing, LegacyPushRun: h.LegacyPushRun, PushPending: h.Send != nil && !h.Send.Settled}
		}
	}
	if acceptance != nil && *acceptance != "null" {
		t.Acceptance = &ports.ControlReceipt{Task: t.Summary.Task, RunID: t.active, State: ports.EffectApplied, Detail: record.Document(*acceptance)}
	}
	return t, nil
}

func (s *Local) task(ctx context.Context, tx *sql.Tx, id ports.TaskID) (taskRow, error) {
	return s.scanTask(tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id=?", id))
}

func (s *Local) Task(ctx context.Context, id ports.TaskID) (out ports.TaskRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error { t, e := s.task(ctx, tx, id); out = t.TaskRecord; return e })
	return
}

func readRows[T any](ctx context.Context, tx *sql.Tx, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []T
	for rows.Next() {
		row, e := scan(rows)
		if e != nil {
			return nil, e
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *Local) Tasks(ctx context.Context, repo *ports.RepoKey) (out []ports.TaskRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, e := readRows(ctx, tx, s.scanTask, "SELECT "+taskColumns+" FROM tasks WHERE (? IS NULL OR repo_key=?) ORDER BY updated_at DESC,id", repo, repo)
		for _, r := range rows {
			out = append(out, r.TaskRecord)
		}
		return e
	})
	return
}

func (s *Local) ActiveRunID(ctx context.Context, id ports.TaskID) (run *ports.RunID, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT active_run_id FROM tasks WHERE id=?", id).Scan(&run)
	})
	return
}

const runColumns = `id,kind,phase,pid,pid_identity,child_pid,child_pid_identity,outcome,error_code,created_at,settled_at,timeout_seconds,timeout_source`

func scanRun(row scanner, t taskRow) (ports.RunRecord, error) {
	run := ports.RunRecord{Binding: ports.RunBinding{Task: t.Summary.Task}, Stop: t.Stop}
	var pid, child *int
	var birth, childBirth *string
	var started float64
	var finished *float64
	err := row.Scan(&run.Binding.RunID, &run.Kind, &run.State, &pid, &birth, &child, &childBirth, &run.Outcome, &run.Reason, &started, &finished, &run.LegacyTimeoutSeconds, &run.LegacyTimeoutSource)
	if err != nil {
		return run, err
	}
	run.LegacyTimeoutSource = knownTimeoutSource(run.LegacyTimeoutSource)
	if run.Kind == ports.RunHostGit {
		run.LegacyTimeoutSeconds = nil
		source := "not_applicable"
		run.LegacyTimeoutSource = &source
	} else {
		if run.LegacyTimeoutSeconds == nil {
			run.LegacyTimeoutSeconds = t.Spec.Contract.LegacyTimeoutSeconds
		}
		if run.LegacyTimeoutSeconds != nil && run.LegacyTimeoutSource == nil {
			run.LegacyTimeoutSource = knownTimeoutSource(t.LegacySpecTimeoutSource)
			if run.LegacyTimeoutSource == nil {
				legacy := "legacy"
				run.LegacyTimeoutSource = &legacy
			}
		}
	}
	if pid != nil {
		run.Executor = &ports.ProcessIdentity{PID: *pid}
		if birth != nil {
			run.Executor.Birth = *birth
			run.Binding.Owner = ports.OwnerID(*birth)
		}
	}
	if child != nil {
		run.Child = &ports.ProcessIdentity{PID: *child}
		if childBirth != nil {
			run.Child.Birth = *childBirth
		}
	}
	if run.State != ports.RunLaunching && run.Executor != nil {
		at := record.Time(started)
		run.StartedAt = &at
	}
	if finished != nil {
		at := record.Time(*finished)
		run.FinishedAt = &at
	}
	if t.stage != nil && t.active != nil && *t.active == run.Binding.RunID {
		run.Stage = record.Document(*t.stage)
	}
	return run, nil
}

func (s *Local) run(ctx context.Context, tx *sql.Tx, t taskRow, id ports.RunID) (ports.RunRecord, error) {
	r, err := scanRun(tx.QueryRowContext(ctx, "SELECT "+runColumns+" FROM runs WHERE id=? AND task_id=?", id, t.Summary.Task.ID), t)
	if err != nil {
		return r, err
	}
	err = readRunEvidence(ctx, tx, &r)
	return r, err
}

func (s *Local) Run(ctx context.Context, id ports.RunID) (out ports.RunRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var taskID ports.TaskID
		if e := tx.QueryRowContext(ctx, "SELECT task_id FROM runs WHERE id=?", id).Scan(&taskID); e != nil {
			return e
		}
		t, e := s.task(ctx, tx, taskID)
		if e != nil {
			return e
		}
		out, e = s.run(ctx, tx, t, id)
		return e
	})
	return
}

func (s *Local) RunForTask(ctx context.Context, taskID ports.TaskID, id ports.RunID) (out ports.RunRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, taskID)
		if e != nil {
			return e
		}
		out, e = s.run(ctx, tx, t, id)
		return e
	})
	return
}

func (s *Local) Runs(ctx context.Context, id ports.TaskID) (out []ports.RunRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, id)
		if e != nil {
			return e
		}
		runs, e := readRows(ctx, tx, func(row scanner) (ports.RunRecord, error) { return scanRun(row, t) }, "SELECT "+runColumns+" FROM runs WHERE task_id=? ORDER BY rowid DESC", id)
		if e != nil {
			return e
		}
		if len(runs) > 0 {
			if e := readRunListEvidence(ctx, tx, id, runs); e != nil {
				return e
			}
		}
		out = runs
		return nil
	})
	return
}

func (s *Local) Events(ctx context.Context, id ports.TaskID, cursor *ports.EventID, limit int) (out []ports.Event, err error) {
	if limit < 1 || limit > 200 || (cursor != nil && *cursor < 0) {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		scan := func(row scanner) (ports.Event, error) {
			e := ports.Event{Ref: ports.EventRef{TaskID: id, SourceInstance: s.instance}}
			var detail string
			var at float64
			err := row.Scan(&e.Ref.ID, &e.Ref.RunID, &e.Kind, &detail, &at)
			e.Detail = record.Document(detail)
			e.OccurredAt = record.Time(at)
			return e, err
		}
		query := "SELECT id,run_id,kind,detail_json,created_at FROM events WHERE task_id=? AND kind<>'execution_board_phase'"
		var e error
		if cursor == nil {
			out, e = readRows(ctx, tx, scan, query+" ORDER BY id DESC LIMIT ?", id, limit)
			slices.Reverse(out)
		} else {
			out, e = readRows(ctx, tx, scan, query+" AND id>? ORDER BY id ASC LIMIT ?", id, *cursor, limit)
		}
		return e
	})
	return
}

func (s *Local) event(ctx context.Context, tx *sql.Tx, task ports.TaskID, run *ports.RunID, kind string, value any) (ports.EventRef, error) {
	ref := ports.EventRef{SourceInstance: s.instance, TaskID: task, RunID: run}
	document, err := record.JSON(value)
	if err != nil {
		return ref, err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,?) RETURNING id`,
		task, run, kind, document, record.Now()).Scan(&ref.ID)
	return ref, err
}

func (s *Local) StandaloneTaskPage(ctx context.Context, repo *ports.RepoKey, after *ports.TaskID, limit int) (out []ports.TaskRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err := readRows(ctx, tx, s.scanTask, "SELECT "+taskColumns+` FROM tasks
			WHERE origin_kind NOT IN ('child_task','cluster_workflow') AND (? IS NULL OR repo_key=?)
			AND id>coalesce(?,'') ORDER BY id LIMIT ?`, repo, repo, after, limit)
		for _, row := range rows {
			out = append(out, row.TaskRecord)
		}
		return err
	})
	return
}
