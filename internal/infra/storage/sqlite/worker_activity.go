package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) saveWorkerActivity(ctx context.Context, tx *sql.Tx, b ports.RunBinding, detail ports.JSONDocument) error {
	fact := ports.DecodeWorkerProtocolActivity(detail)
	if fact == nil || fact.Attempt != b.Attempt {
		return record.Error(ports.ErrInvalidEvidence)
	}
	var boundary ports.EventID
	var kind, dispatch string
	err := tx.QueryRowContext(ctx, `SELECT id,kind,detail_json FROM events WHERE task_id=? AND run_id=?
		AND kind IN ('worker_dispatch_open','worker_dispatch_resolved') ORDER BY id DESC LIMIT 1`,
		b.Task.ID, b.RunID).Scan(&boundary, &kind, &dispatch)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if kind != "worker_dispatch_open" || boundary != fact.Dispatch {
		return record.Error(ports.ErrBindingChanged)
	}
	opened, err := record.Decode[struct {
		Attempt ports.Attempt        `json:"attempt"`
		Worker  ports.AgentSelection `json:"worker"`
	}](dispatch)
	if err != nil || opened.Attempt != fact.Attempt || opened.Worker.Kind != ports.ProviderCodex ||
		opened.Worker.Transport != fact.Transport {
		return record.Error(ports.ErrBindingChanged)
	}
	canonical, err := record.JSON(fact)
	if err != nil {
		return err
	}
	var prior string
	err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND id>?
		AND kind=? AND json_extract(detail_json,'$.dispatch_id')=? AND json_extract(detail_json,'$.sequence')=? LIMIT 1`,
		b.Task.ID, b.RunID, fact.Dispatch, ports.WorkerProtocolActivityEvent, fact.Dispatch, fact.Sequence).Scan(&prior)
	switch {
	case err == nil && prior == canonical:
		return nil
	case err == nil:
		return record.Error(ports.ErrInvalidEvidence)
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	_, err = s.event(ctx, tx, b.Task.ID, &b.RunID, ports.WorkerProtocolActivityEvent, fact)
	return err
}
