package sqlite

import (
	"context"
	"database/sql"
	"math"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// The identity columns match SaveUsage and the historical Python writer. Each
// scope contributes its last cumulative sample, or all deltas if none exists.
const effectiveUsage = `WITH samples AS (
	SELECT id,run_id,detail_json AS d,
		max(CASE WHEN json_extract(detail_json,'$.mode')='cumulative' THEN id END)
		OVER (PARTITION BY run_id,json_extract(detail_json,'$.attempt'),json_extract(detail_json,'$.provider'),
			json_extract(detail_json,'$.source'),json_extract(detail_json,'$.thread_sha256'),
			json_extract(detail_json,'$.scope')) AS cumulative
	FROM events WHERE task_id=? AND kind='worker_usage'
), effective AS (SELECT id,run_id,d FROM samples WHERE id=cumulative
	OR (cumulative IS NULL AND json_extract(d,'$.mode')='delta')) `

func (s *Local) RuntimeEvidence(ctx context.Context, task ports.TaskID, section ports.EvidenceSection, cursor int64, limit int) (out ports.JSONDocument, err error) {
	if cursor < 0 || limit < 1 || limit > 100 {
		return nil, record.Error(ports.ErrUsage)
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		scan := func(row scanner) (record.Object, error) {
			var raw string
			if err := row.Scan(&raw); err != nil {
				return nil, err
			}
			return record.Decode[record.Object](raw)
		}
		doc := make(map[string]any)
		var rows []record.Object
		var err error
		switch section {
		case ports.EvidenceUsage:
			rows, err = readRows(ctx, tx, scan, effectiveUsage+`
				SELECT json_object('cursor',id,'run_id',run_id,
					'source',json_extract(d,'$.source'),'scope',json_extract(d,'$.scope'),
					'mode',json_extract(d,'$.mode'),'attempt',json_extract(d,'$.attempt'),
					'provider',json_extract(d,'$.provider'),'sample_id',json_extract(d,'$.sample_id'),
					'input_tokens',json_extract(d,'$.input_tokens'),'output_tokens',json_extract(d,'$.output_tokens'),
					'cache_read_tokens',json_extract(d,'$.cache_read_tokens'),
					'cache_write_tokens',json_extract(d,'$.cache_write_tokens'),
					'reasoning_tokens',json_extract(d,'$.reasoning_tokens'),'total_tokens',json_extract(d,'$.total_tokens'),
					'native_cost',json_extract(d,'$.native_cost'),'currency',json_extract(d,'$.currency'),
					'estimated_cost',json_extract(d,'$.estimated_cost'),'estimated_currency',json_extract(d,'$.estimated_currency'))
				FROM effective WHERE id>? ORDER BY id LIMIT ?`, task, cursor, limit+1)
		case ports.EvidenceRuntime, ports.EvidenceIncidents:
			rows, err = readRows(ctx, tx, scan, `WITH incidents AS (
				SELECT id,created_at,detail_json AS d,
					coalesce(json_extract(detail_json,'$.fingerprint'), 'run:'||run_id||':'||coalesce(json_extract(detail_json,'$.Reason'),'unknown'), 'event:'||id) AS identity
				FROM events WHERE task_id=? AND kind IN ('worker_failure_evidence','runtime_incident')
			)
			SELECT json_object('task_id',?,'cursor',min(id),'latest_event',max(id),'first_seen',min(created_at),
				'last_seen',max(created_at),'occurrences',count(*),'fingerprint',identity,
				'provider',json_extract(d,'$.provider'),'category',json_extract(d,'$.category'),
				'phase',json_extract(d,'$.phase'),'origin',json_extract(d,'$.origin'),
				'code',coalesce(json_extract(d,'$.code'),json_extract(d,'$.Reason')))
			FROM incidents GROUP BY identity HAVING min(id)>? ORDER BY min(id) LIMIT ?`, task, task, cursor, limit+1)
		default:
			return record.Error(ports.ErrUsage)
		}
		if err != nil {
			return err
		}
		more := len(rows) > limit
		var next *int64
		if more {
			rows = rows[:limit]
			value := record.Get[int64](rows[limit-1], "cursor")
			next = &value
		}
		if rows == nil {
			rows = []record.Object{}
		}
		if section == ports.EvidenceUsage {
			doc["samples"] = rows
		} else {
			doc["incidents"] = rows
		}
		if section == ports.EvidenceRuntime || section == ports.EvidenceUsage {
			usage, err := usageSummary(ctx, tx, task)
			if err != nil {
				return err
			}
			doc["usage"] = usage
		}
		if section == ports.EvidenceRuntime {
			doc["incidents_truncated"] = more
		} else {
			doc["next_cursor"] = next
		}
		raw, err := record.JSON(doc)
		out = record.Document(raw)
		return err
	})
	return
}

