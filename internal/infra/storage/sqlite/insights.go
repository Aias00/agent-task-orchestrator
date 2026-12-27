package sqlite

import (
	"context"
	"database/sql"
	"math"
	"regexp"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var publicRunCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

func (s *Local) RunUsage(ctx context.Context, id ports.TaskID, agent ports.AgentSelection, run *ports.RunID, offset int64, size int) (out ports.RunUsagePage, err error) {
	if offset < 0 || size < 1 || size > 100 {
		return out, record.Error(ports.ErrUsage)
	}
	if run != nil && !contract.ValidID(string(*run), "run") {
		return out, record.Error(ports.ErrInvalidID)
	}
	out.Runs = []ports.RunUsage{}
	err = s.read(ctx, func(tx *sql.Tx) error {
		// Run creation and usage remain in the task authority. The sample CTE
		// matches the existing historical cumulative/delta reduction contract.
		rows, err := tx.QueryContext(ctx, effectiveUsage+`
			, page AS (
				SELECT id,kind,phase,outcome,error_code,created_at,settled_at
				FROM runs WHERE task_id=? AND (? IS NULL OR id=?) ORDER BY created_at,id LIMIT ? OFFSET ?
			), dispatches AS (
				SELECT e.run_id, count(*) AS attempts,
					SUM(NOT EXISTS(SELECT 1 FROM effective s WHERE s.run_id=e.run_id
						AND json_extract(s.d,'$.attempt')=json_extract(e.detail_json,'$.attempt'))) AS missing,
					min(json_extract(e.detail_json,'$.worker.Kind')) AS provider,
					min(json_extract(e.detail_json,'$.worker.Model')) AS model,
					count(DISTINCT json_extract(e.detail_json,'$.worker.Kind')) AS providers,
					count(DISTINCT coalesce(json_extract(e.detail_json,'$.worker.Model'),'')) AS models,
					count(json_extract(e.detail_json,'$.worker.Kind')) AS recorded_agents
				FROM events e JOIN page p ON p.id=e.run_id WHERE e.task_id=? AND e.kind='worker_dispatch_open'
				GROUP BY e.run_id
			), totals AS (
				SELECT e.run_id,
					CASE WHEN count(json_extract(d,'$.input_tokens'))=count(*) THEN sum(json_extract(d,'$.input_tokens')) END AS input,
					CASE WHEN count(json_extract(d,'$.output_tokens'))=count(*) THEN sum(json_extract(d,'$.output_tokens')) END AS output,
					CASE WHEN count(json_extract(d,'$.cache_read_tokens'))=count(*) THEN sum(json_extract(d,'$.cache_read_tokens')) END AS cache_read,
					CASE WHEN count(json_extract(d,'$.cache_write_tokens'))=count(*) THEN sum(json_extract(d,'$.cache_write_tokens')) END AS cache_write,
					CASE WHEN count(json_extract(d,'$.reasoning_tokens'))=count(*) THEN sum(json_extract(d,'$.reasoning_tokens')) END AS reasoning,
					CASE WHEN count(json_extract(d,'$.total_tokens'))=count(*) THEN sum(json_extract(d,'$.total_tokens')) END AS total,
					CASE WHEN count(json_extract(d,'$.native_cost'))=count(*) AND count(json_extract(d,'$.currency'))=count(*)
						AND count(DISTINCT json_extract(d,'$.currency'))=1 THEN sum(json_extract(d,'$.native_cost')) END AS cost,
					min(json_extract(d,'$.currency')) AS currency,
					count(DISTINCT json_extract(d,'$.attempt')) AS observed,
					count(json_extract(d,'$.attempt'))=count(*) AS bound
				FROM effective e JOIN page p ON p.id=e.run_id GROUP BY e.run_id
			)
			SELECT p.id,p.kind,coalesce(p.outcome,p.phase),coalesce(p.error_code,''),p.created_at,p.settled_at,
				coalesce(a.attempts=t.observed AND a.missing=0 AND t.bound,false),t.input,t.output,t.cache_read,t.cache_write,t.reasoning,t.total,t.cost,t.currency,
				(SELECT count(*) FROM events WHERE task_id=? AND run_id=p.id AND kind IN ('worker_failure_evidence','runtime_incident')),
				coalesce(a.recorded_agents,0),coalesce(a.attempts,0),coalesce(a.providers,0),coalesce(a.models,0),
				coalesce(a.provider,''),coalesce(a.model,'')
			FROM page p LEFT JOIN totals t ON t.run_id=p.id LEFT JOIN dispatches a ON a.run_id=p.id
			ORDER BY p.created_at,p.id`, id, id, run, run, size+1, offset, id, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row ports.RunUsage
			var created float64
			var settled *float64
			var measured bool
			var currency *string
			var recordedAgents, attempts, providers, models int
			var provider, model string
			if err := rows.Scan(&row.Run, &row.Kind, &row.State, &row.Failure, &created, &settled,
				&measured, &row.Input, &row.Output, &row.CachedInput, &row.CacheWrite, &row.Reasoning, &row.Total, &row.NativeCost, &currency, &row.Incidents,
				&recordedAgents, &attempts, &providers, &models, &provider, &model); err != nil {
				return err
			}
			if len(out.Runs) == size {
				next := offset + int64(size)
				out.Next = &next
				break
			}
			if !contract.ValidID(string(row.Run), "run") {
				return record.Error(ports.ErrStateCorrupt)
			}
			row.Created = record.Time(created)
			if !contract.ValidAlias(row.State) {
				row.State = "unknown"
			}
			if !publicRunCode.MatchString(row.Failure) {
				row.Failure = ""
			}
			if settled != nil && *settled >= created && !math.IsInf(*settled, 0) {
				when, seconds := record.Time(*settled), *settled-created
				row.Settled, row.Elapsed = &when, &seconds
			}
			if row.Kind == ports.RunInitial || row.Kind == ports.RunResume {
				if recordedAgents == 0 {
					provider = string(agent.Kind)
					if agent.Model != nil {
						model = *agent.Model
					}
				}
				if (recordedAgents == 0 || recordedAgents == attempts && providers == 1) && contract.ValidAlias(provider) {
					row.Provider = ports.ProviderKind(provider)
					if (recordedAgents == 0 || models == 1) && contract.ValidModel(model) {
						row.Model = model
					}
				}
			}
			for _, counter := range []**int64{&row.Input, &row.Output, &row.CachedInput, &row.CacheWrite, &row.Reasoning, &row.Total} {
				if !measured || *counter != nil && **counter < 0 {
					*counter = nil
				}
			}
			if measured && row.NativeCost != nil && *row.NativeCost >= 0 && !math.IsInf(*row.NativeCost, 0) && currency != nil && validUsageCurrency(*currency) {
				row.Currency = *currency
			} else {
				row.NativeCost = nil
			}
			out.Runs = append(out.Runs, row)
		}
		return rows.Err()
	})
	return
}

func validUsageCurrency(value string) bool {
	if len(value) != 3 {
		return false
	}
	for _, r := range value {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

func (s *Local) ExecutionTimeline(ctx context.Context, id ports.TaskID, cursor int64, size int) (out ports.ExecutionTimelinePage, err error) {
	if cursor < 0 || size < 1 || size > 100 {
		return out, record.Error(ports.ErrUsage)
	}
	out.Events = []ports.ExecutionTimelineEvent{}
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,run_id,kind,created_at FROM events
			WHERE task_id=? AND id>? AND kind IN (
				'worker_started','worker_dispatch_open','worker_dispatch_resolved','worker_finished',
				'worker_failure_evidence','runtime_incident','checks_finished','checks_snapshot_changed',
				'review_turn_recorded','task_input_snapshot','task_input_offer','native_input_ack',
				'worker_input_provided','task_input_covered','runtime_reconciliation','native_turn_started','native_turn_terminal'
			) ORDER BY id LIMIT ?`, id, cursor, size+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(out.Events) == size {
				out.More = true
				break
			}
			var row ports.ExecutionTimelineEvent
			var at float64
			if err := rows.Scan(&row.Cursor, &row.Run, &row.Kind, &at); err != nil {
				return err
			}
			if row.Run != nil && !contract.ValidID(string(*row.Run), "run") {
				return record.Error(ports.ErrStateCorrupt)
			}
			row.At = record.Time(at)
			out.Events = append(out.Events, row)
			cursor = int64(row.Cursor)
		}
		out.Next = &cursor
		return rows.Err()
	})
	return
}
