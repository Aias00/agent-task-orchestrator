package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const summaryColumns = `head_sha,review_decision,evidence_complete,
 CASE WHEN evidence_version=0 AND evidence_incomplete_reason='' THEN 'not_synced' ELSE evidence_incomplete_reason END,
 evidence_synced_at,evidence_version,
 history_complete,history_incomplete_reason,review_status,check_status,stale_reviews,changes_requested,rollup_state,sample_scope`

func (e *EvidenceSummary) fields() []any {
	return []any{&e.HeadSHA, &e.ReviewDecision, &e.Complete, &e.Reason, &e.SyncedAt, &e.Version,
		&e.HistoryComplete, &e.HistoryReason, &e.ReviewStatus, &e.CheckStatus, &e.Stale, &e.ChangesRequested, &e.RollupState, &e.SampleScope}
}

type stamp struct {
	head    string
	version int64
}
type baseline struct {
	alias    string
	snapshot string
	rows     map[int]stamp
}

// Capture before any network I/O. The snapshot token fences other bulk writers
// and removal/rebinding, while a targeted refresh advances only its PR.
func (s *Store) baseline(ctx context.Context, repo string, number int) (baseline, error) {
	b := baseline{rows: map[int]stamp{}}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, "SELECT repo,snapshot_id FROM github_tracked_repos WHERE full_name=?", repo).Scan(&b.alias, &b.snapshot); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT number,head_sha,evidence_version FROM github_tracked_items
  WHERE repo_full_name=? AND item_type='pr' AND (?=0 OR (number=? AND in_snapshot=1 AND state='OPEN'))`, repo, number, number)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n int
			var v stamp
			if err := rows.Scan(&n, &v.head, &v.version); err != nil {
				return err
			}
			b.rows[n] = v
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if number != 0 && len(b.rows) == 0 {
			return ErrNotFound
		}
		return nil
	})
	return b, err
}

var errSuperseded = errors.New("github snapshot superseded")

func (b baseline) advance(ctx context.Context, tx *sql.Tx, repo string) error {
	res, err := tx.ExecContext(ctx, `UPDATE github_tracked_repos SET snapshot_id=hex(randomblob(16)) WHERE full_name=? AND snapshot_id=?`, repo, b.snapshot)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errSuperseded
	}
	return nil
}

func (b baseline) matches(ctx context.Context, tx *sql.Tx, repo string, n int) (bool, error) {
	var cur stamp
	err := tx.QueryRowContext(ctx, `SELECT head_sha,evidence_version FROM github_tracked_items WHERE repo_full_name=? AND item_type='pr' AND number=?`, repo, n).Scan(&cur.head, &cur.version)
	expected, exists := b.rows[n]
	if errors.Is(err, sql.ErrNoRows) {
		return !exists, nil
	}
	return exists && cur == expected, err
}

func unavailable(repo string, n int, head, reason string) *PREvidence {
	e := &PREvidence{RepoFullName: repo, Number: n, EvidenceSummary: EvidenceSummary{HeadSHA: head, Reason: reason, HistoryReason: reason}}
	e.evaluate()
	return e
}

func publish(ctx context.Context, tx *sql.Tx, e *PREvidence, version int64) error {
	if e.SampleScope == "" {
		e.SampleScope = "repo"
	}
	if err := restoreJobDetails(ctx, tx, e); err != nil {
		return err
	}
	e.evaluate()
	// Jobs-only rows are historical even when first seen in this transaction.
	for _, c := range e.History {
		if err := storeObservation(ctx, tx, e, c); err != nil {
			return err
		}
	}
	if err := verifyObservedOrder(ctx, tx, e); err != nil {
		return err
	}
	e.Version = version + 1
	res, err := tx.ExecContext(ctx, `UPDATE github_tracked_items SET head_sha=?,review_decision=?,evidence_complete=?,
 evidence_incomplete_reason=?,evidence_synced_at=?,evidence_version=?,history_complete=?,history_incomplete_reason=?,
 review_status=?,check_status=?,stale_reviews=?,changes_requested=?,rollup_state=?,sample_scope=?
 WHERE repo_full_name=? AND number=? AND item_type='pr' AND evidence_version=?`,
		e.HeadSHA, e.ReviewDecision, e.Complete, e.Reason, e.SyncedAt, e.Version, e.HistoryComplete, e.HistoryReason,
		e.ReviewStatus, e.CheckStatus, e.Stale, e.ChangesRequested, e.RollupState, e.SampleScope, e.RepoFullName, e.Number, version)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errSuperseded
	}
	if e.Complete {
		if _, err := tx.ExecContext(ctx, "DELETE FROM github_pr_reviews WHERE repo_full_name=? AND pr_number=?", e.RepoFullName, e.Number); err != nil {
			return err
		}
	}
	for i, r := range e.Reviews {
		key := r.ID
		if key == "" {
			key = fmt.Sprintf("unidentified:%d:%d", e.Version, i)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO github_pr_reviews
  (repo_full_name,pr_number,review_id,author_id,author,state,commit_sha,submitted_at,is_dismissed,body_excerpt,sampled_version,sampled_head,conflicting_state)
  VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, e.RepoFullName, e.Number, key, r.AuthorID, r.Author, r.State, r.CommitSHA, r.SubmittedAt, r.Dismissed, r.BodyExcerpt, e.Version, e.HeadSHA, r.ConflictingState); err != nil {
			return err
		}
	}
	for i, c := range e.Checks {
		key := c.ID
		if key == "" {
			key = fmt.Sprintf("unidentified:%d:%d", e.Version, i)
		}
		c.ID = key
		if c.databaseID != "" {
			// The GraphQL node now provides the canonical identity.
			if _, err := tx.ExecContext(ctx, `DELETE FROM github_pr_checks WHERE repo_full_name=? AND pr_number=? AND commit_sha=? AND check_id=?`,
				e.RepoFullName, e.Number, c.CommitSHA, "actions:check-run:"+c.databaseID); err != nil {
				return err
			}
		}
		if err := storeCheck(ctx, tx, e, c, e.Version); err != nil {
			return err
		}
	}
	return nil
}

func storeObservation(ctx context.Context, tx *sql.Tx, e *PREvidence, c Check) error {
	var known bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM github_pr_checks WHERE repo_full_name=? AND pr_number=? AND commit_sha=?
		AND kind=? AND source_id=? AND workflow_id=? AND run_id=? AND database_id=? AND check_id<>?)`,
		e.RepoFullName, e.Number, c.CommitSHA, c.Kind, c.SourceID, c.WorkflowID, c.RunID, c.databaseID, c.ID).Scan(&known)
	if err != nil || known {
		return err
	}
	return storeCheck(ctx, tx, e, c, 0)
}

