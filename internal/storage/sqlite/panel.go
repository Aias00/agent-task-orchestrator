package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"golang.org/x/text/unicode/norm"
)

type panelMember struct {
	id             string
	initial, final *ports.ReviewVerdict
	responses      []record.Object
}

type panelFinding struct {
	member  string
	finding ports.Finding
}

func (s *Local) effectiveReviewMember(cfg *ports.ReviewerConfig, position int, id string) (string, ports.SHA256, error) {
	if cfg == nil || s.codec == nil {
		return "", "", record.Error(ports.ErrInvalidEvidence)
	}
	doc, e := record.Decode[record.Object](string(cfg.Document))
	if e != nil {
		return "", "", e
	}
	members := record.Get[[]record.Object](doc, "members")
	if position < 0 || position >= len(members) || record.Get[string](members[position], "id") != id {
		return "", "", record.Error(ports.ErrBindingChanged)
	}
	m := members[position]
	checklist := append(make([]string, 0), record.Get[[]string](doc, "checklist")...)
	checklist = append(checklist, record.Get[[]string](m, "checklist")...)
	if e = m.Set("checklist", checklist); e != nil {
		return "", "", e
	}
	m["design_docs"] = doc["design_docs"]
	m["max_review_rounds"] = doc["max_review_rounds"]
	raw, e := record.JSON(m)
	if e != nil {
		return "", "", e
	}
	canonical, e := s.codec.CanonicalJSON(record.Document(raw))
	if e != nil {
		return "", "", e
	}
	return string(canonical), record.Digest(canonical), nil
}

