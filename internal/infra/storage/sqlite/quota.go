package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const quotaPreparedEvent = "quota_resume_prepared"
const quotaGrantEvent = "quota_resume_authorization"

type quotaFailure struct {
	Provider  ports.ProviderKind    `json:"provider"`
	Transport ports.WorkerTransport `json:"runtime"`
	Code      ports.ErrorCode       `json:"code"`
	Category  string                `json:"category"`
	Source    string                `json:"source"`
	Phase     string                `json:"phase"`
	Execution string                `json:"execution"`
	Effects   string                `json:"side_effects"`
	Dispatch  ports.EventID         `json:"dispatch_id"`
	Reset     *time.Time            `json:"quota_reset_at"`
	Binding   ports.SHA256          `json:"quota_binding"`
}

type quotaPreparation struct {
	Run      ports.RunID   `json:"blocked_run_id"`
	Evidence ports.EventID `json:"evidence_event_id"`
	Spec     ports.SHA256  `json:"spec_sha256"`
}

type quotaWait struct {
	status  ports.QuotaStatus
	binding ports.SHA256
	safe    bool
}

func (q *quotaWait) recovery(t taskRow, now time.Time) string {
	if t.Stop {
		return "stopped"
	}
	if t.Summary.State == "blocked" && q.safe && q.status.Authorization == "granted" {
		if now.Before(*q.status.EarliestResume) {
			return "waiting"
		}
		return "due"
	}
	return q.status.Recovery
}

func (s *Local) quotaEvidence(ctx context.Context, tx *sql.Tx, t taskRow, run ports.RunID) (*quotaWait, error) {
	id := t.Summary.Task.ID
	var event ports.EventID
	var at float64
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT id,created_at,detail_json FROM events
		WHERE task_id=? AND run_id=? AND kind='worker_failure_evidence' ORDER BY id DESC LIMIT 1`, id, run).Scan(&event, &at, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f, err := record.Decode[quotaFailure](raw)
	if err != nil || f.Category != "quota" {
		return nil, err
	}
	if f.Execution != "none" {
		f.Execution = "unknown"
	}
	if f.Effects != "none" && f.Effects != "occurred" {
		f.Effects = "unknown"
	}
	q := &quotaWait{status: ports.QuotaStatus{Provider: f.Provider, Run: run, Evidence: event, SourceInstance: s.instance,
		Code: f.Code, Execution: f.Execution, SideEffects: f.Effects, Authorization: "ineligible", Recovery: "manual"}}
	seenAt := record.Time(at)
	if f.Source == "account_rate_limits" && f.Code == ports.ErrProviderQuota && f.Reset != nil &&
		f.Reset.After(seenAt) && !f.Reset.After(seenAt.Add(30*24*time.Hour)) && contract.ValidSHA(f.Binding) {
		q.status.EarliestResume, q.binding = f.Reset, f.Binding
	}
	if q.status.EarliestResume == nil || f.Phase != "pre_execution" || f.Execution != "none" || f.Effects != "none" ||
		t.Summary.Task.Kind != ports.StandaloneTask || t.Summary.Task.Node != nil || t.Origin.Kind == "cluster" ||
		t.Origin.Kind == "cluster_host_git" || !t.Spec.Contract.QuotaRecovery || t.Product != nil ||
		f.Provider != t.Spec.Contract.Agent.Kind || f.Transport != t.Spec.Contract.Agent.Transport {
		return q, nil
	}
	// Every prior worker dispatch must have a durable not-issued receipt.
	// A separately recorded failure is insufficient to establish that fact.
	err = tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM events opened JOIN events resolved ON resolved.task_id=opened.task_id AND resolved.run_id=opened.run_id
			WHERE opened.task_id=? AND opened.run_id=? AND opened.id=? AND opened.kind='worker_dispatch_open'
				AND resolved.kind='worker_dispatch_resolved' AND resolved.id>opened.id AND resolved.id<?
				AND json_extract(resolved.detail_json,'$.dispatch_id')=opened.id
				AND json_extract(resolved.detail_json,'$.state')='not_issued')
		AND NOT EXISTS(SELECT 1 FROM events opened WHERE opened.task_id=? AND opened.kind='worker_dispatch_open'
			AND NOT EXISTS(SELECT 1 FROM events resolved WHERE resolved.task_id=opened.task_id AND resolved.run_id=opened.run_id
				AND resolved.kind='worker_dispatch_resolved' AND resolved.id>opened.id
				AND json_extract(resolved.detail_json,'$.dispatch_id')=opened.id AND json_extract(resolved.detail_json,'$.state')='not_issued'))
		AND NOT EXISTS(SELECT 1 FROM events WHERE task_id=? AND (kind='verification_dispatch_open'
			OR (kind='worker_started' AND json_extract(detail_json,'$.dispatch_id') IS NULL)))
		`,
		id, run, f.Dispatch, event, id, id).Scan(&q.safe)
	if err != nil || !q.safe {
		return q, err
	}
	q.safe, err = quotaInputsUnchanged(ctx, tx, id, run)
	if err != nil || !q.safe {
		return q, err
	}
	q.status.Authorization, err = quotaAuthorization(ctx, tx, id, run, event, t.Spec.Digest)
	return q, err
}

