package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

var _ ports.LocalRunTx = (*Local)(nil)

func taskBindingMatches(current, provided ports.TaskBinding) bool {
	return current.ID == provided.ID && (provided.Repository.Key == "" || provided.Repository.Key == current.Repository.Key) &&
		(provided.Repository.Root == "" || provided.Repository.Root == current.Repository.Root)
}

func admission(ctx context.Context, tx *sql.Tx) error {
	draining, err := drainState(ctx, tx)
	if err == nil && draining {
		return record.Error(ports.ErrRuntimeDraining)
	}
	return err
}

func (s *Local) CreateTask(ctx context.Context, creation ports.TaskCreation) (ports.TaskRecord, error) {
	return s.createTask(ctx, creation, nil)
}

func (s *Local) createTask(ctx context.Context, creation ports.TaskCreation, manifest *ports.IntegrationManifest) (out ports.TaskRecord, err error) {
	t := creation.Task
	b := t.Summary.Task
	if !taskIDPattern.MatchString(string(b.ID)) || t.Spec.Digest == "" || t.Spec.Base == "" ||
		!json.Valid(t.Spec.Document) || b.Repository.Root == "" || b.Repository.Key == "" {
		return out, record.Error(ports.ErrUsage)
	}
	l, e := lock(ctx, s.path+".maintenance.lock", false, true)
	if e != nil {
		return out, e
	}
	defer l.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		if e := admission(ctx, tx); e != nil {
			return e
		}
		if source := creation.RetryFrom; source != nil {
			c := creation.Submitter
			if c.Authority != ports.LocalAuthority || c.Origin != ports.OriginCLI || c.Principal != "@local" {
				return record.Error(ports.ErrForbidden)
			}
			if b.Kind != ports.StandaloneTask || manifest != nil || creation.Followup != nil || creation.Run == nil ||
				source.Task == b.ID || source.Commit != "" && source.Commit != t.Spec.Base {
				return record.Error(ports.ErrBindingChanged)
			}
			if err := s.validateRetrySource(ctx, tx, b.Repository, *source); err != nil {
				return err
			}
		}
		branch := "ato/" + string(b.ID)
		var path *string
		if t.Worktree != nil {
			branch = branchName(t.Worktree.Ref)
			path = &t.Worktree.Path
		}
		kind := t.Origin.Kind
		if kind == "" {
			kind = "cli"
		}
		cfg := t.Reviewer
		if cfg == nil {
			cfg = t.Spec.Reviewer
		}
		var reviewer any
		if cfg != nil {
			if !json.Valid(cfg.Document) {
				return record.Error(ports.ErrInvalidJSON)
			}
			reviewer = record.Value(cfg.Document)
		}
		sources := t.LegacyReviewerSourcesRaw
		if len(sources) > 0 {
			if _, e := record.Decode[record.Object](string(sources)); e != nil {
				return record.Error(ports.ErrInvalidJSON)
			}
		} else if t.LegacyReviewerSources != nil {
			doc, e := record.JSON(t.LegacyReviewerSources)
			if e != nil {
				return e
			}
			sources = record.Document(doc)
		}
		now := record.Now()
		e := affectedRow(tx, ctx, ports.ErrTaskIDCollision, `INSERT INTO tasks(id,repo_root,repo_key,base_commit,branch,worktree_path,spec_json,spec_sha256,
			origin_kind,origin_session_id,status,reviewer_json,created_at,updated_at,spec_timeout_source,reviewer_sources_json)
			VALUES(?,?,?,?,?,?,?,?,?,?,'queued',?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
			b.ID, b.Repository.Root, b.Repository.Key, t.Spec.Base, branch, path, string(t.Spec.Document), t.Spec.Digest, kind, t.Origin.SessionID,
			reviewer, now, now, t.LegacySpecTimeoutSource, record.Value(sources))
		if e != nil {
			return e
		}
		if manifest != nil {
			if e = s.appendChildManifest(ctx, tx, t, *manifest); e != nil {
				return e
			}
		}
		if creation.Followup != nil {
			if manifest != nil || creation.Run != nil {
				return record.Error(ports.ErrBindingChanged)
			}
			if e = s.recordFollowup(ctx, tx, t, *creation.Followup); e != nil {
				return e
			}
		}
		var initial []ports.InputRecord
		for index, material := range creation.InitialMaterials {
			key := ports.RequestKey("initial-" + string(b.ID) + "-" + strconv.Itoa(index+1))
			input, _, err := record.AppendInput(s.codec, initial, b.ID, creation.Submitter.Principal, creation.Submitter.Origin,
				ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: material}, func() error { return nil })
			if err != nil {
				return err
			}
			if err := s.saveInput(ctx, tx, b.ID, input); err != nil {
				return err
			}
			initial = append(initial, input)
		}
		if creation.Run != nil {
			p := *creation.Run
			if p.Task.ID != b.ID || p.Kind != ports.RunInitial {
				return record.Error(ports.ErrBindingChanged)
			}
			if p.ExpectedRowRevision == 0 {
				p.ExpectedRowRevision = 1
			}
			if _, e = s.prepareRun(ctx, tx, p); e != nil {
				return e
			}
		}
		if source := creation.RetryFrom; source != nil {
			// Only a freshly inserted task can gain an incoming edge. Both
			// directions are written together and are indexed by task ID.
			link := ports.RetryRelation{Source: *source, Replacement: b.ID}
			if _, e = s.event(ctx, tx, b.ID, nil, "retry_predecessor", link); e != nil {
				return e
			}
			if _, e = s.event(ctx, tx, source.Task, nil, "retry_replacement", link); e != nil {
				return e
			}
		}
		if e := s.markBoardPhase(ctx, tx, b.ID); e != nil {
			return e
		}
		r, e := s.task(ctx, tx, b.ID)
		out = r.TaskRecord
		if manifest != nil {
			out.Summary.Task = b
		}
		return e
	})
	if err != nil {
		return ports.TaskRecord{}, err
	}
	return
}

const nativePending = `SELECT EXISTS(SELECT 1 FROM events offer WHERE offer.task_id=? AND offer.kind='native_input_offered'
	AND NOT EXISTS(SELECT 1 FROM events result WHERE result.task_id=offer.task_id AND result.run_id=offer.run_id AND result.id>offer.id
	AND result.kind IN ('native_input_ack','native_input_rejected','native_input_reconciled')
	AND json_extract(result.detail_json,'$.input_id')=json_extract(offer.detail_json,'$.input_id')
	AND json_extract(result.detail_json,'$.turn_id')=json_extract(offer.detail_json,'$.turn_id')
	AND json_extract(result.detail_json,'$.thread_id')=json_extract(offer.detail_json,'$.thread_id')
	AND json_extract(result.detail_json,'$.authority.epoch') IS json_extract(offer.detail_json,'$.authority.epoch')))`

func dispatchPending(ctx context.Context, tx *sql.Tx, id ports.TaskID) (bool, error) {
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT CASE WHEN kind IN ('worker_dispatch_open','verification_dispatch_open') THEN 1
		WHEN kind='worker_failure_evidence' THEN COALESCE(json_extract(detail_json,'$.execution')='unknown',1)
		ELSE 0 END FROM events WHERE task_id=? AND kind IN ('worker_dispatch_open','worker_dispatch_resolved','worker_failure_evidence',
		'verification_dispatch_open','verification_dispatch_resolved') ORDER BY id DESC LIMIT 1),
		EXISTS(SELECT 1 FROM events e WHERE e.task_id=? AND e.kind='worker_started' AND NOT EXISTS (SELECT 1 FROM events f
		WHERE f.task_id=e.task_id AND f.run_id=e.run_id AND f.kind='worker_finished' AND f.id>e.id)))`, id, id).Scan(&pending)
	return pending, err
}