func storeCheck(ctx context.Context, tx *sql.Tx, e *PREvidence, c Check, version int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO github_pr_checks
  (repo_full_name,pr_number,commit_sha,check_id,source_id,workflow_id,run_id,logical_check_key,name,kind,status,
   conclusion,started_at,completed_at,run_attempt,is_latest,execution_evidence,evidence_ref,details_url,sampled_version,conflicting_state,database_id)
  VALUES (?,?,?,?,?,?,?,NULLIF(?,''),?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, e.RepoFullName, e.Number, c.CommitSHA, c.ID, c.SourceID, c.WorkflowID,
		c.RunID, c.LogicalKey, c.Name, c.Kind, c.Status, c.Conclusion, c.StartedAt, c.CompletedAt, c.Attempt, c.Latest, c.Execution, c.EvidenceRef, c.DetailsURL, version, c.ConflictingState, c.databaseID); err != nil {
		return err
	}
	return nil
}

// A delayed rollup can omit a newer attempt already observed on this head.
// Keep both observations without promoting the older result to current.
func verifyObservedOrder(ctx context.Context, tx *sql.Tx, e *PREvidence) error {
	// A name collision is a reason to withhold ordering when the job
	// key is missing. It cannot prove that one record supersedes another.
	type candidate struct{ source, workflow, run, name string }
	verified := map[candidate]bool{}
	// Compare only omitted checks. The current sample can supply an
	// ordering proof for a previously unordered pair.
	ids := make([]string, 0, len(e.Checks))
	for _, c := range e.Checks {
		if c.Kind == "check_run" {
			ids = append(ids, c.ID)
		}
	}
	current, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	for _, c := range e.Checks {
		if c.Kind != "check_run" || c.RunID == "" || c.Latest != nil && !*c.Latest {
			continue
		}
		id := candidate{c.SourceID, c.WorkflowID, c.RunID, c.Name}
		if known, seen := verified[id]; seen && (!known || c.LogicalKey == "") {
			e.incomplete("job_identity_unknown")
			e.evaluate()
			break
		}
		verified[id] = c.LogicalKey != ""
		var conflict bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM github_pr_checks
		 WHERE repo_full_name=? AND pr_number=? AND commit_sha=? AND kind=? AND source_id=? AND workflow_id=?
		 AND run_id=? AND check_id NOT IN (SELECT value FROM json_each(?))
 AND (run_attempt IS NULL OR ? IS NULL OR run_attempt>=?)
		 AND (logical_check_key=? OR (logical_check_key IS NULL AND name=? AND database_id<>?)))`,
			e.RepoFullName, e.Number, c.CommitSHA, c.Kind, c.SourceID, c.WorkflowID, c.RunID, string(current), c.Attempt, c.Attempt, c.LogicalKey, c.Name, c.databaseID).Scan(&conflict)
		if err != nil {
			return err
		}
		if conflict {
			e.incomplete("attempt_order_unknown")
			e.evaluate()
			break
		}
	}
	return nil
}

// Check identity survives lifecycle updates. The attempt and job key belong
// to the check run, while status, conclusion and timestamps belong to the poll.
func restoreJobDetails(ctx context.Context, tx *sql.Tx, e *PREvidence) error {
	for i := range e.Checks {
		c := &e.Checks[i]
		if c.Kind != "check_run" || c.ID == "" || c.SourceID == "" || c.RunID == "" || c.WorkflowID == "" || c.CommitSHA == "" || c.CommitSHA != e.HeadSHA {
			continue
		}
		var previous Check
		err := tx.QueryRowContext(ctx, `SELECT run_attempt,COALESCE(logical_check_key,''),conclusion,execution_evidence,evidence_ref
   FROM github_pr_checks WHERE repo_full_name=? AND pr_number=? AND commit_sha=? AND kind=? AND check_id=?
   AND source_id=? AND workflow_id=? AND run_id=? AND name=?
   AND (database_id='' OR ?='' OR database_id=?)`, e.RepoFullName, e.Number, c.CommitSHA, c.Kind, c.ID,
			c.SourceID, c.WorkflowID, c.RunID, c.Name, c.databaseID, c.databaseID).Scan(&previous.Attempt, &previous.LogicalKey, &previous.Conclusion, &previous.Execution, &previous.EvidenceRef)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		key := c.LogicalKey
		if key == "" {
			key = c.jobKey()
		}
		if c.Attempt != nil && previous.Attempt != nil && *c.Attempt != *previous.Attempt ||
			key != "" && previous.LogicalKey != "" && key != previous.LogicalKey {
			continue
		}
		if c.Attempt == nil {
			c.Attempt = previous.Attempt
		}
		if c.LogicalKey == "" && !c.ambiguousJob {
			c.LogicalKey = previous.LogicalKey
		}
		if c.Conclusion != "CANCELLED" || previous.Conclusion != c.Conclusion || previous.EvidenceRef == "" {
			continue
		}
		switch {
		case c.EvidenceRef == "":
			c.Execution, c.EvidenceRef = previous.Execution, previous.EvidenceRef
		case previous.Execution == "unknown":
			c.Execution, c.EvidenceRef = previous.Execution, previous.EvidenceRef
		case previous.Execution != c.Execution:
			c.Execution = "unknown"
			c.EvidenceRef = previous.EvidenceRef + " + " + c.EvidenceRef
		}
	}
	return nil
}

func (s *Store) publishOne(ctx context.Context, b baseline, e *PREvidence) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		v := b.rows[e.Number]
		res, err := tx.ExecContext(ctx, `UPDATE github_tracked_items SET evidence_complete=0
   WHERE repo_full_name=? AND number=? AND item_type='pr' AND head_sha=? AND evidence_version=? AND state='OPEN' AND in_snapshot=1
   AND EXISTS(SELECT 1 FROM github_tracked_repos WHERE full_name=? AND snapshot_id=?)`,
			e.RepoFullName, e.Number, v.head, v.version, e.RepoFullName, b.snapshot)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return nil
		}
		e.SampleScope = "pr"
		return publish(ctx, tx, e, v.version)
	})
}

// An interrupted fetch must invalidate only observations it actually started
// from. Bound the local rollback path even when the request was cancelled.
func (s *Store) failSnapshot(ctx context.Context, repo string, b baseline, message string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := b.advance(ctx, tx, repo); err != nil {
			return err
		}
		for n, v := range b.rows {
			match, err := b.matches(ctx, tx, repo, n)
			if err != nil {
				return err
			}
			if match {
				if err := publish(ctx, tx, unavailable(repo, n, v.head, "sync_error"), v.version); err != nil {
					return err
				}
			}
		}
		return recordSyncError(ctx, tx, "repo:"+repo, message)
	})
}

func (s *Store) evidence(ctx context.Context, b Binding, number int) (PREvidence, error) {
	e := PREvidence{RepoFullName: b.FullName, Number: number, Reviews: []Review{}, Checks: []Check{}, History: []Check{}, PreviousReviews: []Review{}}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := getRepo(ctx, tx, b); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, "SELECT "+summaryColumns+` FROM github_tracked_items WHERE repo_full_name=? AND item_type='pr' AND number=? AND in_snapshot=1`, b.FullName, number).Scan(e.fields()...)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT review_id,author_id,author,state,commit_sha,submitted_at,is_dismissed,body_excerpt,sampled_version,sampled_head,conflicting_state
   FROM github_pr_reviews WHERE repo_full_name=? AND pr_number=? ORDER BY submitted_at,review_id`, b.FullName, number)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r Review
			var version int64
			if err := rows.Scan(&r.ID, &r.AuthorID, &r.Author, &r.State, &r.CommitSHA, &r.SubmittedAt, &r.Dismissed, &r.BodyExcerpt, &version, &r.SampleHead, &r.ConflictingState); err != nil {
				return err
			}
			if version == e.Version {
				e.Reviews = append(e.Reviews, r)
			} else {
				e.PreviousReviews = append(e.PreviousReviews, r)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		checks, err := tx.QueryContext(ctx, `SELECT commit_sha,check_id,source_id,workflow_id,run_id,COALESCE(logical_check_key,''),name,kind,status,
   conclusion,started_at,completed_at,run_attempt,is_latest,execution_evidence,evidence_ref,details_url,sampled_version,conflicting_state
   FROM github_pr_checks WHERE repo_full_name=? AND pr_number=? ORDER BY sampled_version DESC,check_id`, b.FullName, number)
		if err != nil {
			return err
		}
		defer checks.Close()
		for checks.Next() {
			var c Check
			var version int64
			if err := checks.Scan(&c.CommitSHA, &c.ID, &c.SourceID, &c.WorkflowID, &c.RunID, &c.LogicalKey, &c.Name, &c.Kind, &c.Status,
				&c.Conclusion, &c.StartedAt, &c.CompletedAt, &c.Attempt, &c.Latest, &c.Execution, &c.EvidenceRef, &c.DetailsURL, &version, &c.ConflictingState); err != nil {
				return err
			}
			if version == e.Version && c.CommitSHA == e.HeadSHA {
				e.Checks = append(e.Checks, c)
			} else {
				c.Latest = nil
				c.Result = c.result()
				e.History = append(e.History, c)
			}
		}
		if err := checks.Err(); err != nil {
			return err
		}
		e.evaluate()
		e.compareHistory()
		return nil
	})
	return e, err
}
