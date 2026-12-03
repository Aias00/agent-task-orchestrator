package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

// Native input grants are private coordination records that may be deleted by
// the writer. The public timeline and its anchors use the durable event ledger.
const timelineEventRows = ` FROM events WHERE task_id=? AND kind NOT IN ('native_input_grant','execution_board_phase')`

const timelineCursorLifetime = 24 * time.Hour

type timelineLifecycle struct {
	Dispatch    *ports.EventID
	Started     *ports.EventID
	Terminal    *ports.TimelineTerminal
	Environment bool `json:",omitempty"`
}

func timelineScope(caller ports.Caller, task ports.TaskBinding, local ports.TaskID, run *ports.RunID) ports.SHA256 {
	raw, _ := json.Marshal([]any{caller.Principal, caller.Authority, task.ID, task.Kind, task.ParentID,
		task.ChildName, task.Generation, task.Repository, local, run})
	return contract.SHA256(raw)
}

func (p *timelineLifecycle) public(page ports.TimelinePage) *ports.TimelineLifecycle {
	if p == nil {
		return nil
	}
	out := &ports.TimelineLifecycle{Terminal: p.Terminal, Gaps: []string{}}
	if p.Dispatch != nil {
		out.Dispatch = &ports.TimelineRef{SourceInstance: page.SourceInstance, TaskID: page.TaskID, RunID: page.RunID, EventID: *p.Dispatch}
	} else {
		out.Gaps = append(out.Gaps, "dispatch_unobserved")
	}
	if p.Started != nil {
		out.Started = &ports.TimelineRef{SourceInstance: page.SourceInstance, TaskID: page.TaskID, RunID: page.RunID, EventID: *p.Started}
	} else {
		out.Gaps = append(out.Gaps, "start_unobserved")
	}
	if p.Terminal == nil {
		out.Gaps = append(out.Gaps, "terminal_unobserved")
	}
	return out
}

func resyncTimeline(page ports.TimelinePage, reason string) ports.TimelinePage {
	page.Events = []ports.TimelineEvent{}
	page.Event, page.Lifecycle, page.Environment = nil, nil, nil
	page.HighWatermark, page.HasMore = 0, false
	page.NextCursor, page.CheckpointCursor = nil, nil
	page.Gap = &ports.TimelineGap{Reason: reason}
	page.ResyncRequired = true
	return page
}

