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

type workerReceiptEvent struct {
	id      ports.EventID
	task    ports.TaskID
	run     ports.RunID
	kind    string
	at      time.Time
	attempt ports.Attempt
	detail  string
}

// WorkerDiagnosticReceipts reads existing, run-bound evidence. It neither
// contacts a provider nor writes new events. A nil node selects local runs.
func (s *Local) WorkerDiagnosticReceipts(ctx context.Context, node *ports.NodeBinding, repos map[ports.RepoAlias]ports.Repository) (out []ports.WorkerDiagnosticReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err := readRows(ctx, tx, func(row scanner) (workerReceiptEvent, error) {
			var e workerReceiptEvent
			var at float64
			err := row.Scan(&e.id, &e.task, &e.run, &e.kind, &at, &e.detail, &e.attempt)
			e.at = record.Time(at)
			return e, err
		}, `WITH recent AS (SELECT id,task_id,run_id,kind,created_at,detail_json FROM events ORDER BY id DESC LIMIT 2048)
			SELECT e.id,e.task_id,e.run_id,e.kind,e.created_at,e.detail_json,
				coalesce(CASE WHEN json_type(e.detail_json,'$.attempt')='integer' THEN json_extract(e.detail_json,'$.attempt') END,0)
			FROM recent e JOIN tasks t ON t.id=e.task_id AND t.active_run_id=e.run_id
			WHERE e.kind IN (?, 'worker_failure_evidence', 'worker_finished') ORDER BY e.id DESC LIMIT 128`, ports.WorkerEnvironmentEvent)
		if err != nil {
			return err
		}
		seen := map[struct {
			task ports.TaskID
			kind string
		}]bool{}
		for _, e := range rows {
			if e.attempt < 1 || e.at.IsZero() {
				continue
			}
			r, err := s.workerDiagnosticReceipt(ctx, tx, e, node, repos)
			if err != nil {
				return err
			}
			key := struct {
				task ports.TaskID
				kind string
			}{r.Task, r.Kind}
			if r.Kind == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, r)
			if len(out) == ports.WorkerReceiptLimit {
				break
			}
		}
		return nil
	})
	return
}

func (s *Local) workerDiagnosticReceipt(ctx context.Context, tx *sql.Tx, e workerReceiptEvent, node *ports.NodeBinding, repos map[ports.RepoAlias]ports.Repository) (ports.WorkerDiagnosticReceipt, error) {
	var out ports.WorkerDiagnosticReceipt
	t, err := s.task(ctx, tx, e.task)
	if err != nil {
		return out, err
	}
	binding, err := watchdogBinding(ctx, tx, t)
	if err != nil {
		return out, err
	}
	if node == nil && (t.Origin.Kind == "cluster" || t.Origin.Kind == "cluster_host_git") {
		return out, nil
	}
	binding.Node = node
	var repo ports.RepoAlias
	if node != nil {
		// Ambiguous aliases cannot establish the grant for this receipt.
		for alias, r := range repos {
			if binding.Repository.Root == r.Root && binding.Repository.Key == r.Key {
				if repo != "" {
					return out, nil
				}
				repo = alias
			}
		}
		if repo == "" {
			return out, nil
		}
	}
	var sampling string
	err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind=? AND id<?
		ORDER BY id DESC LIMIT 1`, e.task, e.run, ports.RunEnvironmentSamplingEvent, e.id).Scan(&sampling)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	policy, err := record.Decode[ports.RunProcessEvent](sampling)
	if err != nil || policy.Version != 1 || policy.Declared == nil || policy.Scope != contract.RunEnvironmentScope(binding, e.run) {
		return out, nil
	}
	protocol := contract.WorkerProtocol(policy.Declared.Agent, policy.Declared.Transport)
	if protocol == "" {
		return out, nil
	}
	out = ports.WorkerDiagnosticReceipt{Task: e.task, Run: e.run, EventID: e.id, Node: node, Repository: repo,
		Generation: binding.Generation, Provider: policy.Declared.Agent, Protocol: protocol}
	if e.kind == ports.WorkerEnvironmentEvent {
		return runtimeWorkerReceipt(ctx, tx, e, policy.Scope, out)
	}
	return dispatchWorkerReceipt(ctx, tx, e, out)
}

func runtimeWorkerReceipt(ctx context.Context, tx *sql.Tx, e workerReceiptEvent, scope ports.SHA256, r ports.WorkerDiagnosticReceipt) (ports.WorkerDiagnosticReceipt, error) {
	w, err := record.Decode[ports.RunProcessEvent](e.detail)
	if err != nil || w.Version != 1 || w.Scope != scope || w.Witness == nil || !contract.ValidSHA(w.Fingerprint) {
		return r, nil
	}
	switch w.Witness.Source {
	case "codex_thread_start":
		if r.Provider != ports.ProviderCodex || r.Protocol != "app_server" {
			return r, nil
		}
	case "dsh_session_under_wrapper":
		if r.Provider != ports.ProviderDSH || r.Protocol != "headless_ndjson" {
			return r, nil
		}
	default:
		return r, nil
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind=? AND id<?
		ORDER BY id DESC LIMIT 1`, e.task, e.run, ports.RunChildStartedEvent, e.id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	start, err := record.Decode[ports.RunProcessEvent](raw)
	if err != nil || start.Version != 1 || start.Scope != scope || start.Attempt != w.Attempt ||
		start.Fingerprint != w.Fingerprint || start.Launch == nil || start.Launch.Sandbox != w.Witness.Sandbox {
		return r, nil
	}
	r.Kind = "worker"
	r.Fact = contract.WorkerFact(ports.WorkerPassed, ports.WorkerRuntimeSource, e.at, "none")
	r.MeasuredVersion = contract.WorkerVersion(w.Witness.AgentVersion)
	return r, nil
}

