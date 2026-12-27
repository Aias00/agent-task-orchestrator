package postgres

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

func saveBoardObservations(ctx context.Context, tx pgx.Tx, o ports.NodeObservation, receipt time.Time) error {
	if len(o.Board) > ports.BoardObservationBatchSize {
		return record.Error(ports.ErrInvalidEvidence)
	}
	seen := make(map[ports.TaskID]bool, len(o.Board))
	for _, sample := range o.Board {
		if !contract.ValidID(string(sample.TaskID), "task") || seen[sample.TaskID] || sample.RunID == nil ||
			!contract.ValidID(string(*sample.RunID), "run") || sample.Revision < 1 || sample.Cursor < 0 ||
			sample.Generation != nil && *sample.Generation < 0 ||
			sample.ExecutionCount < 1 || sample.WorkerStarts != nil && *sample.WorkerStarts < 0 ||
			len(sample.Questions) > ports.BoardQuestionLimit {
			return record.Error(ports.ErrInvalidEvidence)
		}
		seen[sample.TaskID] = true
	}
	data, err := record.JSON(boardSamplesOnReceiptClock(o.Board, *o.ObservedAt, receipt))
	if err != nil {
		return err
	}
	// A direct node and a proxy node use the same admission fence. A sample
	// that raced a new run or generation is simply absent from the join.
	_, err = tx.Exec(ctx, saveBoardObservationsSQL, o.Binding.Node, o.Binding.Instance, receipt, data)
	return err
}

// Keep worker and diff sample ages relative to the heartbeat while admitting
// freshness on the authority clock. Validate event times on the source
// clock and retain them so heartbeat latency cannot move a transition.
func boardSamplesOnReceiptClock(samples []ports.BoardObservation, observed, receipt time.Time) []ports.BoardObservation {
	onReceiptClock := func(at *time.Time) *time.Time {
		if at == nil || at.IsZero() {
			return at
		}
		t := receipt.Add(at.Sub(observed)).UTC()
		return &t
	}
	out := slices.Clone(samples)
	for i := range out {
		s := &out[i]
		s.ActiveWorkerAt = onReceiptClock(s.ActiveWorkerAt)
		s.DiffUnavailableAt = onReceiptClock(s.DiffUnavailableAt)
		if stall := s.Stall; stall != nil {
			s.Stall = nil
			if s.RunActive && s.Activity == "quiet" && contract.ValidID(stall.AlertID, "alert") &&
				!stall.ObservedAt.IsZero() && !stall.ObservedAt.After(observed) && !stall.ExpiresAt.Before(observed) &&
				stall.ExpiresAt.Sub(stall.ObservedAt) <= 2*time.Hour {
				s.Stall = &ports.StallObservation{AlertID: stall.AlertID,
					ObservedAt: *onReceiptClock(&stall.ObservedAt), ExpiresAt: *onReceiptClock(&stall.ExpiresAt)}
			}
		}
		if s.StageSince != nil && s.StageSince.After(observed) {
			s.StageSince = nil
		}
		s.Questions = slices.Clone(s.Questions)
		for j := range s.Questions {
			if at := s.Questions[j].OpenedAt; at != nil && at.After(observed) {
				s.Questions[j].OpenedAt = nil
			}
		}
	}
	return out
}

// saveHeartbeatSQL holds the node write lock and rejects reordered heartbeats.
// The tuple here rejects regressed task samples from a newer heartbeat.
const saveBoardObservationsSQL = `
		WITH samples AS (
			SELECT sample,sample->>'task_id' AS task,sample->>'run_id' AS run,
				(sample->>'generation')::bigint AS generation,
				(sample->>'cursor')::bigint AS cursor,(sample->>'revision')::bigint AS source_revision
			FROM jsonb_array_elements($4::jsonb) AS s(sample)
		), bound AS (
			SELECT t.task_id,s.run,s.generation,s.cursor,s.source_revision,s.sample
			FROM samples s JOIN ato_cluster.tasks t ON t.local_task_id=s.task AND t.node_id=$1
			WHERE s.generation IS NULL AND t.snapshot->'execution'->>'run_id'=s.run
			UNION ALL
			SELECT s.task,s.run,s.generation,s.cursor,s.source_revision,s.sample
			FROM samples s JOIN ato_cluster.workflow_tasks m ON m.task_id=s.task
			JOIN ato_cluster.workflows w ON w.id=m.workflow_id
			WHERE s.generation=coalesce((w.state->'nodes'->m.name->>'generation')::bigint,0)
				AND w.state->'nodes'->m.name->>'run_id'=s.run
				AND coalesce(nullif(w.spec->'capabilities'->$1::text->>'instance_id',''),$2)=$2
				AND CASE WHEN m.name='__final__' THEN w.spec->>'final_node_id'=$1
					ELSE EXISTS (SELECT 1 FROM jsonb_array_elements(w.spec->'nodes') d
						WHERE d->>'id'=m.name AND d->>'node_id'=$1) END
		)
		INSERT INTO ato_cluster.board_observation AS prior
			(task_id,node_id,instance_id,run_id,generation,cursor,source_revision,observed_at,sample)
		SELECT task_id,$1,$2,run,generation,cursor,source_revision,$3,sample FROM bound
		ON CONFLICT(task_id,node_id,instance_id) DO UPDATE SET
			run_id=excluded.run_id,generation=excluded.generation,cursor=excluded.cursor,
			source_revision=excluded.source_revision,observed_at=excluded.observed_at,sample=excluded.sample,
			revision=excluded.revision
		WHERE coalesce(prior.generation,-1)<coalesce(excluded.generation,-1) OR
			(prior.generation IS NOT DISTINCT FROM excluded.generation AND
			 (prior.cursor,prior.source_revision)<=(excluded.cursor,excluded.source_revision))`