func reviewBlocker(ctx context.Context, tx *sql.Tx, id ports.TaskID) (ports.ErrorCode, error) {
	var pending, unknown bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND
		(bridge_closed=0 OR (dispatch_json IS NOT NULL AND receipt_json IS NULL) OR json_extract(receipt_json,'$.delivery')='unknown')),
		EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND ((dispatch_json IS NOT NULL AND receipt_json IS NULL)
		OR json_extract(receipt_json,'$.delivery')='unknown'))`, id, id).Scan(&pending, &unknown)
	if err != nil {
		return "", err
	}
	if unknown {
		return ports.ErrACPXDeliveryUnknown, nil
	}
	if pending {
		return ports.ErrCleanupBlocked, nil
	}
	return "", nil
}

func executionPending(ctx context.Context, tx *sql.Tx, id ports.TaskID) (bool, error) {
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN tasks t ON t.id=e.task_id AND t.active_run_id=e.run_id
		WHERE t.id=? AND e.kind='run_launch_reserved' AND NOT EXISTS (SELECT 1 FROM events f
		WHERE f.task_id=e.task_id AND f.run_id=e.run_id AND f.id>e.id AND (f.kind IN ('runtime_run_owner','run_launch_reconciled')
			OR f.kind='run_launch_settled' AND json_extract(f.detail_json,'$.State')='not_issued')))`, id).Scan(&pending)
	if err != nil || pending {
		return pending, err
	}
	return dispatchPending(ctx, tx, id)
}

