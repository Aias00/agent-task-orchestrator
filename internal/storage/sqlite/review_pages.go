package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func jsonPage(out *ports.ReviewPage, docs []json.RawMessage, cursor int64, limit int) {
	total := int64(len(docs))
	out.Total = &total
	start := min(cursor, total)
	end := min(start+int64(limit), int64(len(docs)))
	out.Items = docs[start:end]
	if end < int64(len(docs)) {
		out.HasMore = true
		out.NextCursor = &end
	}
}

func verdictItems(doc *string, section string) ([]json.RawMessage, error) {
	if doc == nil || *doc == "null" {
		return nil, record.Error(ports.ErrInvalidEvidence)
	}
	d, e := record.Decode[record.Object](*doc)
	if e != nil {
		return nil, e
	}
	switch section {
	case "checked_items", "findings", "residual_risks":
	default:
		return nil, record.Error(ports.ErrUsage)
	}
	value, ok := d[section]
	if !ok {
		return nil, record.Error(ports.ErrInvalidEvidence)
	}
	return record.Decode[[]json.RawMessage](string(value))
}

type reviewMemberRow struct {
	name, state       string
	position          int
	verdict, response *string
	responseState     *string
	config            string
	configSHA         ports.SHA256
}

func (s *Local) reviewSummary(ctx context.Context, tx *sql.Tx, id int64, task ports.TaskID) (json.RawMessage, error) {
	var run ports.RunID
	var product ports.ProductID
	var round int
	var config ports.SHA256
	var state string
	var cross bool
	var verdict, errorCode *string
	e := tx.QueryRowContext(ctx, `SELECT run_id,product_id,round,config_sha256,state,cross_review,verdict_json,error
		FROM review_groups WHERE id=? AND task_id=?`, id, task).Scan(&run, &product, &round, &config, &state, &cross, &verdict, &errorCode)
	if e != nil {
		return nil, e
	}
	rows, e := memberRows(ctx, tx, id, nil)
	if e != nil {
		return nil, e
	}
	items := make([]json.RawMessage, 0, len(rows))
	for _, r := range rows {
		x, e := memberSummary(r, false)
		if e != nil {
			return nil, e
		}
		items = append(items, x)
	}
	var value *string
	if verdict != nil && *verdict != "null" {
		doc, e := record.Decode[record.Object](*verdict)
		if e != nil {
			return nil, e
		}
		value = record.Get[*string](doc, "verdict")
	}
	data, e := record.JSON(map[string]any{"group_id": id, "run_id": run, "product_id": product, "round": round, "config_sha256": config, "policy": "all",
		"state": state, "complete": state == "completed", "cross_review": cross, "verdict": value, "error": errorCode, "members": items})
	return record.Document(data), e
}

func memberRows(ctx context.Context, tx *sql.Tx, id int64, member *string) ([]reviewMemberRow, error) {
	return readRows(ctx, tx, func(row scanner) (r reviewMemberRow, e error) {
		e = row.Scan(&r.name, &r.position, &r.state, &r.verdict, &r.config, &r.configSHA, &r.response, &r.responseState)
		return
	}, `SELECT m.member_id,m.position,m.state,m.verdict_json,m.config_json,m.config_sha256,r.receipt_json,r.state
		FROM review_members m LEFT JOIN review_responses r USING(group_id,member_id)
		WHERE m.group_id=? AND (? IS NULL OR m.member_id=?) ORDER BY m.position`, id, member, member)
}

func memberSummary(r reviewMemberRow, details bool) (json.RawMessage, error) {
	obj := map[string]any{"member_id": r.name, "position": r.position, "state": r.state, "response_state": r.responseState}
	if r.verdict != nil && *r.verdict != "null" {
		d, e := record.Decode[record.Object](*r.verdict)
		if e != nil {
			return nil, e
		}
		obj["verdict"] = d["verdict"]
		obj["finding_count"] = len(record.Get[[]json.RawMessage](d, "findings"))
		if details {
			obj["summary"] = d["summary"]
			obj["assessments"] = d["assessments"]
			obj["checked_item_count"] = len(record.Get[[]json.RawMessage](d, "checked_items"))
			obj["residual_risk_count"] = len(record.Get[[]json.RawMessage](d, "residual_risks"))
		}
	}
	if details {
		d, e := record.Decode[record.Object](r.config)
		if e != nil {
			return nil, e
		}
		for key := range d {
			switch key {
			case "id", "agent", "session_mode", "timeout_seconds", "checklist":
			default:
				delete(d, key)
			}
		}
		obj["config"] = d
	}
	doc, e := record.JSON(obj)
	return record.Document(doc), e
}