func quotaInputsUnchanged(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID) (unchanged bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM events WHERE task_id=? AND kind='task_input_stored') =
		coalesce((SELECT json_extract(detail_json,'$.revision') FROM events WHERE task_id=? AND run_id=?
			AND kind='task_input_snapshot' ORDER BY id DESC LIMIT 1),-1)`, id, id, run).Scan(&unchanged)
	return
}

func quotaAuthorization(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID, evidence ports.EventID, spec ports.SHA256) (string, error) {
	var granted bool
	err := tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.granted') FROM events
		WHERE task_id=? AND run_id=? AND kind=? AND json_extract(detail_json,'$.evidence_event_id')=?
			AND json_extract(detail_json,'$.spec_sha256')=? ORDER BY id DESC LIMIT 1`, id, run, quotaGrantEvent, evidence, spec).Scan(&granted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "not_granted", nil
	case err != nil:
		return "", err
	case granted:
		return "granted", nil
	default:
		return "revoked", nil
	}
}

func (s *Local) quotaPrepared(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID) (*quotaPreparation, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind=? ORDER BY id DESC LIMIT 1`,
		id, run, quotaPreparedEvent).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p, err := record.Decode[quotaPreparation](raw)
	return &p, err
}

func (s *Local) QuotaStatus(ctx context.Context, id ports.TaskID, expected *ports.RunID, now time.Time) (out *ports.QuotaStatus, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil || t.active == nil || !record.Equal(t.active, expected) {
			return err
		}
		q, err := s.quotaEvidence(ctx, tx, t, *t.active)
		if err != nil {
			return err
		}
		if q != nil {
			q.status.Recovery = q.recovery(t, now)
			out = &q.status
			return nil
		}
		p, err := s.quotaPrepared(ctx, tx, id, *t.active)
		if err != nil || p == nil {
			return err
		}
		q, err = s.quotaEvidence(ctx, tx, t, p.Run)
		if err != nil || q == nil || q.status.Evidence != p.Evidence {
			return err
		}
		q.status.Authorization, err = quotaAuthorization(ctx, tx, id, p.Run, p.Evidence, p.Spec)
		if err != nil {
			return err
		}
		r, err := s.run(ctx, tx, t, *t.active)
		if err != nil {
			return err
		}
		inputsUnchanged, err := quotaInputsUnchanged(ctx, tx, id, p.Run)
		if err != nil {
			return err
		}
		q.status.ResumedRun, q.status.Recovery = t.active, "prepared"
		switch {
		case t.Stop:
			q.status.Recovery = "stopped"
		case q.status.Authorization == "revoked":
			q.status.Recovery = "revoked"
		case r.State == ports.RunLaunching && r.Launch == nil && !inputsUnchanged:
			q.status.Recovery = "input_changed"
		case r.Reason != nil && *r.Reason == ports.ErrInputPending && !inputsUnchanged:
			q.status.Recovery = "binding_changed"
		case r.Reason != nil && (*r.Reason == ports.ErrExecutionUnknown || *r.Reason == ports.ErrInputDeliveryUnknown),
			r.Launch != nil && r.Launch.Receipt.State == ports.EffectUnknown:
			q.status.Recovery = "execution_unknown"
		case r.Launch != nil && r.Launch.Receipt.State == ports.EffectNotIssued:
			q.status.Recovery = "not_issued"
		case r.Launch != nil && !r.Launch.Claimed && r.Launch.Receipt.State == "":
			q.status.Recovery = "reconciling"
		case r.Reason != nil && *r.Reason == ports.ErrProviderBindingChanged:
			q.status.Recovery = "binding_changed"
		case r.State != ports.RunLaunching:
			q.status.Recovery = "resumed"
		}
		out = &q.status
		return nil
	})
	return
}

// SetQuotaGrant applies the local operator's decision to the exact blocked
// run and evidence. Launch reservation is the last revocable boundary.
func (s *Local) SetQuotaGrant(ctx context.Context, id ports.TaskID, run ports.RunID, granted bool) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.active == nil || t.Stop {
			return record.Error(ports.ErrNotResumable)
		}
		prepared := *t.active != run
		if prepared {
			p, err := s.quotaPrepared(ctx, tx, id, *t.active)
			if err != nil {
				return err
			}
			if granted || p == nil || p.Run != run {
				return record.Error(ports.ErrStaleRequest)
			}
			r, err := s.run(ctx, tx, t, *t.active)
			if err != nil {
				return err
			}
			if r.State != ports.RunLaunching || r.Launch != nil {
				return record.Error(ports.ErrBusy)
			}
		} else if t.Summary.State != "blocked" || t.Summary.Blocker == nil || *t.Summary.Blocker != ports.ErrProviderQuota {
			return record.Error(ports.ErrNotResumable)
		}
		q, err := s.quotaEvidence(ctx, tx, t, run)
		if err != nil {
			return err
		}
		if q == nil || !q.safe {
			return record.Error(ports.ErrInvalidEvidence)
		}
		wanted := "revoked"
		if granted {
			wanted = "granted"
		}
		if q.status.Authorization == wanted {
			return nil
		}
		if _, err = s.event(ctx, tx, id, &run, quotaGrantEvent,
			map[string]any{"evidence_event_id": q.status.Evidence, "spec_sha256": t.Spec.Digest, "actor": "@local", "granted": granted}); err != nil || !prepared {
			return err
		}
		return s.cancelQuotaPreparation(ctx, tx, t, "QUOTA_RESUME_REVOKED")
	})
}

// CancelStaleQuotaPreparation settles an unissued quota launch if task inputs
// changed between preparation and launch. A reserved launch is reconciled.
func (s *Local) CancelStaleQuotaPreparation(ctx context.Context, id ports.TaskID, run ports.RunID) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.Stop || t.active == nil || *t.active != run {
			return record.Error(ports.ErrStaleRequest)
		}
		p, err := s.quotaPrepared(ctx, tx, id, run)
		if err != nil || p == nil {
			return err
		}
		r, err := s.run(ctx, tx, t, run)
		if err != nil || r.State != ports.RunLaunching || r.Launch != nil {
			return err
		}
		unchanged, err := quotaInputsUnchanged(ctx, tx, id, p.Run)
		if err != nil || unchanged {
			return err
		}
		return s.cancelQuotaPreparation(ctx, tx, t, ports.ErrInputPending)
	})
}

func (s *Local) cancelQuotaPreparation(ctx context.Context, tx *sql.Tx, t taskRow, reason ports.ErrorCode) error {
	now, id := record.Now(), t.Summary.Task.ID
	if err := affectedRow(tx, ctx, ports.ErrBusy, `UPDATE runs SET phase='settled',outcome='blocked',error_code=?,settled_at=?
		WHERE id=? AND task_id=? AND phase='launching'`, reason, now, *t.active, id); err != nil {
		return err
	}
	if err := affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET status='blocked',reason=?,revision=revision+1,updated_at=?
		WHERE id=? AND active_run_id=? AND stop_requested=0`, reason, now, id, *t.active); err != nil {
		return err
	}
	if _, err := s.event(ctx, tx, id, t.active, "run_settled", map[string]any{"outcome": "blocked"}); err != nil {
		return err
	}
	return s.markBoardPhase(ctx, tx, id)
}