func blockers(ctx context.Context, tx *sql.Tx, id ports.TaskID) (ports.ErrorCode, error) {
	if code, err := reviewBlocker(ctx, tx, id); err != nil || code != "" {
		return code, err
	}
	pending, err := executionPending(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if pending {
		return ports.ErrExecutionUnknown, nil
	}
	err = tx.QueryRowContext(ctx, nativePending, id).Scan(&pending)
	if pending {
		return ports.ErrInputDeliveryUnknown, err
	}
	return "", err
}

func (s *Local) idle(ctx context.Context, tx *sql.Tx, t taskRow) error {
	return s.idleWithRemoval(ctx, tx, t, false)
}

const pendingWorktreeRemoval = `EXISTS(SELECT 1 FROM events e WHERE e.task_id=? AND e.kind='worktree_removal_intent'
		AND NOT EXISTS (SELECT 1 FROM events f WHERE f.task_id=e.task_id AND f.kind='worktree_removed' AND f.id>e.id))`

func (s *Local) idleWithRemoval(ctx context.Context, tx *sql.Tx, t taskRow, removal bool) error {
	switch t.WorktreeState {
	case "archiving", "archived", "restoring":
		return record.Error(ports.ErrCleanupBlocked)
	}
	if !removal {
		var pending bool
		err := tx.QueryRowContext(ctx, "SELECT "+pendingWorktreeRemoval, t.Summary.Task.ID).Scan(&pending)
		if err != nil {
			return err
		}
		if pending {
			return record.Error(ports.ErrCleanupBlocked)
		}
	}
	if t.active != nil {
		r, err := s.run(ctx, tx, t, *t.active)
		if err != nil {
			return err
		}
		if r.State != ports.RunSettled || r.Child != nil {
			return record.Error(ports.ErrBusy)
		}
	}
	code, err := blockers(ctx, tx, t.Summary.Task.ID)
	if err == nil && code != "" {
		return record.Error(code)
	}
	return err
}

func (s *Local) PrepareRun(ctx context.Context, p ports.RunPreparation) (out ports.RunRecord, err error) {
	err = s.withRunPreparation(ctx, p.Task.ID, func(tx *sql.Tx) error {
		out, err = s.prepareRun(ctx, tx, p)
		return err
	})
	if err != nil {
		return ports.RunRecord{}, err
	}
	return
}

func (s *Local) withRunPreparation(ctx context.Context, id ports.TaskID, action func(*sql.Tx) error) error {
	maintenance, e := lock(ctx, s.path+".maintenance.lock", false, true)
	if e != nil {
		return e
	}
	defer maintenance.Release()
	w, e := s.worktreeLock(ctx, id)
	if e != nil {
		return e
	}
	defer w.Release()
	return s.write(ctx, action)
}

func (s *Local) prepareRun(ctx context.Context, tx *sql.Tx, p ports.RunPreparation) (ports.RunRecord, error) {
	return s.prepareRunWithHandoff(ctx, tx, p, false)
}

func (s *Local) prepareRunWithHandoff(ctx context.Context, tx *sql.Tx, p ports.RunPreparation, continuingHandoff bool) (ports.RunRecord, error) {
	var out ports.RunRecord
	if p.RunID == "" || p.ExpectedRowRevision < 1 {
		return out, record.Error(ports.ErrUsage)
	}
	t, err := s.task(ctx, tx, p.Task.ID)
	if err != nil {
		return out, err
	}
	if !taskBindingMatches(t.Summary.Task, p.Task) || (p.Frozen.Digest != "" && t.Spec.Digest != p.Frozen.Digest) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	request, err := requestBinding(p.Task.ID, p.Request)
	if err != nil {
		return out, err
	}
	if request != nil {
		if (p.Kind == ports.RunInitial) != (request.Operation == ports.OpSubmit) {
			return out, record.Error(ports.ErrBindingChanged)
		}
		old, e := preparedRequest(ctx, tx, p.Task.ID, request)
		if e == nil {
			if continuingHandoff || old != p.RunID {
				return out, record.Error(ports.ErrRequestConflict)
			}
			existing, err := s.run(ctx, tx, t, old)
			if err == nil && (existing.Kind != p.Kind || existing.Preparation != nil &&
				(existing.Preparation.ChecksOnly != p.ChecksOnly || existing.Preparation.VerificationOnly != p.VerificationOnly)) {
				err = record.Error(ports.ErrRequestConflict)
			}
			return existing, err
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return out, e
		}
	}
	if p.Quota != nil {
		if err := s.requireQuotaResume(ctx, tx, t, p); err != nil {
			return out, err
		}
	}
	if t.active != nil && *t.active == p.RunID {
		existing, e := s.run(ctx, tx, t, p.RunID)
		if e != nil {
			return out, e
		}
		if existing.Kind != p.Kind || request != nil {
			return out, record.Error(ports.ErrRequestConflict)
		}
		return existing, nil
	}
	bindRequest := func() error {
		if request == nil {
			return nil
		}
		_, e := s.event(ctx, tx, p.Task.ID, &p.RunID, "run_request_prepared", request)
		return e
	}
	if t.Revision != p.ExpectedRowRevision {
		return out, record.Error(ports.ErrBusy)
	}
	if t.Summary.ForegroundClosure != nil {
		return out, record.Error(ports.ErrNotResumable)
	}
	if !continuingHandoff && !(p.ForceHostCheckResume && p.Kind == ports.RunResume && p.Task.Kind == ports.StandaloneTask && p.Task.Node == nil) &&
		t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrHostCheckHandoffPending {
		return out, record.Error(ports.ErrHostCheckHandoffPending)
	}
	if err = admission(ctx, tx); err != nil {
		return out, err
	}
	if err = s.idle(ctx, tx, t); err != nil {
		return out, err
	}
	if p.Kind != ports.RunInitial || t.active == nil {
		if err := s.requireFollowupReady(ctx, tx, t, p.RunID, p.FollowupVersion); err != nil {
			return out, err
		}
	}
	switch p.Kind {
	case ports.RunInitial:
		if t.active != nil || t.Summary.State != "queued" || t.Stop {
			return out, record.Error(ports.ErrNotResumable)
		}
	case ports.RunResume:
		if !t.present || t.HostGit != nil && t.HostGit.State == ports.EffectApplied ||
			(t.Summary.State != "stopped" && t.Summary.State != "blocked" && t.Summary.State != "waiting_input") {
			return out, record.Error(ports.ErrNotResumable)
		}
	case ports.RunRecheck:
		if !t.present {
			return out, record.Error(ports.ErrNotResumable)
		}
		if hostGitEnabled(t.Spec.Document) && (t.HostGit == nil || t.HostGit.State != ports.EffectApplied) {
			d, err := pendingVerificationEnvironment(ctx, tx, t)
			if err != nil {
				return out, err
			}
			if d == nil || (p.ChecksOnly && t.Reviewer != nil) {
				return out, record.Error(ports.ErrNotResumable)
			}
		}
	case ports.RunHostGit:
		h, e := receiptFromProduct(t.Product)
		if e != nil {
			return out, e
		}
		if !t.present || (h.State != "pending" && h.State != "blocked") {
			return out, record.Error(ports.ErrNotResumable)
		}
		if s.inspector == nil {
			return out, record.Error(ports.ErrUnsupportedCapability)
		}
		identity, e := s.inspector.Identify(ctx, os.Getpid())
		if e != nil {
			return out, e
		}
		if identity.Birth == "" || identity.PID != os.Getpid() {
			return out, record.Error(ports.ErrInvalidEvidence)
		}
		now := record.Now()
		if e = affectedRow(tx, ctx, ports.ErrRequestConflict, `INSERT INTO runs(id,task_id,kind,phase,pid,pid_identity,outcome,error_code,created_at,settled_at)
			VALUES(?,?,?,'settled',?,?,'blocked',?,?,?) ON CONFLICT(id) DO NOTHING`, p.RunID, p.Task.ID, p.Kind, identity.PID, identity.Birth, ports.ErrHostFinalizationPending, now, now); e != nil {
			return out, e
		}
		h.Run, h.State, h.Reason = p.RunID, "pending", nil
		product, e := productWithReceipt(*t.Product, h)
		if e != nil {
			return out, e
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET active_run_id=?,stage_json=NULL,stop_requested=0,status='blocked',reason=?,product_json=?,
			revision=revision+1,updated_at=? WHERE id=? AND revision=?`, p.RunID, ports.ErrHostFinalizationPending, string(product.Document), now, p.Task.ID, t.Revision); e != nil {
			return out, e
		}
		if _, e = s.event(ctx, tx, p.Task.ID, &p.RunID, "host_git_finalization", h); e != nil {
			return out, e
		}
		if e = bindRequest(); e != nil {
			return out, e
		}
		t.active, t.stage, t.Stop = &p.RunID, nil, false
		if e = s.markBoardPhase(ctx, tx, p.Task.ID); e != nil {
			return out, e
		}
		return s.run(ctx, tx, t, p.RunID)
	default:
		return out, record.Error(ports.ErrUsage)
	}
	now := record.Now()
	timeout, source := t.Spec.Contract.LegacyTimeoutSeconds, knownTimeoutSource(t.LegacySpecTimeoutSource)
	if p.LegacyTimeoutOverride != nil {
		if p.Kind != ports.RunResume || *p.LegacyTimeoutOverride < 0 {
			return out, record.Error(ports.ErrUsage)
		}
		override := "resume_override"
		timeout, source = p.LegacyTimeoutOverride, &override
	}
	if err = affectedRow(tx, ctx, ports.ErrRequestConflict, `INSERT INTO runs(id,task_id,kind,phase,created_at,timeout_seconds,timeout_source)
		VALUES(?,?,?,'launching',?,?,?) ON CONFLICT(id) DO NOTHING`, p.RunID, p.Task.ID, p.Kind, now, timeout, source); err != nil {
		return out, err
	}
	if err = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET active_run_id=?,stage_json=NULL,stop_requested=0,status='queued',reason=NULL,
		revision=revision+1,updated_at=? WHERE id=? AND revision=?`, p.RunID, now, p.Task.ID, t.Revision); err != nil {
		return out, err
	}
	facts := runLifecycleFacts(ctx, p)
	if t.active != nil && t.Summary.State == "blocked" && t.Summary.Blocker != nil && *t.Summary.Blocker == "REVIEW_CHANGES_REQUESTED" {
		var state string
		var answer sql.NullString
		e := tx.QueryRowContext(ctx, `SELECT q.state, q.answer FROM events e
			JOIN questions q ON q.id=json_extract(e.detail_json,'$.request_id') AND q.task_id=e.task_id
			WHERE e.task_id=? AND e.run_id=? AND e.kind='question_opened' AND q.kind=?
			ORDER BY e.id DESC LIMIT 1`, p.Task.ID, *t.active, ports.ReviewBudgetQuestion).Scan(&state, &answer)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return out, e
		}
		if e == nil {
			if p.Kind == ports.RunResume && state == "open" {
				return out, record.Error(ports.ErrNotResumable)
			}
			if p.Kind == ports.RunResume && state == "answered" && answer.Valid {
				if t.Product == nil || t.Product.Run.RunID != *t.active {
					return out, record.Error(ports.ErrInvalidEvidence)
				}
				n, err := task.ReviewBudget(answer.String)
				if err != nil {
					return out, err
				}
				facts["review_budget"] = n
			}
			if _, err = tx.ExecContext(ctx, "UPDATE questions SET state='superseded' WHERE task_id=? AND kind=? AND state='open'", p.Task.ID, ports.ReviewBudgetQuestion); err != nil {
				return out, err
			}
		}
	}
	if _, err = s.event(ctx, tx, p.Task.ID, &p.RunID, "run_prepared", facts); err != nil {
		return out, err
	}
	if f := p.Quota; f != nil {
		if _, err = s.event(ctx, tx, p.Task.ID, &p.RunID, quotaPreparedEvent, quotaPreparation{Run: f.Run, Evidence: f.Evidence, Spec: t.Spec.Digest}); err != nil {
			return out, err
		}
	}
	if err = bindRequest(); err != nil {
		return out, err
	}
	t.active, t.stage, t.Stop = &p.RunID, nil, false
	if e := s.markBoardPhase(ctx, tx, p.Task.ID); e != nil {
		return out, e
	}
	return s.run(ctx, tx, t, p.RunID)
}

func (s *Local) transitionRun(ctx context.Context, c ports.RunClaim, claim bool) (out ports.RunRecord, err error) {
	if c.Identity.PID < 1 || c.Identity.Birth == "" {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, c.TaskID)
		if e != nil {
			return e
		}
		if t.Stop || t.active == nil || *t.active != c.RunID {
			return record.Error(ports.ErrStopped)
		}
		r, e := s.run(ctx, tx, t, c.RunID)
		if e != nil {
			return e
		}
		if r.Launch != nil && (r.Launch.Intent.Token != c.LaunchToken || r.Launch.Receipt.State != "" ||
			(claim && r.State != ports.RunRunning)) || r.Launch == nil && c.LaunchToken != "" {
			return record.Error(ports.ErrBindingChanged)
		}
		if r.State == ports.RunRunning && (r.Executor == nil || *r.Executor != c.Identity) {
			return record.Error(ports.ErrBindingChanged)
		}
		if r.State != ports.RunRunning && r.State != ports.RunLaunching {
			return record.Error(ports.ErrStopped)
		}
		if claim {
			var exists bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='runtime_run_owner')`, c.TaskID, c.RunID).Scan(&exists); e != nil {
				return e
			}
			if exists {
				return record.Error(ports.ErrBusy)
			}
			if _, e = s.event(ctx, tx, c.TaskID, &c.RunID, "runtime_run_owner", map[string]any{"pid": c.Identity.PID, "startup_identity": c.Identity.Birth,
				"version": c.RuntimeVersion, "execution_policy": ports.ObserverOnly, "schema_version": ports.LocalSchemaVersion, "handover_protocol": ports.RuntimeHandoverVersion, "role": "executor", "reported_at": record.Now()}); e != nil {
				return e
			}
			if c.EnvironmentScope != "" {
				declared := contract.DeclaredRunEnvironment(t.Spec.Contract)
				if _, e = s.event(ctx, tx, c.TaskID, &c.RunID, ports.RunEnvironmentSamplingEvent,
					ports.RunProcessEvent{Version: 1, Scope: c.EnvironmentScope, Declared: &declared}); e != nil {
					return e
				}
			}
		}
		if r.State == ports.RunLaunching {
			if e = affectedRow(tx, ctx, ports.ErrBusy, "UPDATE runs SET phase='running',pid=?,pid_identity=? WHERE id=? AND phase='launching'", c.Identity.PID, c.Identity.Birth, c.RunID); e != nil {
				return e
			}
			if e = affectedRow(tx, ctx, ports.ErrStopped, `UPDATE tasks SET status='running',reason=NULL,revision=revision+1,updated_at=?
				WHERE id=? AND active_run_id=? AND stop_requested=0`, record.Now(), c.TaskID, c.RunID); e != nil {
				return e
			}
			if e := s.markBoardPhase(ctx, tx, c.TaskID); e != nil {
				return e
			}
		}
		out, e = s.run(ctx, tx, t, c.RunID)
		return e
	})
	return
}

func (s *Local) MarkRunStarted(ctx context.Context, c ports.RunClaim) error {
	_, err := s.transitionRun(ctx, c, false)
	return err
}

func (s *Local) ClaimRun(ctx context.Context, c ports.RunClaim) (ports.RunRecord, error) {
	return s.transitionRun(ctx, c, true)
}

func (s *Local) owned(ctx context.Context, tx *sql.Tx, b ports.RunBinding, allowStop bool) (taskRow, ports.RunRecord, error) {
	t, err := s.task(ctx, tx, b.Task.ID)
	if err != nil {
		return t, ports.RunRecord{}, err
	}
	if t.Stop && !allowStop {
		return t, ports.RunRecord{}, record.Error(ports.ErrStopped)
	}
	if !taskBindingMatches(t.Summary.Task, b.Task) || t.active == nil || *t.active != b.RunID || !t.present {
		return t, ports.RunRecord{}, record.Error(ports.ErrBindingChanged)
	}
	r, err := s.run(ctx, tx, t, b.RunID)
	if err != nil {
		return t, r, err
	}
	if r.State != ports.RunRunning || r.Executor == nil || r.Executor.PID != os.Getpid() || b.Owner == "" || r.Binding.Owner != b.Owner {
		return t, r, record.Error(ports.ErrBindingChanged)
	}
	if s.inspector != nil {
		identity, e := s.inspector.Identify(ctx, r.Executor.PID)
		if e != nil {
			return t, r, e
		}
		if identity != *r.Executor {
			return t, r, record.Error(ports.ErrBindingChanged)
		}
	}
	return t, r, nil
}

func (s *Local) RecordChild(ctx context.Context, b ports.RunBinding, identity *ports.ProcessIdentity) error {
	return s.recordChild(ctx, b, identity, nil)
}

func (s *Local) recordChild(ctx context.Context, b ports.RunBinding, identity *ports.ProcessIdentity, receipt func(*sql.Tx, ports.RunRecord) error) error {
	var pid, birth any
	if identity != nil {
		if identity.PID < 1 || identity.Birth == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		pid, birth = identity.PID, identity.Birth
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		_, r, e := s.owned(ctx, tx, b, identity == nil)
		if e != nil {
			return e
		}
		if identity != nil && r.Child != nil && *identity != *r.Child {
			return record.Error(ports.ErrBusy)
		}
		if e = s.verificationChild(ctx, tx, r, identity); e != nil {
			return e
		}
		if receipt != nil {
			if e = receipt(tx, r); e != nil {
				return e
			}
		}
		if e = affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE runs SET child_pid=?,child_pid_identity=? WHERE id=? AND phase='running'", pid, birth, b.RunID); e != nil {
			return e
		}
		if dispatch := ports.WorkerPickup(ctx); identity != nil && r.Child == nil && dispatch > 0 {
			_, err := s.event(ctx, tx, b.Task.ID, &b.RunID, "worker_process_observed",
				map[string]any{"attempt": b.Attempt, "dispatch_id": dispatch})
			return err
		}
		return nil
	})
}

func (s *Local) SaveProgress(ctx context.Context, p ports.RunProgress) error {
	if len(p.Stage) != 0 && !json.Valid(p.Stage) {
		return record.Error(ports.ErrInvalidJSON)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		t, _, e := s.owned(ctx, tx, p.Run, false)
		if e != nil {
			return e
		}
		if p.Event != nil {
			switch p.Event.Kind {
			case "retry_predecessor", "retry_replacement", "retry_failure_delivery":
				return record.Error(ports.ErrInvalidEvidence)
			}
			if _, e = s.event(ctx, tx, p.Run.Task.ID, &p.Run.RunID, p.Event.Kind, p.Event.Detail); e != nil {
				return e
			}
		}
		if len(p.Stage) == 0 {
			return nil
		}
		// Store the run that wrote the task-level stage. Older executors
		// can leave the preceding run's stage in place when preparing a run.
		var stage record.Object
		if json.Unmarshal(p.Stage, &stage) == nil && stage != nil {
			stage["run_id"], _ = json.Marshal(p.Run.RunID)
			p.Stage, _ = json.Marshal(stage)
		}
		if t.Origin.Kind == "cluster" || t.Origin.Kind == "child_task" {
			stage := boardStage(p.Stage)
			changed := stage != "" && (t.stage == nil || stage != boardStage(record.Document(*t.stage)))
			if stage != "" && !changed {
				if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM events
					WHERE task_id=? AND run_id=? AND kind='execution_stage_changed')`, p.Run.Task.ID, p.Run.RunID).Scan(&changed); err != nil {
					return err
				}
			}
			if changed {
				if _, err := s.event(ctx, tx, p.Run.Task.ID, &p.Run.RunID, "execution_stage_changed",
					map[string]string{"stage": stage}); err != nil {
					return err
				}
			}
		}
		if e := affectedRow(tx, ctx, ports.ErrBusy, "UPDATE tasks SET stage_json=?,revision=revision+1,updated_at=? WHERE id=? AND revision=?",
			string(p.Stage), record.Now(), p.Run.Task.ID, t.Revision); e != nil {
			return e
		}
		return s.saveBoardPhase(ctx, tx, p.Run.Task.ID, true)
	})
}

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
		_, e = s.event(ctx, tx, i.Run.Task.ID, &i.Run.RunID, "worker_dispatch_resolved", map[string]any{"dispatch_id": i.Ref.ID, "state": state, "reason": reason})
		if e != nil || state != ports.EffectApplied || b.Revision <= 0 {
			return e
		}
		_, e = s.event(ctx, tx, i.Run.Task.ID, &i.Run.RunID, "worker_input_provided", map[string]any{
			"version": 1, "revision": b.Revision, "attempt": b.Attempt, "generation": i.Run.Task.Generation, "dispatch_id": i.Ref.ID,
		})
		return e
	})
}