// RunTimeline reads an already-authorized binding. Both the continuity check
// and rows (or exact lookup) come from the same short SQLite read transaction.
func (s *Local) RunTimeline(ctx context.Context, caller ports.Caller, task ports.TaskBinding, local ports.TaskID,
	q *ports.TimelineQuery, start *ports.EventID, limit *int) (ports.TimelinePage, error) {
	page := ports.TimelinePage{Version: ports.TimelineVersion, TaskID: task.ID, Generation: task.Generation,
		Source: "local", ObservedAt: record.Now(), Events: []ports.TimelineEvent{}}
	if task.Node != nil {
		page.Source = task.Node.Node
	}
	if q == nil || caller.Principal == "" {
		return page, contract.Error(ports.ErrUsage, nil)
	}
	if err := contract.ValidateTimeline(q, start, limit); err != nil {
		return page, err
	}
	page.RunID = q.RunID

	cursorKey, err := s.timelineCursorKey(q.PageCursor == nil)
	if err != nil {
		if q.PageCursor != nil && errors.Is(err, os.ErrNotExist) {
			return page, contract.Error(ports.ErrUsage, nil)
		}
		return page, mapError(err)
	}
	codec, err := timelineCipher(cursorKey)
	if err != nil {
		return page, mapError(err)
	}
	var cursor timelineCursor
	if q.PageCursor != nil {
		cursor, err = decodeTimelineCursor(codec, *q.PageCursor)
		if err != nil {
			return page, err
		}
		if q.RunID != nil && (cursor.Run == nil || *q.RunID != *cursor.Run) ||
			cursor.Scope != timelineScope(caller, task, local, cursor.Run) {
			return page, contract.Error(ports.ErrForbidden, nil)
		}
		page.RunID = cursor.Run
	} else {
		cursor.Scope, cursor.Run = timelineScope(caller, task, local, q.RunID), q.RunID
		if start != nil {
			cursor.After = *start
		}
	}
	sourceKey, err := s.timelineKey(q.PageCursor == nil && s.writer != nil)
	if err != nil {
		if q.PageCursor != nil && errors.Is(err, os.ErrNotExist) {
			return resyncTimeline(page, "source_changed"), nil
		}
		return page, mapError(err)
	}
	source, sameFile := s.timelineSource(task.Node, sourceKey)
	if !sameFile {
		return resyncTimeline(page, "source_changed"), nil
	}
	page.SourceInstance = source
	if q.SourceInstance != nil && *q.SourceInstance != source {
		return resyncTimeline(page, "source_changed"), nil
	}
	if q.PageCursor != nil {
		if cursor.Source != source {
			return resyncTimeline(page, "source_changed"), nil
		}
		if time.Now().Unix() >= cursor.Expires {
			return resyncTimeline(page, "cursor_expired"), nil
		}
	}
	count := contract.TracePageLimit
	if limit != nil {
		count = *limit
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		var repo ports.Repository
		if e := tx.QueryRowContext(ctx, `SELECT repo_root,repo_key FROM tasks WHERE id=?`, local).Scan(&repo.Root, &repo.Key); e != nil {
			return e
		}
		if repo.Root != task.Repository.Root || repo.Key != task.Repository.Key {
			return contract.Error(ports.ErrBindingChanged, &task.ID)
		}

		if q.EventID != nil {
			events, e := timelineEvents(ctx, tx, page, local, " AND id=?", []any{*q.EventID})
			if e != nil {
				return e
			}
			if len(events) == 0 {
				return contract.Error(ports.ErrNotFound, nil)
			}
			page.Events, page.Event = events, &events[0]
			return nil
		}

		if q.PageCursor != nil && cursor.High != 0 {
			anchor, e := timelineAnchor(ctx, tx, local, cursor.High)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if errors.Is(e, sql.ErrNoRows) || cursor.Anchor != anchor {
				page = resyncTimeline(page, "history_changed")
				return nil
			}
		}

		if q.PageCursor == nil || cursor.Checkpoint {
			const query = `SELECT COALESCE((SELECT id` + timelineEventRows + ` ORDER BY id DESC LIMIT 1),0)`
			if e := tx.QueryRowContext(ctx, query, local).Scan(&cursor.High); e != nil {
				return e
			}
			if cursor.After > cursor.High {
				// An explicit numeric start has no prior snapshot. Do not
				// issue a checkpoint that could skip future inserts.
				return contract.Error(ports.ErrUsage, nil)
			}
			if cursor.High != 0 {
				var e error
				cursor.Anchor, e = timelineAnchor(ctx, tx, local, cursor.High)
				if e != nil {
					return e
				}
			}
			if cursor.Run != nil {
				var e error
				scope := task
				scope.ID = local
				cursor.Lifecycle, e = readTimelineLifecycle(ctx, tx, scope, *cursor.Run, cursor.High)
				if e != nil {
					return e
				}
			}
			cursor.Source, cursor.ObservedAt = source, record.Now()
			cursor.Expires = time.Now().Add(timelineCursorLifetime).Unix()
		}

		page.HighWatermark, page.ObservedAt = cursor.High, cursor.ObservedAt
		page.Lifecycle = cursor.Lifecycle.public(page)
		if cursor.Lifecycle != nil && cursor.Lifecycle.Environment {
			page.Environment = &ports.RunEnvironmentRef{TaskID: page.TaskID, RunID: *cursor.Run,
				Section: ports.EvidenceExecution, SourceInstance: page.SourceInstance}
		}
		var e error
		page.Events, e = timelineEvents(ctx, tx, page, local, " AND id>? AND id<=? ORDER BY id LIMIT ?",
			[]any{cursor.After, cursor.High, count + 1})
		if e != nil {
			return e
		}
		page.HasMore = len(page.Events) > count
		cursor.Checkpoint = !page.HasMore
		cursor.After = cursor.High
		if page.HasMore {
			page.Events = page.Events[:count]
			cursor.After = page.Events[count-1].ID
		}
		token, e := cursor.seal(codec)
		if e != nil {
			return e
		}
		if page.HasMore {
			page.NextCursor = &token
		} else {
			page.CheckpointCursor = &token
		}
		return nil
	})
	if err != nil {
		return page, err
	}
	if _, same := s.timelineSource(task.Node, sourceKey); !same {
		return resyncTimeline(page, "source_changed"), nil
	}
	return page, nil
}

