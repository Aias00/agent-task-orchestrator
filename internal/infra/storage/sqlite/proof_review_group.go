package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) group(ctx context.Context, tx *sql.Tx, task ports.TaskID, group *int64) (*ports.ReviewGroup, error) {
	g := ports.ReviewGroup{Binding: ports.ReviewerRequestBinding{Run: ports.RunBinding{Task: ports.TaskBinding{ID: task}}}}
	var verdict *string
	var cross bool
	e := tx.QueryRowContext(ctx, `SELECT id,run_id,round,product_id,config_sha256,state,cross_review,verdict_json FROM review_groups
		WHERE task_id=? AND (? IS NULL OR id=?) ORDER BY id DESC LIMIT 1`, task, group, group).Scan(&g.ID, &g.Binding.Run.RunID, &g.Binding.Round,
		&g.Binding.Product, &g.Binding.ConfigSHA, &g.State, &cross, &verdict)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	g.Binding.GroupID = &g.ID
	g.Config.CrossReview = cross
	g.Config.Digest = g.Binding.ConfigSHA
	g.Verdict, e = decodeVerdict(verdict)
	if e != nil {
		return nil, e
	}
	g.Members, e = readRows(ctx, tx, func(row scanner) (ports.ReviewReceipt, error) {
		r := ports.ReviewReceipt{Binding: g.Binding}
		var state string
		var doc *string
		var code *ports.ErrorCode
		var started, finished *float64
		e := row.Scan(&r.Binding.MemberID, &r.Binding.Phase, &r.Binding.ConfigSHA, &state, &doc, &code, &r.Result.SessionID, &started, &finished)
		if e != nil {
			return r, e
		}
		r.Result.OK = state == "completed"
		if code != nil {
			r.Result.Code = *code
		}
		if r.Binding.Phase == ports.ReviewResponse && doc != nil {
			r.Result.Metadata = record.Document(*doc)
		} else {
			r.Result.Verdict, e = decodeVerdict(doc)
		}
		if started != nil {
			at := record.Time(*started)
			r.StartedAt = &at
		}
		if finished != nil {
			at := record.Time(*finished)
			r.FinishedAt = &at
		}
		return r, e
	}, `SELECT member_id,'initial',config_sha256,state,verdict_json,error,session_id,started_at,finished_at FROM review_members WHERE group_id=?
		UNION ALL SELECT r.member_id,'response',m.config_sha256,r.state,r.receipt_json,r.error,r.session_id,r.started_at,r.finished_at
		FROM review_responses r JOIN review_members m USING(group_id,member_id) WHERE r.group_id=?`, g.ID, g.ID)
	return &g, e
}

func (s *Local) ReadReviewGroup(ctx context.Context, task ports.TaskID, id *int64) (out *ports.ReviewGroup, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error { out, err = s.group(ctx, tx, task, id); return err })
	return
}