func (s *Local) RequestStop(ctx context.Context, req ports.StopRequest) (out ports.ControlReceipt, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, req.TaskID)
		if e != nil {
			return e
		}
		if (req.RequireExpectedRun || req.ExpectedRun != nil) && !record.Equal(req.ExpectedRun, t.active) {
			return record.Error(ports.ErrBindingChanged)
		}
		if !t.Stop && t.Summary.State != "completed" {
			if _, e = tx.ExecContext(ctx, "UPDATE questions SET state='superseded' WHERE task_id=? AND kind=? AND state='open'", req.TaskID, ports.ReviewBudgetQuestion); e != nil {
				return e
			}
			if e = affectedRow(tx, ctx, ports.ErrBusy, "UPDATE tasks SET stop_requested=1,revision=revision+1,updated_at=? WHERE id=? AND revision=?", record.Now(), req.TaskID, t.Revision); e != nil {
				return e
			}
			if _, e = s.event(ctx, tx, req.TaskID, t.active, "stop_requested", map[string]any{"reason": req.Reason}); e != nil {
				return e
			}
		}
		out = ports.ControlReceipt{Task: t.Summary.Task, RunID: t.active, State: ports.EffectApplied}
		if !t.Stop && t.Summary.State != "completed" {
			return s.markBoardPhase(ctx, tx, req.TaskID)
		}
		return nil
	})
	return
}

