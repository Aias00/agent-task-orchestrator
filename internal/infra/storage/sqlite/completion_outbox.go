package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

var _ ports.CompletionOutbox = (*Local)(nil)

type completionSummary struct {
	Count int64     `json:"count"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// Match the origin binding of each row before grouping native thread IDs.
const completionDestination = ` AND t.repo_key=? AND t.repo_root=? AND t.origin_kind='codex'
	AND n.target_session=t.origin_session_id AND lower(n.target_session)=? AND n.receipt_id IS NULL`

// Begin commits the send intent before giving the sender access to the notice.
// Disposing a pre-intent claim in the same transaction invalidates its token.
const unsentCompletion = ` AND n.state IN ('pending','claimed') AND COALESCE(json_extract(n.delivery_json,'$.attempt'),'')=''`

const completionBatchSize = 32

func (s *Local) ExpireCompletions(ctx context.Context, repo ports.Repository, target string, cutoff time.Time, after ports.NoticeID, claim *ports.NoticeClaim, summarize bool, limit int) (batch ports.CompletionSweep, err error) {
	if limit <= 0 || limit > completionBatchSize {
		limit = completionBatchSize
	}
	if !queueUUID.MatchString(target) {
		return batch, record.Error(ports.ErrUsage)
	}
	target = strings.ToLower(target)
	err = s.write(ctx, func(tx *sql.Tx) error {
		if after != "" {
			var known bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM notifications WHERE id=?)", after).Scan(&known); err != nil {
				return err
			}
			if !known {
				return record.Error(ports.ErrNotFound)
			}
		}
		query := noticeSelect + completionDestination + unsentCompletion + `
			AND n.kind=? AND n.created_at>0 AND n.created_at<=?`
		args := []any{repo.Key, repo.Root, target, ports.NoticeCompletion, record.Unix(cutoff)}
		if claim != nil {
			query += ` AND n.id=?`
			args = append(args, claim.Notice.ID)
		} else if after != "" {
			query += ` AND (n.created_at,n.rowid) >
				(COALESCE((SELECT created_at FROM notifications WHERE id=?),0),
				 COALESCE((SELECT rowid FROM notifications WHERE id=?),0))`
			args = append(args, after, after)
		}
		rows, err := readRows(ctx, tx, scanNotice, query+` ORDER BY n.created_at,n.rowid LIMIT ?`, append(args, limit+1)...)
		if err != nil {
			return err
		}
		if len(rows) > limit {
			rows = rows[:limit]
			batch.Next = rows[len(rows)-1].ID
		}
		var anchor *noticeRow
		var summary completionSummary
		for _, row := range rows {
			if row.delivery == nil || row.delivery.Attempt != "" {
				continue
			}
			if claim != nil {
				valid, err := s.validClaim(&row, *claim, time.Now())
				if err != nil {
					return err
				}
				if !valid {
					continue
				}
			}
			t, err := s.task(ctx, tx, row.TaskID)
			if err != nil {
				return err
			}
			if t.Summary.State == "awaiting_acceptance" || task.ManualActionPending(t.TaskRecord) {
				batch.Preserved = append(batch.Preserved, row.ID)
				continue
			}
			if err := s.disposeNotice(ctx, tx, &row, ports.NoticeCancelled, new(ports.CompletionExpired)); err != nil {
				return err
			}
			batch.Expired = append(batch.Expired, row.ID)
			if anchor == nil {
				anchor, summary.First = &row, row.CreatedAt
			}
			summary.Count++
			summary.Last = row.CreatedAt
		}
		if anchor != nil && summarize {
			return s.saveCompletionSummary(ctx, tx, anchor, target, summary)
		}
		return nil
	})
	if err != nil {
		return ports.CompletionSweep{}, err
	}
	return batch, nil
}

func (s *Local) saveCompletionSummary(ctx context.Context, tx *sql.Tx, anchor *noticeRow, target string, summary completionSummary) error {
	// A summary can absorb expirations while it is waiting for a queue slot
	// or recovering from a claim interrupted before Begin.
	row, err := scanNotice(tx.QueryRowContext(ctx, noticeSelect+completionDestination+unsentCompletion+`
		AND n.kind=? ORDER BY n.created_at,n.rowid LIMIT 1`,
		anchor.Repository.Key, anchor.Repository.Root, target, ports.NoticeCompletionSummary))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		row.TaskID, row.Target = anchor.TaskID, anchor.Target
		row.Kind, row.DedupeKey = ports.NoticeCompletionSummary, "completion-summary:"+string(anchor.ID)
		row.Body = summary.body(row.TaskID)
		if err := insertNotice(ctx, tx, row.Notification); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if row.delivery == nil || row.delivery.Summary == nil || row.delivery.Attempt != "" {
			return record.Error(ports.ErrStateCorrupt)
		}
		prior := row.delivery.Summary
		summary.Count += prior.Count
		if prior.First.Before(summary.First) {
			summary.First = prior.First
		}
		if prior.Last.After(summary.Last) {
			summary.Last = prior.Last
		}
	}
	doc, err := record.JSON(delivery{Summary: &summary})
	if err != nil {
		return err
	}
	return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='pending',body=?,delivery_json=?,updated_at=?
		WHERE dedupe_key=? AND state IN ('pending','claimed')`,
		summary.body(row.TaskID), doc, record.Now(), row.DedupeKey)
}

func (s completionSummary) body(anchor ports.TaskID) string {
	example := "TASK_ID"
	if taskIDPattern.MatchString(string(anchor)) {
		example = string(anchor)
	}
	return fmt.Sprintf("ATO 跳过了本仓库 %d 条过期的完成通知（%s 至 %s，UTC）。用 ato list --repo PATH 查找原任务。结果查询示例：ato status %s。",
		s.Count, s.First.Format(time.RFC3339), s.Last.Format(time.RFC3339), example)
}
