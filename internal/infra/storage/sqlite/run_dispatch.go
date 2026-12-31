package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) OpenDispatch(ctx context.Context, i ports.DispatchIntent) (out ports.DispatchIntent, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, _, e := s.owned(ctx, tx, i.Run, false)
		if e != nil {
			return e
		}
		if i.SpecSHA != t.Spec.Digest || i.PromptSHA == "" || i.CriteriaSHA == "" || i.ContractViewSHA == "" || i.Run.Attempt < 1 {
			return record.Error(ports.ErrInvalidEvidence)
		}
		pending, e := dispatchPending(ctx, tx, i.Run.Task.ID)
		if e != nil {
			return e
		}
		if pending {
			return record.Error(ports.ErrExecutionUnknown)
		}
		rows, e := inputs(ctx, tx, i.Run.Task.ID)
		if e != nil {
			return e
		}
		saved, e := s.snapshot(ctx, tx, i.Run, rows, false)
		if e != nil {
			return e
		}
		if saved.Revision != i.Inputs.Revision || saved.Digest != i.Inputs.Digest {
			return record.Error(ports.ErrBindingChanged)
		}
		var prior bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='worker_dispatch_open'
			AND json_extract(detail_json,'$.attempt')=?)`, i.Run.Task.ID, i.Run.RunID, i.Run.Attempt).Scan(&prior); e != nil {
			return e
		}
		if prior {
			return record.Error(ports.ErrRequestConflict)
		}
		ref, e := s.event(ctx, tx, i.Run.Task.ID, &i.Run.RunID, "worker_dispatch_open", map[string]any{
			"attempt": i.Run.Attempt, "worker": i.Worker, "spec_sha256": i.SpecSHA, "criteria_sha256": i.CriteriaSHA, "contract_view_sha256": i.ContractViewSHA,
			"prompt_sha256": i.PromptSHA, "revision": saved.Revision, "input_sha256": saved.Digest, "handoff": i.Handoff, "assembly": i.Assembly})
		out = i
		out.Ref = ref
		return e
	})
	if err != nil {
		return ports.DispatchIntent{}, err
	}
	return
}

func (s *Local) ResolveDispatch(ctx context.Context, i ports.DispatchIntent, state ports.EffectState, reason *ports.ErrorCode) error {
	if i.Ref.ID < 1 || (state != ports.EffectApplied && state != ports.EffectNotIssued && state != ports.EffectRejected && state != ports.EffectUnknown) {
		return record.Error(ports.ErrUsage)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, _, e := s.owned(ctx, tx, i.Run, true); e != nil {
			return e
		}
		var id ports.EventID
		var kind, detail string
		e := tx.QueryRowContext(ctx, `SELECT id,kind,detail_json FROM events WHERE task_id=? AND run_id=?
			AND kind IN ('worker_dispatch_open','worker_dispatch_resolved') ORDER BY id DESC LIMIT 1`, i.Run.Task.ID, i.Run.RunID).Scan(&id, &kind, &detail)
		if e != nil {
			return e
		}
		if kind != "worker_dispatch_open" || id != i.Ref.ID {
			return record.Error(ports.ErrBindingChanged)
		}
		b, e := record.Decode[struct {
			Attempt  ports.Attempt  `json:"attempt"`
			Prompt   ports.SHA256   `json:"prompt_sha256"`
			Revision ports.Revision `json:"revision"`
		}](detail)
		if e != nil {
			return e
		}
		if b.Attempt != i.Run.Attempt || b.Prompt != i.PromptSHA {
			return record.Error(ports.ErrBindingChanged)
		}
		if state == ports.EffectUnknown {
			return nil
		}
		_, e = s.event(ctx, tx, i.Run.Task.ID, &i.Run.RunID, "worker_dispatch_resolved", map[string]any{"dispatch_id": i.Ref.ID, "attempt": b.Attempt, "state": state, "reason": reason})
		if e != nil || state != ports.EffectApplied || b.Revision <= 0 {
			return e
		}
		_, e = s.event(ctx, tx, i.Run.Task.ID, &i.Run.RunID, "worker_input_provided", map[string]any{
			"version": 1, "revision": b.Revision, "attempt": b.Attempt, "generation": i.Run.Task.Generation, "dispatch_id": i.Ref.ID,
		})
		return e
	})
}