func (s *Local) SettleStop(ctx context.Context, req ports.StopRequest, process ports.ProcessDisposition) error {
	return s.settleStop(ctx, req, process, nil, ports.ProcessUnknown)
}

// The launch and dispatch barriers depend only on the active run and append-only
// execution events. Use the task index to detect new evidence in the same read
// transaction. Mutable review state is checked independently on every read.
const stopRecoveryTip = `SELECT coalesce(max(id),0) FROM events WHERE task_id=?`

type stopRecoveryKey struct {
	run ports.RunID
	tip ports.EventID
}

func (s *Local) rememberStopWait(id ports.TaskID, key stopRecoveryKey) {
	s.stopWaitMu.Lock()
	defer s.stopWaitMu.Unlock()
	if s.stopWait == nil {
		s.stopWait = make(map[ports.TaskID]stopRecoveryKey)
	}
	if _, exists := s.stopWait[id]; !exists && len(s.stopWait) >= 256 {
		for old := range s.stopWait {
			delete(s.stopWait, old)
			break
		}
	}
	s.stopWait[id] = key
}

// ReadStopRecoveryTarget reads the task, active run and pending execution
// blocker from one snapshot, without building a status view from event pages.
func (s *Local) ReadStopRecoveryTarget(ctx context.Context, id ports.TaskID) (task ports.TaskRecord, active *ports.RunRecord, pending bool, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		task = t.TaskRecord
		if t.active == nil {
			return nil
		}
		run, err := scanRun(tx.QueryRowContext(ctx, "SELECT "+runColumns+" FROM runs WHERE id=? AND task_id=?", *t.active, id), t)
		if err != nil {
			return err
		}
		active = &run
		if !run.Stop || run.State != ports.RunSettled || run.Child != nil ||
			t.Summary.State != "blocked" || t.Summary.Blocker == nil || *t.Summary.Blocker != ports.ErrExecutionUnknown {
			return nil
		}
		// Verification exit can commit its resolution before STOP updates
		// the task. Use the same barriers as settlement and RuntimeIdle.
		if code, err := reviewBlocker(ctx, tx, id); err != nil || code != "" {
			return err
		}
		var tip ports.EventID
		if err := tx.QueryRowContext(ctx, stopRecoveryTip, id).Scan(&tip); err != nil {
			return err
		}
		key := stopRecoveryKey{run.Binding.RunID, tip}
		s.stopWaitMu.Lock()
		previous, found := s.stopWait[id]
		s.stopWaitMu.Unlock()
		if found && previous == key {
			pending = true
			return nil
		}
		pending, err = executionPending(ctx, tx, id)
		if err == nil && pending {
			s.rememberStopWait(id, key)
		}
		return err
	})
	return
}