func (s *Local) BeginReviewGroup(ctx context.Context, g ports.ReviewGroup) (out ports.ReviewGroup, err error) {
	b := g.Binding
	if g.Config.Digest != b.ConfigSHA || len(g.Config.Members) < 2 || b.Round < 1 || b.Product == "" {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, _, e := s.owned(ctx, tx, b.Run, false)
		if e != nil {
			return e
		}
		if t.Reviewer == nil || t.Reviewer.Digest != b.ConfigSHA || t.Reviewer.CrossReview != g.Config.CrossReview ||
			len(t.Reviewer.Members) != len(g.Config.Members) {
			return record.Error(ports.ErrBindingChanged)
		}
		var pending bool
		if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND "+acpUnresolved+")", b.Run.Task.ID).Scan(&pending); e != nil {
			return e
		}
		if pending {
			return record.Error(ports.ErrCleanupBlocked)
		}
		var id int64
		e = tx.QueryRowContext(ctx, `INSERT INTO review_groups(task_id,run_id,round,product_id,product_fingerprint,config_sha256,policy,created_at,cross_review)
			VALUES(?,?,?,?,?,?,'all',?,?) RETURNING id`, b.Run.Task.ID, b.Run.RunID, b.Round, b.Product, strings.TrimPrefix(string(b.Product), "product-"), b.ConfigSHA, record.Now(), g.Config.CrossReview).Scan(&id)
		if e != nil {
			return e
		}
		for i, m := range g.Config.Members {
			doc, digest, e := s.effectiveReviewMember(t.Reviewer, i, m.ID)
			if e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO review_members(group_id,member_id,position,config_sha256,config_json) VALUES(?,?,?,?,?)`,
				id, m.ID, i, digest, doc); e != nil {
				return e
			}
			if g.Config.CrossReview {
				if _, e = tx.ExecContext(ctx, "INSERT INTO review_responses(group_id,member_id) VALUES(?,?)", id, m.ID); e != nil {
					return e
				}
			}
		}
		saved, e := s.group(ctx, tx, b.Run.Task.ID, &id)
		if e == nil {
			out = *saved
			out.Binding.Run = b.Run
		}
		return e
	})
	return
}

func (s *Local) ownedGroup(ctx context.Context, tx *sql.Tx, b ports.ReviewerRequestBinding, allowStop bool) (*ports.ReviewGroup, error) {
	if b.GroupID == nil {
		return nil, record.Error(ports.ErrUsage)
	}
	t, _, e := s.owned(ctx, tx, b.Run, allowStop)
	if e != nil {
		return nil, e
	}
	g, e := s.group(ctx, tx, b.Run.Task.ID, b.GroupID)
	if e != nil {
		return nil, e
	}
	if g == nil || g.State != "running" || g.Binding.Run.RunID != b.Run.RunID || g.Binding.Product != b.Product ||
		g.Binding.Round != b.Round || t.Reviewer == nil || t.Reviewer.Digest != g.Binding.ConfigSHA {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	return g, nil
}

func reviewTable(phase ports.ReviewPhase) (string, string, error) {
	switch phase {
	case "", ports.ReviewInitial:
		return "review_members", "verdict_json", nil
	case ports.ReviewResponse:
		return "review_responses", "receipt_json", nil
	}
	return "", "", record.Error(ports.ErrUsage)
}

func (s *Local) StartReviewMember(ctx context.Context, b ports.ReviewerRequestBinding) error {
	table, _, e := reviewTable(b.Phase)
	if e != nil {
		return e
	}
	if b.MemberID == nil {
		return record.Error(ports.ErrUsage)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		g, e := s.ownedGroup(ctx, tx, b, false)
		if e != nil {
			return e
		}
		if table == "review_responses" {
			var count int
			if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM review_members WHERE group_id=? AND state='completed'", g.ID).Scan(&count); e != nil {
				return e
			}
			if !g.Config.CrossReview || count != 2 {
				return record.Error(ports.ErrInvalidEvidence)
			}
		}
		if g.Config.CrossReview {
			var member string
			if e = tx.QueryRowContext(ctx, `SELECT m.member_id FROM review_members m JOIN `+table+` t USING(group_id,member_id)
				WHERE m.group_id=? AND t.state<>'completed' ORDER BY m.position LIMIT 1`, g.ID).Scan(&member); e != nil {
				return e
			}
			if member != *b.MemberID {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		if e = affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE "+table+" SET state='running',started_at=? WHERE group_id=? AND member_id=? AND state='pending'", record.Now(), g.ID, b.MemberID); e != nil {
			return e
		}
		_, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "review_turn_started", map[string]any{"group_id": g.ID, "round": b.Round, "member_id": b.MemberID, "review_phase": b.Phase})
		return e
	})
}

func (s *Local) SaveReviewMember(ctx context.Context, r ports.ReviewReceipt) error {
	b := r.Binding
	table, column, e := reviewTable(b.Phase)
	if e != nil {
		return e
	}
	if b.MemberID == nil {
		return record.Error(ports.ErrUsage)
	}
	if r.Result.OK && (r.Tripwire == nil || r.Tripwire.State != ports.ObservationWitnessed || r.Tripwire.After == nil || r.Tripwire.Before != *r.Tripwire.After) {
		return record.Error(ports.ErrGuardrailViolation)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		g, e := s.ownedGroup(ctx, tx, b, false)
		if e != nil {
			return e
		}
		doc, e := wireVerdict(r.Result.Verdict)
		if e != nil {
			return e
		}
		if table == "review_responses" && r.Result.OK {
			responses := make([]map[string]string, 0, len(r.Result.Responses))
			for _, reply := range r.Result.Responses {
				responses = append(responses, map[string]string{"finding_id": reply.FindingID, "disposition": reply.Disposition, "rationale": reply.Rationale})
			}
			doc, e = record.JSON(map[string]any{"responses": responses, "verdict": record.Document(doc)})
			if e != nil {
				return e
			}
		}
		state, kind := "completed", "review_turn_recorded"
		var code *ports.ErrorCode
		if !r.Result.OK {
			state, kind, code = "error", "review_turn_failed", &r.Result.Code
		}
		if e = affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE "+table+" SET state=?,"+column+"=?,error=?,session_id=?,finished_at=? WHERE group_id=? AND member_id=? AND state='running'",
			state, doc, code, r.Result.SessionID, record.Now(), g.ID, b.MemberID); e != nil {
			return e
		}
		_, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, kind, map[string]any{"group_id": g.ID, "round": b.Round, "member_id": b.MemberID, "review_phase": b.Phase})
		return e
	})
}

func (s *Local) interruptReviewGroup(ctx context.Context, tx *sql.Tx, id int64, b ports.ReviewerRequestBinding, reason ports.ErrorCode) error {
	now := record.Now()
	for _, table := range []string{"review_members", "review_responses"} {
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET state=CASE WHEN state='pending' THEN 'not_run' ELSE 'error' END,error=?,finished_at=? WHERE group_id=? AND state IN ('pending','running')",
			reason, now, id); err != nil {
			return err
		}
	}
	if err := affectedRow(tx, ctx, ports.ErrBusy, "UPDATE review_groups SET state='incomplete',error=?,finished_at=? WHERE id=? AND state='running' AND verdict_json IS NULL", reason, now, id); err != nil {
		return err
	}
	_, err := s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "review_group_interrupted", map[string]any{"group_id": id, "round": b.Round})
	return err
}

func (s *Local) FinishReviewGroup(ctx context.Context, f ports.GroupFinish) (out ports.ReviewGroup, err error) {
	b := f.Group.Binding
	err = s.write(ctx, func(tx *sql.Tx) error {
		g, e := s.ownedGroup(ctx, tx, b, f.AbortCode != nil)
		if e != nil {
			return e
		}
		now := record.Now()
		if f.AbortCode != nil {
			if e = s.interruptReviewGroup(ctx, tx, g.ID, b, *f.AbortCode); e != nil {
				return e
			}
		} else {
			if g.Config.CrossReview {
				w := f.Witness
				if w == nil || w.Product.ID != g.Binding.Product || w.ExpectedTaskRevision < 1 {
					return record.Error(ports.ErrProductChanged)
				}
				var fingerprint string
				var base ports.GitOID
				var revision ports.Revision
				if e = tx.QueryRowContext(ctx, `SELECT g.product_fingerprint,t.base_commit,t.revision
					FROM review_groups g JOIN tasks t ON t.id=g.task_id WHERE g.id=?`, g.ID).
					Scan(&fingerprint, &base, &revision); e != nil {
					return e
				}
				if fingerprint == "" || string(w.Product.ID) != "product-"+fingerprint ||
					w.Product.Base != base || w.ExpectedTaskRevision != revision {
					return record.Error(ports.ErrProductChanged)
				}
			}
			var outstanding int
			if e = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM review_members WHERE group_id=? AND state<>'completed')+
				(SELECT count(*) FROM review_responses WHERE group_id=? AND state<>'completed')`, g.ID, g.ID).Scan(&outstanding); e != nil {
				return e
			}
			if outstanding != 0 {
				return record.Error(ports.ErrInvalidEvidence)
			}
			var acp bool
			if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND "+acpUnresolved+")", b.Run.Task.ID).Scan(&acp); e != nil {
				return e
			}
			if acp {
				return record.Error(ports.ErrCleanupBlocked)
			}
			doc, decision, e := s.aggregateReview(ctx, tx, *g)
			if e == nil && f.Group.Verdict != nil && f.Group.Verdict.Verdict != decision {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if e != nil {
				return e
			}
			if e = affectedRow(tx, ctx, ports.ErrBusy, "UPDATE review_groups SET state='completed',verdict_json=?,finished_at=? WHERE id=? AND state='running'", doc, now, g.ID); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,created_at)
				VALUES(?,?,?,'panel',?,?,?,?,?)`, b.Run.Task.ID, b.Run.RunID, b.Round, decision, doc, b.Product, g.Binding.ConfigSHA, now); e != nil {
				return e
			}
			if _, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "review_result_recorded", map[string]any{
				"attempt": b.Run.Attempt, "config_sha256": b.ConfigSHA, "group_id": g.ID, "round": b.Round, "product_id": b.Product, "verdict": decision,
			}); e != nil {
				return e
			}
		}
		saved, e := s.group(ctx, tx, b.Run.Task.ID, &g.ID)
		if e == nil {
			out = *saved
		}
		return e
	})
	return
}