func (s *Local) aggregateReview(ctx context.Context, tx *sql.Tx, g ports.ReviewGroup) (string, string, error) {
	if s.codec == nil {
		return "", "", record.Error(ports.ErrInvalidJSON)
	}
	t, e := s.task(ctx, tx, g.Binding.Run.Task.ID)
	if e != nil {
		return "", "", e
	}
	cfg := t.Reviewer
	if cfg == nil || cfg.Digest != g.Binding.ConfigSHA || cfg.CrossReview != g.Config.CrossReview {
		return "", "", record.Error(ports.ErrInvalidEvidence)
	}
	members, e := memberRows(ctx, tx, g.ID, nil)
	if e != nil {
		return "", "", e
	}
	if len(members) != len(cfg.Members) || len(members) < 2 || (cfg.CrossReview && len(members) != 2) {
		return "", "", record.Error(ports.ErrInvalidEvidence)
	}
	panel := make([]panelMember, 0, len(members))
	for i, m := range members {
		if m.position != i || m.name != cfg.Members[i].ID || m.state != "completed" {
			return "", "", record.Error(ports.ErrInvalidEvidence)
		}
		_, expected, e := s.effectiveReviewMember(cfg, i, m.name)
		if e != nil {
			return "", "", e
		}
		original, e := s.codec.CanonicalJSON(record.Document(m.config))
		if e != nil {
			return "", "", e
		}
		if expected != m.configSHA || record.Digest(original) != expected {
			return "", "", record.Error(ports.ErrInvalidEvidence)
		}
		verdict, e := decodeVerdict(m.verdict)
		if e != nil {
			return "", "", e
		}
		if verdict == nil {
			return "", "", record.Error(ports.ErrInvalidEvidence)
		}
		result := panelMember{id: m.name, initial: verdict, final: verdict}
		if cfg.CrossReview {
			if m.responseState == nil || *m.responseState != "completed" || m.response == nil {
				return "", "", record.Error(ports.ErrInvalidEvidence)
			}
			response, e := record.Decode[record.Object](*m.response)
			if e != nil {
				return "", "", e
			}
			doc := string(response["verdict"])
			result.final, e = decodeVerdict(&doc)
			if e != nil {
				return "", "", e
			}
			if result.final == nil {
				return "", "", record.Error(ports.ErrInvalidEvidence)
			}
			result.responses = record.Get[[]record.Object](response, "responses")
			if result.responses == nil {
				return "", "", record.Error(ports.ErrInvalidEvidence)
			}
		}
		panel = append(panel, result)
	}
	findings := []map[string]any{}
	sourceKeys := map[string]map[[2]string]bool{}
	index := map[string]int{}
	count := 0
	add := func(f panelFinding) error {
		if f.finding.ID == "" || f.finding.Severity == "" || f.finding.File == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		key := map[string]string{"severity": f.finding.Severity, "category": f.finding.Category, "file": f.finding.File,
			"lines": f.finding.Lines, "title": strings.Join(strings.Fields(norm.NFC.String(f.finding.Title)), " "),
			"evidence":     strings.ReplaceAll(norm.NFC.String(f.finding.Evidence), "\r\n", "\n"),
			"required_fix": strings.ReplaceAll(norm.NFC.String(f.finding.RequiredFix), "\r\n", "\n")}
		raw, e := record.JSON(key)
		if e != nil {
			return e
		}
		canonical, e := s.codec.CanonicalJSON(record.Document(raw))
		if e != nil {
			return e
		}
		fingerprint := string(record.Digest(canonical))
		i, exists := index[fingerprint]
		if !exists {
			i = len(findings)
			index[fingerprint] = i
			sourceKeys[fingerprint] = map[[2]string]bool{}
			findings = append(findings, map[string]any{"id": "finding-" + fingerprint, "severity": f.finding.Severity,
				"category": f.finding.Category, "file": f.finding.File, "lines": f.finding.Lines, "title": f.finding.Title,
				"evidence": f.finding.Evidence, "required_fix": f.finding.RequiredFix, "sources": []map[string]string{}})
		}
		pair := [2]string{f.member, f.finding.ID}
		if !sourceKeys[fingerprint][pair] {
			sourceKeys[fingerprint][pair] = true
			findings[i]["sources"] = append(findings[i]["sources"].([]map[string]string), map[string]string{"member_id": f.member, "finding_id": f.finding.ID})
			count++
		}
		return nil
	}
	decision := "approve"
	checked := []map[string]string{}
	risks := []map[string]string{}
	var unresolved []panelFinding
	for i, m := range panel {
		switch m.final.Verdict {
		case "blocked":
			decision = "blocked"
		case "request_changes":
			if decision != "blocked" {
				decision = "request_changes"
			}
		case "approve":
		default:
			return "", "", record.Error(ports.ErrInvalidEvidence)
		}
		blocker := false
		for _, f := range m.final.Findings {
			if f.Severity == "blocker" {
				blocker = true
			}
			if e = add(panelFinding{member: m.id, finding: f}); e != nil {
				return "", "", e
			}
		}
		if (m.final.Verdict == "approve" && blocker) || (m.final.Verdict == "request_changes" && !blocker) {
			return "", "", record.Error(ports.ErrInvalidEvidence)
		}
		for _, item := range m.final.CheckedItems {
			checked = append(checked, map[string]string{"member_id": m.id, "text": item})
		}
		for _, item := range m.final.Risks {
			risks = append(risks, map[string]string{"member_id": m.id, "text": item})
		}
		if !cfg.CrossReview {
			continue
		}
		peer := panel[1-i]
		known := map[string]ports.Finding{}
		for _, f := range peer.initial.Findings {
			known[f.ID] = f
		}
		seen := map[string]bool{}
		for _, reply := range m.responses {
			id := record.Get[string](reply, "finding_id")
			f, ok := known[id]
			if !ok || seen[id] || strings.TrimSpace(record.Get[string](reply, "rationale")) == "" {
				return "", "", record.Error(ports.ErrInvalidEvidence)
			}
			seen[id] = true
			switch record.Get[string](reply, "disposition") {
			case "agree", "disagree":
			case "needs_evidence":
				if f.Severity == "blocker" {
					unresolved = append(unresolved, panelFinding{member: peer.id, finding: f})
				}
			default:
				return "", "", record.Error(ports.ErrInvalidEvidence)
			}
		}
		if len(seen) != len(known) {
			return "", "", record.Error(ports.ErrInvalidEvidence)
		}
	}
	for _, u := range unresolved {
		if e = add(u); e != nil {
			return "", "", e
		}
	}
	if len(unresolved) > 0 && decision == "approve" {
		decision = "request_changes"
	}
	summary := fmt.Sprintf("All %d members completed; aggregate: %s.", len(panel), decision)
	if len(unresolved) > 0 {
		summary += fmt.Sprintf(" %d initial blocker(s) still need evidence.", len(unresolved))
	}
	doc, e := record.JSON(map[string]any{"type": "joint_review", "policy": "all", "verdict": decision, "summary": summary,
		"findings": findings, "checked_items": checked, "residual_risks": risks, "source_finding_count": count})
	return doc, decision, e
}

func (s *Local) requirePanelApproval(ctx context.Context, tx *sql.Tx, t taskRow, p *ports.Product, run ports.RunID, strictRun bool) error {
	if t.Reviewer == nil || p == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	var savedRun ports.RunID
	var savedProduct ports.ProductID
	var state, saved string
	var groupID int64
	var outcome *string
	e := tx.QueryRowContext(ctx, `SELECT g.id,g.run_id,g.product_id,g.state,g.verdict_json,r.outcome FROM review_groups g
		JOIN runs r ON r.id=g.run_id AND r.task_id=g.task_id WHERE g.task_id=? ORDER BY g.id DESC LIMIT 1`,
		t.Summary.Task.ID).Scan(&groupID, &savedRun, &savedProduct, &state, &saved, &outcome)
	if e != nil {
		return e
	}
	if savedProduct != p.ID || state != "completed" || (savedRun != run && (strictRun || outcome == nil || *outcome != "completed")) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	g, e := s.group(ctx, tx, t.Summary.Task.ID, &groupID)
	if e != nil {
		return e
	}
	current, verdict, e := s.aggregateReview(ctx, tx, *g)
	if e != nil {
		return e
	}
	if verdict != "approve" {
		return record.Error(ports.ErrInvalidEvidence)
	}
	a, e := s.codec.CanonicalJSON(record.Document(current))
	if e != nil {
		return e
	}
	b, e := s.codec.CanonicalJSON(record.Document(saved))
	if e != nil {
		return e
	}
	if string(a) != string(b) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}