type workerDispatchReceipt struct {
	Provider     ports.ProviderKind    `json:"provider"`
	Transport    ports.WorkerTransport `json:"runtime"`
	Dispatch     ports.EventID         `json:"dispatch_id"`
	Source       string                `json:"source"`
	Category     string                `json:"category"`
	Code         ports.ErrorCode       `json:"code"`
	Cause        ports.FailureCause    `json:"failure_cause"`
	Reset        *time.Time            `json:"quota_reset_at"`
	QuotaBinding ports.SHA256          `json:"quota_binding"`
	Reported     bool                  `json:"reported"`
}

func dispatchWorkerReceipt(ctx context.Context, tx *sql.Tx, e workerReceiptEvent, r ports.WorkerDiagnosticReceipt) (ports.WorkerDiagnosticReceipt, error) {
	f, err := record.Decode[workerDispatchReceipt](e.detail)
	if err != nil || f.Dispatch < 1 || f.Dispatch >= e.id {
		return r, nil
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=?1 AND run_id=?2 AND id=?3 AND kind='worker_dispatch_open'
		AND NOT EXISTS(SELECT 1 FROM events later WHERE later.task_id=?1 AND later.run_id=?2
			AND later.kind='worker_dispatch_open' AND later.id>?3)`,
		e.task, e.run, f.Dispatch).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	d, err := record.Decode[struct {
		Attempt ports.Attempt        `json:"attempt"`
		Worker  ports.AgentSelection `json:"worker"`
	}](raw)
	if err != nil || d.Attempt != e.attempt || d.Worker.Kind != r.Provider || contract.WorkerProtocol(d.Worker.Kind, d.Worker.Transport) != r.Protocol {
		return r, nil
	}
	if e.kind == "worker_finished" {
		if !f.Reported || r.Protocol != "batch" {
			return r, nil
		}
		var applied bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='worker_dispatch_resolved'
			AND id>? AND id<? AND json_extract(detail_json,'$.dispatch_id')=? AND json_extract(detail_json,'$.state')='applied')`,
			e.task, e.run, f.Dispatch, e.id, f.Dispatch).Scan(&applied)
		if applied && err == nil {
			r.Kind = "worker"
			r.Fact = contract.WorkerFact(ports.WorkerPassed, ports.WorkerRuntimeSource, e.at, "none")
		}
		return r, err
	}
	if f.Provider != r.Provider || f.Transport != d.Worker.Transport {
		return r, nil
	}
	next := ""
	switch {
	case f.Category == "auth" && f.Code == "AUTH_BLOCKED" && (f.Source == "stderr" || f.Source == "terminal_error" || f.Source == "stdout_diagnostic"):
		r.Kind, next = "cli_login", "verify_cli_login"
	case r.Provider == ports.ProviderCodex && r.Protocol == "app_server" && f.Source == "turn_event" && f.Category == "auth" &&
		(f.Code == "unauthorized" || f.Code == "httpConnectionFailed_401"):
		r.Kind, next = "cli_login", "verify_cli_login"
	case f.Cause == ports.FailureModelNotFound:
		r.Kind, next = "model", "verify_model"
	case f.Category == "quota" && (f.Source == "account_rate_limits" && f.Code == ports.ErrProviderQuota ||
		f.Source == "turn_event" && (f.Code == "sessionBudgetExceeded" || f.Code == "usageLimitExceeded") ||
		r.Provider == ports.ProviderCursor && f.Source == "stderr" && f.Code == "QUOTA_EXHAUSTED"):
		r.Kind, next = "quota", "check_quota"
	}
	if next != "" {
		r.Fact = contract.WorkerFact(ports.WorkerFailedState, ports.WorkerFailureSource, e.at, next)
		if r.Kind == "quota" && f.Source == "account_rate_limits" && contract.ValidSHA(f.QuotaBinding) && f.Reset != nil && f.Reset.After(e.at) && f.Reset.Before(*r.Fact.ExpiresAt) {
			reset := f.Reset.UTC()
			r.Fact.ExpiresAt = &reset
		}
	}
	return r, nil
}
