package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) ValidateRetrySource(ctx context.Context, repo ports.Repository, source ports.RetrySource) error {
	return s.read(ctx, func(tx *sql.Tx) error {
		return s.validateRetrySource(ctx, tx, repo, source)
	})
}

func (s *Local) validateRetrySource(ctx context.Context, tx *sql.Tx, repo ports.Repository, source ports.RetrySource) error {
	return s.checkRetryWitness(ctx, tx, repo, source, false)
}
func (s *Local) checkRetryWitness(ctx context.Context, tx *sql.Tx, repo ports.Repository, source ports.RetrySource, enrolled bool) error {
	if !contract.ValidID(string(source.Task), "task") || !contract.ValidID(string(source.Run), "run") ||
		source.Commit != "" && !contract.ValidOID(source.Commit) {
		return record.Error(ports.ErrUsage)
	}
	t, err := s.task(ctx, tx, source.Task)
	if err != nil {
		return err
	}
	b := t.Summary.Task
	if b.Kind != ports.StandaloneTask || b.Repository.Key != repo.Key || b.Repository.Root != repo.Root ||
		!enrolled && (t.Origin.Kind == "cluster" || t.Origin.Kind == "cluster_host_git") {
		return record.Error(ports.ErrBindingChanged)
	}
	var phase ports.RunState
	err = tx.QueryRowContext(ctx, `SELECT phase FROM runs WHERE id=? AND task_id=?`, source.Run, source.Task).Scan(&phase)
	if errors.Is(err, sql.ErrNoRows) || err == nil && phase != ports.RunSettled {
		return record.Error(ports.ErrBindingChanged)
	}
	if err != nil || source.Commit == "" {
		return err
	}
	var witnessed bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN events d
		ON d.id=json_extract(e.detail_json,'$.dispatch_id') AND d.task_id=e.task_id AND d.run_id=e.run_id
		AND d.kind='worker_dispatch_open' AND d.id<e.id
		WHERE e.task_id=? AND e.run_id=? AND e.kind=? AND json_extract(e.detail_json,'$.snapshot.head')=?)`,
		source.Task, source.Run, ports.AttemptAfterEvent, source.Commit).Scan(&witnessed)
	if err != nil || witnessed {
		return err
	}
	side, err := s.readRunDeliveryEvidence(ctx, tx, source.Task, source.Run, false)
	if err != nil {
		return err
	}
	if side.Commit == nil || *side.Commit != source.Commit {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}

func (s *Local) RetryLineage(ctx context.Context, id ports.TaskID) (out ports.RetryLineage, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err := readRows(ctx, tx, func(row scanner) (ports.RetryRelation, error) {
			var doc string
			if err := row.Scan(&doc); err != nil {
				return ports.RetryRelation{}, err
			}
			return record.Decode[ports.RetryRelation](doc)
		}, `SELECT e.detail_json FROM events e JOIN tasks p ON p.id=json_extract(e.detail_json,'$.source.task_id')
			JOIN tasks r ON r.id=json_extract(e.detail_json,'$.replacement_task_id')
			WHERE e.task_id=? AND e.kind IN ('retry_predecessor','retry_replacement') ORDER BY e.id`, id)
		if err != nil {
			return err
		}
		for _, relation := range rows {
			if relation.Replacement == id {
				if out.Predecessor != nil {
					return record.Error(ports.ErrStateCorrupt)
				}
				out.Predecessor = &relation
			} else if relation.Source.Task == id {
				out.Replacements = append(out.Replacements, relation)
			}
		}
		return nil
	})
	return
}