func (s *Local) requireQuotaResume(ctx context.Context, tx *sql.Tx, t taskRow, p ports.RunPreparation) error {
	f := p.Quota
	if p.Kind != ports.RunResume || p.Request != nil || t.active == nil || *t.active != f.Run || t.Stop ||
		t.Summary.State != "blocked" || t.Summary.Blocker == nil || *t.Summary.Blocker != ports.ErrProviderQuota {
		return record.Error(ports.ErrStaleRequest)
	}
	r, err := s.run(ctx, tx, t, f.Run)
	if err != nil {
		return err
	}
	if r.State != ports.RunSettled {
		return record.Error(ports.ErrBusy)
	}
	q, err := s.quotaEvidence(ctx, tx, t, f.Run)
	if err != nil {
		return err
	}
	if q == nil || !q.safe || q.status.Evidence != f.Evidence || q.status.Authorization != "granted" ||
		f.Now.Before(*q.status.EarliestResume) {
		return record.Error(ports.ErrNotResumable)
	}
	return nil
}

func (s *Local) QuotaWorkerBinding(ctx context.Context, id ports.TaskID, run ports.RunID) (binding ports.SHA256, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		p, err := s.quotaPrepared(ctx, tx, id, run)
		if err != nil || p == nil {
			return err
		}
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		// This check runs after the resumed dispatch opens, so the original
		// eligibility query would include this new, as-yet unresolved dispatch.
		q, err := s.quotaEvidence(ctx, tx, t, p.Run)
		if err != nil {
			return err
		}
		if t.Stop || t.active == nil || *t.active != run || p.Spec != t.Spec.Digest ||
			q == nil || q.status.Evidence != p.Evidence || !contract.ValidSHA(q.binding) {
			return record.Error(ports.ErrBindingChanged)
		}
		auth, err := quotaAuthorization(ctx, tx, id, p.Run, p.Evidence, p.Spec)
		if err != nil {
			return err
		}
		unchanged, err := quotaInputsUnchanged(ctx, tx, id, p.Run)
		if err != nil {
			return err
		}
		if !unchanged {
			return record.Error(ports.ErrInputPending)
		}
		if auth != "granted" {
			return record.Error(ports.ErrForbidden)
		}
		binding = q.binding
		return nil
	})
	return
}

// QuotaCandidates discovers persisted waits and prepared launches on restart.
func (s *Local) QuotaCandidates(ctx context.Context) (ids []ports.TaskID, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		ids, err = readRows(ctx, tx, func(row scanner) (ports.TaskID, error) {
			var id ports.TaskID
			return id, row.Scan(&id)
		}, `SELECT t.id FROM tasks t JOIN runs r ON r.task_id=t.id AND r.id=t.active_run_id
			WHERE t.stop_requested=0 AND ((t.status='blocked' AND t.reason=?) OR
				(r.phase IN ('launching','running') AND EXISTS(SELECT 1 FROM events e
					WHERE e.task_id=t.id AND e.run_id=r.id AND e.kind=?))) ORDER BY t.id`, ports.ErrProviderQuota, quotaPreparedEvent)
		return err
	})
	return
}