func (s *Local) settleStop(ctx context.Context, req ports.StopRequest, process ports.ProcessDisposition, child *ports.ProcessIdentity, observed ports.ProcessDisposition) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, req.TaskID)
		if e != nil {
			return e
		}
		if !record.Equal(t.active, req.ExpectedRun) || !t.Stop {
			return record.Error(ports.ErrBindingChanged)
		}
		if t.Summary.State == "completed" || (t.Summary.Blocker != nil && *t.Summary.Blocker == "MUTATION_VIOLATION") {
			return nil
		}
		code, e := blockers(ctx, tx, req.TaskID)
		if e != nil {
			return e
		}
		clean := process == ports.ProcessAbsent || process == ports.ProcessExited || process == ports.ProcessOther
		if !clean && code == "" {
			code = ports.ErrCleanupBlocked
		}
		state := ports.TaskState("blocked")
		if code == "" {
			state, code = "stopped", ports.ErrStopped
		}
		now := record.Now()
		var runChanges int64
		if t.active != nil && (clean || child != nil) {
			r, e := s.run(ctx, tx, t, *t.active)
			if e != nil {
				return e
			}
			// The executor can record cleanup while STOP is inspecting.
			matchingChild := child != nil && r.Child != nil && *child == *r.Child
			childClean := observed == ports.ProcessAbsent || observed == ports.ProcessExited || observed == ports.ProcessOther
			unknownLaunch := clean && r.Executor == nil && (r.State == ports.RunLaunching && r.Preparation == nil ||
				r.Launch != nil && !r.Launch.Claimed && r.Launch.Receipt.State != ports.EffectNotIssued)
			if unknownLaunch {
				state, code = "blocked", ports.ErrExecutionUnknown
			}
			var result sql.Result
			// A host-check child can be recorded after the run has settled.
			switch {
			case r.State == ports.RunSettled && matchingChild && childClean:
				result, e = tx.ExecContext(ctx, `UPDATE runs SET child_pid=NULL,child_pid_identity=NULL
					WHERE id=? AND phase='settled' AND child_pid=? AND child_pid_identity=?`, r.Binding.RunID, child.PID, child.Birth)
			case clean && !unknownLaunch && r.State != ports.RunSettled:
				result, e = tx.ExecContext(ctx, `UPDATE runs SET phase='settled',outcome=?,error_code=?,settled_at=?,child_pid=NULL,child_pid_identity=NULL
					WHERE id=? AND phase<>'settled'`, state, code, now, r.Binding.RunID)
			}
			if e != nil {
				return e
			}
			if result != nil {
				if runChanges, e = result.RowsAffected(); e != nil {
					return e
				}
			}
			if matchingChild {
				changed := runChanges > 0 || t.Summary.State != state || !record.Equal(t.Summary.Blocker, &code)
				if e = s.observeStopChild(ctx, tx, r, *child, observed, changed); e != nil {
					return e
				}
			}
		}
		if runChanges == 0 && t.Summary.State == state && record.Equal(t.Summary.Blocker, &code) {
			return nil
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, "UPDATE tasks SET status=?,reason=?,revision=revision+1,updated_at=? WHERE id=? AND revision=?",
			state, code, now, req.TaskID, t.Revision); e != nil {
			return e
		}
		if _, e = s.event(ctx, tx, req.TaskID, t.active, "stop_observed", map[string]any{"state": state}); e != nil {
			return e
		}
		if e := s.markBoardPhase(ctx, tx, req.TaskID); e != nil {
			return e
		}
		return enqueueConfirmedStop(ctx, tx, t, string(state))
	})
}