func timelineAnchor(ctx context.Context, tx *sql.Tx, task ports.TaskID, id ports.EventID) (ports.SHA256, error) {
	var run *ports.RunID
	var kind, detail string
	var at float64
	err := tx.QueryRowContext(ctx, `SELECT run_id,kind,detail_json,created_at`+timelineEventRows+` AND id=?`, task, id).
		Scan(&run, &kind, &detail, &at)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal([]any{run, kind, detail, at})
	return contract.SHA256(raw), err
}

func timelineEvents(ctx context.Context, tx *sql.Tx, page ports.TimelinePage, local ports.TaskID, suffix string, bounds []any) ([]ports.TimelineEvent, error) {
	query := "SELECT id,run_id,kind,created_at,CASE WHEN kind='worker_finished' THEN detail_json ELSE '' END" + timelineEventRows
	args := []any{local}
	if page.RunID != nil {
		query += " AND run_id=?"
		args = append(args, *page.RunID)
	}
	rows, err := readRows(ctx, tx, func(row scanner) (ports.TimelineEvent, error) {
		var e ports.TimelineEvent
		var detail string
		err := row.Scan(&e.ID, &e.RunID, &e.Kind, &e.CreatedAt, &detail)
		e.Kind = timelineLabel(e.Kind, "unknown_event")
		if e.RunID != nil && !contract.ValidID(string(*e.RunID), "run") {
			e.RunID = nil
		}
		e.Ref = ports.TimelineRef{SourceInstance: page.SourceInstance, TaskID: page.TaskID, RunID: e.RunID, EventID: e.ID}
		if e.Kind == "worker_finished" && e.RunID != nil {
			e.WorkerBlocker = record.WorkerBlocker(detail, *e.RunID, e.ID)
		}
		return e, err
	}, query+suffix, append(args, bounds...)...)
	if rows == nil && err == nil {
		rows = []ports.TimelineEvent{}
	}
	return rows, err
}

func timelineLabel(value, fallback string) string {
	if len(value) == 0 || len(value) > 64 {
		return fallback
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return fallback
		}
	}
	return value
}

func readTimelineLifecycle(ctx context.Context, tx *sql.Tx, binding ports.TaskBinding, run ports.RunID, high ports.EventID) (*timelineLifecycle, error) {
	lifecycle := &timelineLifecycle{}
	task := binding.ID
	var phase string
	var outcome *ports.TaskState
	var settledAt *float64
	err := tx.QueryRowContext(ctx, `SELECT phase,outcome,settled_at FROM runs WHERE task_id=? AND id=?`, task, run).
		Scan(&phase, &outcome, &settledAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+timelineEventRows+` AND run_id=? AND id<=?)`, task, run, high).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, contract.Error(ports.ErrNotFound, nil)
		}
	}
	if phase == string(ports.RunSettled) && outcome != nil && settledAt != nil {
		lifecycle.Terminal = &ports.TimelineTerminal{Outcome: ports.TaskState(timelineLabel(string(*outcome), "unknown")), SettledAt: *settledAt}
	}
	err = tx.QueryRowContext(ctx, `SELECT
		max(CASE WHEN kind IN ('worker_dispatch_open','verification_dispatch_open') THEN id END),
		max(CASE WHEN kind IN ('runtime_run_owner','worker_started') THEN id END),
		COALESCE(max(CASE WHEN kind=? AND json_valid(detail_json) THEN
			json_extract(detail_json,'$.version')=1 AND json_extract(detail_json,'$.scope_sha256')=?
			AND json_type(detail_json,'$.declared')='object' END),0)
		FROM events WHERE task_id=? AND run_id=? AND id<=?
		AND kind IN ('worker_dispatch_open','verification_dispatch_open','runtime_run_owner','worker_started',?)`,
		ports.RunEnvironmentSamplingEvent, contract.RunEnvironmentScope(binding, run), task, run, high, ports.RunEnvironmentSamplingEvent).
		Scan(&lifecycle.Dispatch, &lifecycle.Started, &lifecycle.Environment)
	return lifecycle, err
}
