package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func wireVerdict(v *ports.ReviewVerdict) (string, error) {
	if v == nil {
		return "null", nil
	}
	findings := make([]map[string]string, 0, len(v.Findings))
	for _, f := range v.Findings {
		findings = append(findings, map[string]string{"id": f.ID, "severity": f.Severity, "category": f.Category, "file": f.File, "lines": f.Lines,
			"title": f.Title, "evidence": f.Evidence, "required_fix": f.RequiredFix})
	}
	d := map[string]any{"verdict": v.Verdict, "summary": v.Summary, "findings": findings, "checked_items": append([]string{}, v.CheckedItems...), "residual_risks": append([]string{}, v.Risks...)}
	if a := v.Assessments; a != nil {
		d["assessments"] = map[string]any{"requirements": map[string]string{"conclusion": a.Requirements.Conclusion, "summary": a.Requirements.Summary},
			"code_quality":     map[string]string{"conclusion": a.CodeQuality.Conclusion, "summary": a.CodeQuality.Summary},
			"missing_evidence": append([]string{}, a.MissingEvidence...)}
	}
	return record.JSON(d)
}

func decodeVerdict(doc *string) (*ports.ReviewVerdict, error) {
	if doc == nil || *doc == "null" {
		return nil, nil
	}
	d, e := record.Decode[record.Object](*doc)
	if e != nil {
		return nil, e
	}
	out := &ports.ReviewVerdict{Verdict: record.Get[string](d, "verdict"), Summary: record.Get[string](d, "summary")}
	for _, raw := range record.Get[[]json.RawMessage](d, "findings") {
		f, e := record.Decode[record.Object](string(raw))
		if e != nil {
			return nil, e
		}
		out.Findings = append(out.Findings, ports.Finding{ID: record.Get[string](f, "id"), Severity: record.Get[string](f, "severity"),
			Category: record.Get[string](f, "category"), File: record.Get[string](f, "file"), Lines: record.Get[string](f, "lines"),
			Title: record.Get[string](f, "title"), Evidence: record.Get[string](f, "evidence"), RequiredFix: record.Get[string](f, "required_fix"), Document: raw})
	}
	for _, section := range []struct {
		key string
		dst *[]string
	}{{"checked_items", &out.CheckedItems}, {"residual_risks", &out.Risks}} {
		for _, raw := range record.Get[[]json.RawMessage](d, section.key) {
			var value string
			if e = json.Unmarshal(raw, &value); e != nil {
				o, e := record.Decode[record.Object](string(raw))
				if e != nil {
					return nil, e
				}
				value = record.Get[string](o, "text")
			}
			*section.dst = append(*section.dst, value)
		}
	}
	if a := record.Get[record.Object](d, "assessments"); a != nil {
		requirements := record.Get[record.Object](a, "requirements")
		code := record.Get[record.Object](a, "code_quality")
		out.Assessments = &ports.ReviewAssessments{Requirements: ports.Assessment{Conclusion: record.Get[string](requirements, "conclusion"), Summary: record.Get[string](requirements, "summary")},
			CodeQuality: ports.Assessment{Conclusion: record.Get[string](code, "conclusion"), Summary: record.Get[string](code, "summary")}, MissingEvidence: record.Get[[]string](a, "missing_evidence")}
	}
	return out, nil
}

// Single and panel reviews both publish their final round verdict in reviews.
func (s *Local) ReworkFindings(ctx context.Context, task ports.TaskID, run ports.RunID, product ports.ProductID, config ports.SHA256) ([]ports.Finding, error) {
	var findings []ports.Finding
	err := s.read(ctx, func(tx *sql.Tx) error {
		var doc string
		err := tx.QueryRowContext(ctx, `SELECT verdict_json FROM reviews
			WHERE task_id=? AND run_id=? AND product_id=? AND reviewer_sha256=? ORDER BY id DESC LIMIT 1`,
			task, run, product, config).Scan(&doc)
		if errors.Is(err, sql.ErrNoRows) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if err != nil {
			return err
		}
		v, err := decodeVerdict(&doc)
		if err != nil {
			return err
		}
		if v == nil || v.Verdict != "request_changes" || len(v.Findings) == 0 {
			return record.Error(ports.ErrInvalidEvidence)
		}
		findings = v.Findings
		return nil
	})
	return findings, err
}

func (s *Local) SaveReview(ctx context.Context, r ports.ReviewReceipt) (out ports.ProofRef, err error) {
	b := r.Binding
	if !r.Result.OK || r.Result.Verdict == nil || b.Round < 1 || b.ConfigSHA == "" || b.Product == "" || r.Tripwire == nil ||
		r.Tripwire.State != ports.ObservationWitnessed || r.Tripwire.After == nil || r.Tripwire.Before != *r.Tripwire.After {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, _, e := s.owned(ctx, tx, b.Run, false)
		if e != nil {
			return e
		}
		if t.Reviewer == nil || t.Reviewer.Digest != b.ConfigSHA {
			return record.Error(ports.ErrBindingChanged)
		}
		doc, e := wireVerdict(r.Result.Verdict)
		if e != nil {
			return e
		}
		var id int64
		e = tx.QueryRowContext(ctx, `INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,session_id,created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?) RETURNING id`, b.Run.Task.ID, b.Run.RunID, b.Round, r.Adapter, r.Result.Verdict.Verdict, doc, b.Product, b.ConfigSHA, r.Result.SessionID, record.Now()).Scan(&id)
		if e != nil {
			return e
		}
		if b.InputSHA != "" {
			rows, e := inputs(ctx, tx, b.Run.Task.ID)
			if e != nil {
				return e
			}
			snapshot, e := s.snapshot(ctx, tx, b.Run, rows, false)
			if e != nil {
				return e
			}
			if snapshot.Digest != b.InputSHA || r.Adapter != t.Reviewer.Agent.Kind {
				return record.Error(ports.ErrBindingChanged)
			}
			facts := approvalApplicability{ReviewID: id, Product: b.Product, Base: t.Spec.Base, Config: b.ConfigSHA, Spec: t.Spec.Digest,
				Input: snapshotDocument{Revision: snapshot.Revision, Digest: snapshot.Digest}}
			if _, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "single_review_applicability", facts); e != nil {
				return e
			}
		}
		if _, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "review_result_recorded", map[string]any{
			"attempt": b.Run.Attempt, "review_id": id, "round": b.Round, "product_id": b.Product, "verdict": r.Result.Verdict.Verdict,
		}); e != nil {
			return e
		}
		out = ports.ProofRef{Source: ports.ProofReviewer, Instance: s.instance, RowID: &id, Binding: ports.ProofBinding{TaskID: b.Run.Task.ID, RunID: &b.Run.RunID, ProductID: &b.Product, ConfigSHA: &b.ConfigSHA}}
		return nil
	})
	return
}