func legacyReviewPage(ctx context.Context, tx *sql.Tx, id ports.TaskID, r ports.ReviewsRequest, out *ports.ReviewPage, cursor int64, limit int) error {
	if r.GroupID != nil || r.MemberID != nil {
		return record.Error(ports.ErrUsage)
	}
	if r.ReviewID != nil {
		var d string
		var run ports.RunID
		var product *ports.ProductID
		if e := tx.QueryRowContext(ctx, `SELECT verdict_json,run_id,product_id FROM reviews WHERE task_id=? AND id=? AND reviewer_kind<>'panel'`, id, r.ReviewID).Scan(&d, &run, &product); e != nil {
			return e
		}
		items, e := verdictItems(&d, string(out.Section))
		if e != nil {
			return e
		}
		jsonPage(out, items, cursor, limit)
		fields := record.Get[record.Object](record.Object{"verdict": record.Document(d)}, "verdict")
		meta := map[string]any{"run_id": run, "product_id": product}
		if raw, ok := fields["assessments"]; ok {
			meta["assessments"] = raw
		}
		raw, e := record.JSON(meta)
		out.Metadata = record.Document(raw)
		return e
	}
	var total int64
	if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM reviews WHERE task_id=? AND reviewer_kind<>'panel'`, id).Scan(&total); e != nil {
		return e
	}
	out.Total = &total
	type item struct {
		id  int64
		doc json.RawMessage
	}
	rows, e := readRows(ctx, tx, func(row scanner) (item, error) {
		var out item
		var raw, kind, verdict string
		var run ports.RunID
		var round int
		var product *ports.ProductID
		if e := row.Scan(&out.id, &raw, &kind, &verdict, &run, &round, &product); e != nil {
			return out, e
		}
		m, e := record.Decode[record.Object](raw)
		if e != nil {
			return out, e
		}
		fields := map[string]any{"review_id": out.id, "run_id": run, "round": round, "reviewer_kind": kind, "verdict": verdict, "product_id": product,
			"summary": m["summary"], "finding_count": len(record.Get[[]json.RawMessage](m, "findings"))}
		if raw, ok := m["assessments"]; ok {
			fields["assessments"] = raw
		}
		doc, e := record.JSON(fields)
		out.doc = record.Document(doc)
		return out, e
	}, `SELECT id,verdict_json,reviewer_kind,verdict,run_id,round,product_id FROM reviews WHERE task_id=? AND reviewer_kind<>'panel'
		AND id>? ORDER BY id LIMIT ?`, id, cursor, limit+1)
	if e != nil {
		return e
	}
	if len(rows) > limit {
		out.HasMore = true
		rows = rows[:limit]
		out.NextCursor = &rows[len(rows)-1].id
	}
	for _, r := range rows {
		out.Items = append(out.Items, r.doc)
	}
	return nil
}

func (s *Local) ReadReviews(ctx context.Context, id ports.TaskID, r ports.ReviewsRequest) (out ports.ReviewPage, err error) {
	out.Section = ports.ReviewGroups
	if r.Section != nil {
		out.Section = *r.Section
	}
	cursor, limit := int64(0), 20
	if r.Page.Cursor != nil {
		cursor = *r.Page.Cursor
	}
	if r.Page.Limit != nil {
		limit = *r.Page.Limit
	}
	if cursor < 0 || limit < 1 || limit > 20 || (r.GroupID != nil && *r.GroupID < 1) || (r.ReviewID != nil && *r.ReviewID < 1) {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		if out.Section == ports.ReviewLegacy || r.ReviewID != nil {
			return legacyReviewPage(ctx, tx, id, r, &out, cursor, limit)
		}
		if r.GroupID == nil {
			if out.Section != ports.ReviewGroups || r.MemberID != nil {
				return record.Error(ports.ErrUsage)
			}
			var total int64
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM review_groups WHERE task_id=?`, id).Scan(&total); e != nil {
				return e
			}
			out.Total = &total
			ids, e := readRows(ctx, tx, func(row scanner) (i int64, e error) { e = row.Scan(&i); return },
				"SELECT id FROM review_groups WHERE task_id=? AND id>? ORDER BY id LIMIT ?", id, cursor, limit+1)
			if e != nil {
				return e
			}
			if len(ids) > limit {
				out.HasMore = true
				ids = ids[:limit]
				out.NextCursor = &ids[len(ids)-1]
			}
			for _, group := range ids {
				doc, e := s.reviewSummary(ctx, tx, group, id)
				if e != nil {
					return e
				}
				out.Items = append(out.Items, doc)
			}
			return nil
		}
		var aggregate *string
		var cross bool
		if e := tx.QueryRowContext(ctx, "SELECT verdict_json,cross_review FROM review_groups WHERE task_id=? AND id=?", id, r.GroupID).Scan(&aggregate, &cross); e != nil {
			return e
		}
		items := []json.RawMessage{}
		members, e := memberRows(ctx, tx, *r.GroupID, r.MemberID)
		if e != nil {
			return e
		}
		if r.MemberID != nil && len(members) == 0 {
			return record.Error(ports.ErrNotFound)
		}
		switch out.Section {
		case ports.ReviewGroups:
			if r.MemberID != nil {
				return record.Error(ports.ErrUsage)
			}
			doc, e := s.reviewSummary(ctx, tx, *r.GroupID, id)
			if e != nil {
				return e
			}
			items = append(items, doc)
		case ports.ReviewMembers:
			for _, m := range members {
				doc, e := memberSummary(m, true)
				if e != nil {
					return e
				}
				items = append(items, doc)
			}
		case ports.ReviewResponses:
			if !cross {
				return record.Error(ports.ErrUsage)
			}
			all, e := memberRows(ctx, tx, *r.GroupID, nil)
			if e != nil {
				return e
			}
			for _, m := range members {
				if m.response == nil || *m.response == "null" || m.responseState == nil || *m.responseState != "completed" {
					continue
				}
				if len(all) != 2 || m.position < 0 || m.position > 1 {
					return record.Error(ports.ErrStateCorrupt)
				}
				receipt, e := record.Decode[record.Object](*m.response)
				if e != nil {
					return e
				}
				for _, response := range record.Get[[]record.Object](receipt, "responses") {
					if e = response.Set("member_id", m.name); e != nil {
						return e
					}
					if e = response.Set("peer_member_id", all[1-m.position].name); e != nil {
						return e
					}
					doc, e := record.JSON(response)
					if e != nil {
						return e
					}
					items = append(items, record.Document(doc))
				}
			}
		default:
			section := string(out.Section)
			verdict := aggregate
			if r.MemberID != nil {
				verdict = members[0].verdict
			}
			if strings.HasPrefix(section, "revised_") {
				if !cross || r.MemberID == nil {
					return record.Error(ports.ErrUsage)
				}
				m := members[0]
				if m.response == nil || m.responseState == nil || *m.responseState != "completed" {
					return record.Error(ports.ErrInvalidEvidence)
				}
				d, e := record.Decode[record.Object](*m.response)
				if e != nil {
					return e
				}
				v := string(d["verdict"])
				verdict = &v
				section = strings.TrimPrefix(section, "revised_")
			}
			items, e = verdictItems(verdict, section)
			if e != nil {
				return e
			}
			fields, e := record.Decode[record.Object](*verdict)
			if e != nil {
				return e
			}
			meta := record.Object{}
			for _, key := range []string{"verdict", "summary", "assessments"} {
				if raw, ok := fields[key]; ok {
					meta[key] = raw
				}
			}
			raw, e := record.JSON(meta)
			if e != nil {
				return e
			}
			out.Metadata = record.Document(raw)
		}
		jsonPage(&out, items, cursor, limit)
		return nil
	})
	return
}