func (s *Local) observeStopChild(ctx context.Context, tx *sql.Tx, r ports.RunRecord, child ports.ProcessIdentity, observed ports.ProcessDisposition, changed bool) error {
	if !changed {
		// A new start or a different disposition is fresh cleanup evidence.
		var repeated bool
		err := tx.QueryRowContext(ctx, `SELECT COALESCE((
			SELECT kind=? AND json_extract(detail_json,'$.source')='stop_cleanup' AND json_extract(detail_json,'$.disposition')=?
			FROM events WHERE task_id=? AND run_id=? AND kind IN (?, ?, ?) ORDER BY id DESC LIMIT 1),0)`,
			ports.RunChildCleanupEvent, observed, r.Binding.Task.ID, r.Binding.RunID,
			ports.RunChildStartedEvent, ports.RunChildCleanupEvent, ports.RunChildRecoveryEvent).Scan(&repeated)
		if err != nil || repeated {
			return err
		}
	}
	return s.runProcessObservation(ctx, tx, r, child, ports.RunChildCleanupEvent, observed, "stop_cleanup")
}

func (s *Local) settleRun(ctx context.Context, tx *sql.Tx, o ports.RunOutcome, recheck func(context.Context) error) (ports.RunRecord, error) {
	t, r, e := s.owned(ctx, tx, o.Run, false)
	if e != nil {
		return r, e
	}
	if t.Revision != o.ExpectedRevision || r.Child != nil {
		return r, record.Error(ports.ErrBusy)
	}
	if o.State == "" || (len(o.Stage) != 0 && !json.Valid(o.Stage)) {
		return r, record.Error(ports.ErrUsage)
	}
	if o.Product != nil && (!json.Valid(o.Product.Document) || (o.Product.Run.RunID != "" && o.Product.Run.RunID != o.Run.RunID) || o.Product.Base != t.Spec.Base) {
		return r, record.Error(ports.ErrInvalidEvidence)
	}
	verifiedCoverage := o.State == "completed"
	if o.State == "completed" {
		if o.Product == nil || (recheck == nil && (hostGitEnabled(t.Spec.Document) || r.Kind == ports.RunRecheck && r.Preparation != nil)) {
			return r, record.Error(ports.ErrInvalidEvidence)
		}
		if e = s.requireCompletionChecks(ctx, tx, t, o.Run, o.Product, r.Preparation != nil); e != nil {
			return r, e
		}
		if block, e := blockers(ctx, tx, o.Run.Task.ID); e != nil {
			return r, e
		} else if block != "" {
			return r, record.Error(block)
		}
		if recheck == nil && t.Reviewer != nil && len(t.Reviewer.Members) == 0 {
			var approved bool
			if e = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT run_id=? AND product_id=? AND reviewer_sha256=? AND verdict='approve'
				FROM reviews WHERE task_id=? ORDER BY id DESC LIMIT 1),0)`, o.Run.RunID, o.Product.ID, t.Reviewer.Digest, o.Run.Task.ID).Scan(&approved); e != nil {
				return r, e
			}
			if !approved {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		}
		if recheck == nil && t.Reviewer != nil && len(t.Reviewer.Members) > 0 {
			if e = s.requirePanelApproval(ctx, tx, t, o.Product, o.Run.RunID, false); e != nil {
				return r, e
			}
		}
		rows, err := inputs(ctx, tx, o.Run.Task.ID)
		if err != nil {
			return r, err
		}
		covered := ports.Revision(0)
		if o.Product.InputRevision != nil {
			covered = *o.Product.InputRevision
		}
		if len(rows) > 0 || o.ExpectedInputs.Digest != "" {
			saved, e := s.snapshot(ctx, tx, o.Run, rows, false)
			if e != nil {
				return r, e
			}
			if o.ExpectedInputs.Revision != saved.Revision || o.ExpectedInputs.Digest != saved.Digest ||
				covered != saved.Revision || o.Product.InputSHA256 == nil || *o.Product.InputSHA256 != saved.Digest {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		}
		if ports.Revision(len(rows)) > covered {
			if recheck != nil {
				return r, record.Error(ports.ErrInputPending)
			}
			reason := ports.ErrInputPending
			o.State, o.Reason, o.Notify = "blocked", &reason, nil
			o.Stage = record.Document(`{"stage_id":"input_pending","steps":[]}`)
			if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "task_input_continuation_required", map[string]any{"revision": len(rows), "covered_revision": covered}); e != nil {
				return r, e
			}
		}
	}
	if recheck != nil {
		if e = s.recheckEvidence(ctx, tx, t, r, &o); e != nil {
			return r, e
		}
		if e = recheck(ctx); e != nil {
			return r, e
		}
	} else if r.Kind == ports.RunRecheck && t.HostGit != nil && t.HostGit.State == ports.EffectApplied {
		// Failure cannot replace the previously published product or receipt.
		o.Product = t.Product
	}
	if o.Reason != nil && *o.Reason == ports.ErrHostFinalizationPending {
		if o.State != "blocked" || o.Product == nil || o.Notify != nil ||
			t.HostGit != nil && t.HostGit.State == ports.EffectApplied {
			return r, record.Error(ports.ErrInvalidEvidence)
		}
		if r.Kind == ports.RunRecheck {
			bound, err := boundVerificationRecheck(ctx, tx, o.Run, o.Product.ID)
			if err != nil {
				return r, err
			}
			if !bound {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		}
		cfg, e := s.publicationEvidence(ctx, tx, t, *o.Product, o.Run.RunID)
		if e != nil {
			return r, e
		}
		rows, e := inputs(ctx, tx, o.Run.Task.ID)
		if e != nil {
			return r, e
		}
		snapshot, e := s.snapshot(ctx, tx, o.Run, rows, false)
		if e != nil {
			return r, e
		}
		if snapshot.Digest != o.ExpectedInputs.Digest || snapshot.Revision != o.ExpectedInputs.Revision {
			return r, record.Error(ports.ErrBindingChanged)
		}
		if snapshot.Revision != ports.Revision(len(rows)) {
			reason := ports.ErrInputPending
			o.Reason = &reason
			o.Stage = record.Document(`{"stage_id":"input_pending","steps":[]}`)
			if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "task_input_continuation_required", map[string]any{"revision": len(rows), "covered_revision": snapshot.Revision}); e != nil {
				return r, e
			}
		} else {
			if snapshot.Revision > 0 && (o.Product.InputRevision == nil || *o.Product.InputRevision != snapshot.Revision ||
				o.Product.InputSHA256 == nil || *o.Product.InputSHA256 != snapshot.Digest) {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
			h := hostReceipt{State: "pending", Run: o.Run.RunID, Verified: o.Run.RunID, Spec: t.Spec.Digest, Branch: branchName(o.Product.Branch), Base: t.Spec.Base, Product: o.Product.ID, Reviewer: cfg}
			p, e := productWithReceipt(*o.Product, h)
			if e != nil {
				return r, e
			}
			o.Product = &p
			if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "host_git_finalization", h); e != nil {
				return r, e
			}
		}
	}
	if o.State == "blocked" && o.Reason != nil && *o.Reason == "REVIEW_CHANGES_REQUESTED" && o.ReviewQuestion != "" {
		id, err := record.ID("request")
		if err != nil {
			return r, err
		}
		q := ports.Question{ID: ports.RequestID(id), TaskID: o.Run.Task.ID, RunID: &o.Run.RunID, Kind: ports.ReviewBudgetQuestion, Text: o.ReviewQuestion, Reason: string(*o.Reason)}
		if err := s.insertQuestion(ctx, tx, t, q, record.Now()); err != nil {
			return r, err
		}
	}
	var product any
	if o.Product != nil {
		product = string(o.Product.Document)
	}
	now := record.Now()
	if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET status=?,reason=?,next_step=?,stage_json=?,product_json=?,revision=revision+1,updated_at=?
		WHERE id=? AND active_run_id=? AND revision=? AND stop_requested=0`, o.State, o.Reason, o.NextStep, record.Value(o.Stage), product, now, o.Run.Task.ID, o.Run.RunID, t.Revision); e != nil {
		return r, e
	}
	if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE runs SET phase='settled',outcome=?,error_code=?,settled_at=? WHERE id=? AND phase='running'`, o.State, o.Reason, now, o.Run.RunID); e != nil {
		return r, e
	}
	if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "run_settled", map[string]any{"outcome": o.State}); e != nil {
		return r, e
	}
	if o.FinalSummary != "" && t.Origin.Kind == contract.FeishuTaskOrigin && o.Product != nil &&
		o.Product.Run.RunID == o.Run.RunID && (o.State == "completed" || (o.Reason != nil && *o.Reason == ports.ErrHostFinalizationPending)) {
		if len(o.FinalSummary) > 4096 {
			return r, record.Error(ports.ErrInvalidEvidence)
		}
		_, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "feishu_final_result", map[string]any{
			"product_id": o.Product.ID, "summary": o.FinalSummary,
		})
		if e != nil {
			return r, e
		}
	}
	if p := o.Product; verifiedCoverage && p != nil && p.Run.RunID == o.Run.RunID &&
		p.InputRevision != nil && *p.InputRevision > 0 {
		if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "task_input_covered", map[string]any{
			"version": 1, "revision": *p.InputRevision, "product_id": p.ID, "generation": o.Run.Task.Generation,
		}); e != nil {
			return r, e
		}
	}
	if o.Incident != nil {
		if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "runtime_incident", o.Incident); e != nil {
			return r, e
		}
	}
	if o.Notify != nil {
		if o.Notify.TaskID != o.Run.Task.ID {
			return r, record.Error(ports.ErrBindingChanged)
		}
		notice := *o.Notify
		if notice.Kind == ports.NoticeFailure && o.Reason != nil {
			switch *o.Reason {
			case ports.ErrHostCheckHandoffPending, "CHECKS_FAILED", ports.ErrVerificationEnvironment:
				noticeTask := t
				noticeTask.Summary.State, noticeTask.Summary.Blocker, noticeTask.Summary.Updated = o.State, o.Reason, record.Time(now)
				h, err := s.hostCheckLedger(ctx, tx, noticeTask, 0)
				if err != nil {
					return r, err
				}
				if g := task.HostCheckTaskGuidance(h.HostCheckHandoff, noticeTask.TaskRecord, &o.Run.RunID); g != nil && g.Phase != "" {
					notice.Body = "ATO 任务 " + string(o.Run.Task.ID) + "。" + g.Description()
				}
			}
		}
		if e = insertNotice(ctx, tx, notice); e != nil {
			return r, e
		}
	}
	if e := s.markBoardPhase(ctx, tx, o.Run.Task.ID); e != nil {
		return r, e
	}
	t.stage = nil
	if len(o.Stage) > 0 {
		doc := string(o.Stage)
		t.stage = &doc
	}
	return s.run(ctx, tx, t, o.Run.RunID)
}

func (s *Local) SettleRun(ctx context.Context, o ports.RunOutcome) (out ports.RunRecord, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error { out, err = s.settleRun(ctx, tx, o, nil); return err })
	if err != nil {
		return ports.RunRecord{}, err
	}
	return
}

func hostGitEnabled(doc ports.JSONDocument) bool {
	var d struct {
		Worker struct {
			Commit bool `json:"commit_on_completion"`
		} `json:"worker_contract"`
	}
	return json.Unmarshal(doc, &d) == nil && d.Worker.Commit
}