func usageSummary(ctx context.Context, tx *sql.Tx, task ports.TaskID) (map[string]any, error) {
	keys := []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "total_tokens"}
	var samples, observed, attempts int
	var historical bool
	if err := tx.QueryRowContext(ctx, effectiveUsage+`SELECT
		(SELECT count(*) FROM effective),
		(SELECT count(*) FROM (SELECT 1 FROM samples GROUP BY run_id,json_extract(d,'$.attempt'))),
		(SELECT count(*) FROM events WHERE task_id=? AND kind='worker_dispatch_open'),
		EXISTS(SELECT 1 FROM events e WHERE e.task_id=? AND e.kind='worker_started'
			AND NOT EXISTS (SELECT 1 FROM events d WHERE d.task_id=e.task_id AND d.run_id=e.run_id AND d.kind='worker_dispatch_open'))`,
		task, task, task).Scan(&samples, &observed, &attempts, &historical); err != nil {
		return nil, err
	}
	out := map[string]any{"samples": samples, "observed_attempts": observed, "recorded_attempts": attempts,
		"historical_unknown": historical, "sampling": "worker_invocations",
		"native_cost": nil, "currency": nil, "estimated_cost": nil, "estimated_currency": nil}
	for _, key := range keys {
		out[key] = nil
	}
	if samples > 0 && observed == attempts && !historical {
		for _, key := range keys {
			var integer sql.NullInt64
			path := "$." + key
			err := tx.QueryRowContext(ctx, effectiveUsage+
				"SELECT CASE WHEN count(CASE WHEN typeof(json_extract(d,?))='integer' AND json_extract(d,?)>=0 THEN 1 END)=count(*) THEN sum(json_extract(d,?)) END FROM effective",
				task, path, path, path).Scan(&integer)
			if err != nil {
				return nil, err
			}
			if integer.Valid {
				out[key] = integer.Int64
			}
		}
		for _, field := range []struct{ amount, currency string }{
			{"native_cost", "currency"}, {"estimated_cost", "estimated_currency"},
		} {
			var amount sql.NullFloat64
			var currency sql.NullString
			path, unit := "$."+field.amount, "$."+field.currency
			err := tx.QueryRowContext(ctx, effectiveUsage+`
				SELECT CASE WHEN count(CASE WHEN typeof(json_extract(d,?)) IN ('integer','real')
					AND json_extract(d,?)>=0 AND json_extract(d,?)<1e308 THEN 1 END)=count(*)
					THEN sum(json_extract(d,?)) END,
				CASE WHEN count(json_extract(d,?))=count(*) AND count(DISTINCT json_extract(d,?))=1
					THEN min(json_extract(d,?)) END FROM effective`, task, path, path, path, path, unit, unit, unit).Scan(&amount, &currency)
			if err != nil {
				return nil, err
			}
			if amount.Valid && !math.IsInf(amount.Float64, 0) && currency.Valid && validUsageCurrency(currency.String) {
				out[field.amount], out[field.currency] = amount.Float64, currency.String
			}
		}
	}
	return out, nil
}

// AuthenticationEvidence returns the latest run-bound terminal witness in the
// historical public shape. Provider messages and credentials stay private.
func (s *Local) AuthenticationEvidence(ctx context.Context, id ports.TaskID, run ports.RunID) (out map[string]any, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var kind, raw string
		var event ports.EventID
		var at float64
		err := tx.QueryRowContext(ctx, `SELECT id,kind,detail_json,created_at FROM events
			WHERE task_id=? AND run_id=? AND kind IN ('review_failed','worker_finished')
			ORDER BY id DESC LIMIT 1`, id, run).Scan(&event, &kind, &raw, &at)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		detail, err := record.Decode[record.Object](raw)
		if err != nil {
			return err
		}
		if record.Get[string](detail, "code") != "AUTH_BLOCKED" {
			return nil
		}
		switch witness := record.Get[string](detail, "auth_witness"); witness {
		case "stderr", "stdout_diagnostic", "terminal_error":
			out = map[string]any{"source": kind, "event_id": event, "at": at, "witness": witness}
		}
		return nil
	})
	return
}