// StatusReviews projects only summary data and checks whether each receipt
// matches the current run, product and effective reviewer digest.
func (s *Local) StatusReviews(ctx context.Context, row ports.TaskRecord, run *ports.RunID) (review, panel ports.JSONDocument, err error) {
	id := row.Summary.Task.ID
	var product ports.ProductID
	if row.Product != nil && run != nil && row.Product.Run.RunID == *run {
		product = row.Product.ID
	}
	var reviewer ports.SHA256
	if row.Reviewer != nil {
		reviewer = row.Reviewer.Digest
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		var reviewedRun ports.RunID
		var reviewedProduct *ports.ProductID
		var config *ports.SHA256
		var kind, verdict, rawVerdict string
		var round int
		err := tx.QueryRowContext(ctx, `SELECT run_id,product_id,reviewer_sha256,reviewer_kind,verdict,round,verdict_json
			FROM reviews WHERE task_id=? ORDER BY id DESC LIMIT 1`, id).
			Scan(&reviewedRun, &reviewedProduct, &config, &kind, &verdict, &round, &rawVerdict)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			current := run != nil && reviewedRun == *run && reviewedProduct != nil && *reviewedProduct == product &&
				product != "" && config != nil && *config == reviewer && reviewer != ""
			summary := map[string]any{"run_id": reviewedRun, "product_id": reviewedProduct,
				"reviewer_kind": kind, "verdict": verdict, "round": round, "current": current}
			if current {
				fields, err := record.Decode[record.Object](rawVerdict)
				if err != nil {
					return err
				}
				if assessments, ok := fields["assessments"]; ok {
					summary["assessments"] = assessments
				}
			}
			data, err := record.JSON(summary)
			if err != nil {
				return err
			}
			review = record.Document(data)
		}
		var group int64
		err = tx.QueryRowContext(ctx, "SELECT id FROM review_groups WHERE task_id=? ORDER BY id DESC LIMIT 1", id).Scan(&group)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		doc, err := s.reviewSummary(ctx, tx, group, id)
		if err != nil {
			return err
		}
		fields, err := record.Decode[record.Object](string(doc))
		if err != nil {
			return err
		}
		current := run != nil && record.Get[ports.RunID](fields, "run_id") == *run && product != "" &&
			record.Get[ports.ProductID](fields, "product_id") == product && reviewer != "" &&
			record.Get[ports.SHA256](fields, "config_sha256") == reviewer
		if err := fields.Set("current", current); err != nil {
			return err
		}
		data, err := record.JSON(fields)
		panel = record.Document(data)
		return err
	})
	return
}
