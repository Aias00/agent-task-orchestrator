package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.VerificationDispositionTx = (*Local)(nil)
var _ ports.VerificationLedgerReader = (*Local)(nil)
var _ ports.VerificationRecoveryReader = (*Local)(nil)

type verificationLedgerEvent struct {
	disposition ports.VerificationDisposition
	recheck     ports.VerificationRecheckEvidence
}

func loadVerificationEvents(ctx context.Context, tx *sql.Tx, id ports.TaskID) ([]verificationLedgerEvent, error) {
	return readRows(ctx, tx, func(row scanner) (verificationLedgerEvent, error) {
		var entry verificationLedgerEvent
		var id ports.EventID
		var kind, raw string
		if err := row.Scan(&id, &kind, &raw); err != nil {
			return entry, err
		}
		var err error
		if kind == ports.VerificationDispositionEvent {
			entry.disposition, err = record.Decode[ports.VerificationDisposition](raw)
			entry.disposition.Event = id
		} else {
			entry.recheck, err = record.Decode[ports.VerificationRecheckEvidence](raw)
			entry.recheck.Event = id
		}
		return entry, err
	}, `SELECT id,kind,detail_json FROM events WHERE task_id=? AND kind IN (?,?) ORDER BY id`, id,
		ports.VerificationDispositionEvent, ports.VerificationRecheckEvent)
}

func verificationIssues(events []verificationLedgerEvent) ([]ports.VerificationLedgerIssue, map[ports.VerificationIssueKey]int) {
	issues := make([]ports.VerificationLedgerIssue, 0)
	index := make(map[ports.VerificationIssueKey]int)
	for _, entry := range events {
		d := entry.disposition
		for _, issue := range d.Issues {
			value := ports.VerificationLedgerIssue{VerificationIssue: issue, Event: d.Event, Run: d.Run,
				Product: d.Product, InputRevision: d.InputRevision}
			i, exists := index[issue.VerificationIssueKey]
			if exists {
				issues[i] = value
			} else {
				index[issue.VerificationIssueKey] = len(issues)
				issues = append(issues, value)
			}
		}
		for _, key := range entry.recheck.Issues {
			if i, ok := index[key]; ok {
				issues[i].EnvironmentRechecks++
			}
		}
	}
	return issues, index
}

func (s *Local) ReadVerificationLedger(ctx context.Context, target ports.TaskBinding, history bool) (out *ports.VerificationLedger, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, target.ID)
		if err != nil {
			return err
		}
		if !taskBindingMatches(t.Summary.Task, target) {
			return record.Error(ports.ErrBindingChanged)
		}
		events, err := loadVerificationEvents(ctx, tx, target.ID)
		if err != nil {
			return err
		}
		if len(events) == 0 && t.Spec.Contract.VerificationPolicy == "" {
			return nil
		}
		out = &ports.VerificationLedger{Policy: t.Spec.Contract.VerificationPolicy.Effective()}
		pending, err := pendingVerificationEnvironment(ctx, tx, t)
		if err != nil {
			return err
		}
		if pending != nil {
			out.EnvironmentCandidate = &pending.Product
		}
		out.Issues, _ = verificationIssues(events)
		for _, entry := range events {
			if d := entry.disposition; d.Event != 0 {
				out.Latest = &d
				if history {
					out.History = append(out.History, d)
				}
			}
			if history && entry.recheck.Event != 0 {
				out.Rechecks = append(out.Rechecks, entry.recheck)
			}
		}
		return nil
	})
	return out, err
}

func (s *Local) DecideVerification(ctx context.Context, req ports.VerificationDecision) (out ports.VerificationDisposition, err error) {
	b := req.Run
	var decision *ports.BudgetSnapshot
	var remote *ports.BudgetRun
	var observations = map[ports.VerificationIssueKey]ports.VerificationLedgerIssue{}
	if req.Ledger != nil {
		// Never hold the execution writer over a workflow/cluster round trip.
		// The write below reconstructs the evidence and the group validates
		// the absolute uses again when accepting that exact disposition.
		var initial ports.VerificationDisposition
		err = s.read(ctx, func(tx *sql.Tx) error {
			_, r, err := s.owned(ctx, tx, b, false)
			if err != nil || r.Preparation == nil || r.Preparation.RetryAuthority == nil {
				return err
			}
			native := r.Preparation.RetryAuthority.Run
			site := native.Head.Location
			if site.Site.Authority == ports.LocalAuthority && site.Key.Parent == "" {
				return nil
			}
			remote = &native
			return s.verificationFailureEvidence(ctx, tx, req, &initial)
		})
		if err != nil {
			return out, err
		}
		if remote != nil {
			site := remote.Head.Location
			before, err := req.Ledger.ReadBudget(ctx, site)
			if err != nil {
				return out, err
			}
			if before.Head != remote.Head || before.Uncertain != 0 || before.Open != 1 {
				return out, record.Error(ports.ErrBindingChanged)
			}
			for _, issue := range initial.Issues {
				k := issue.VerificationIssueKey
				used, err := req.Ledger.BudgetIssueUsage(ctx, site, k)
				if err != nil {
					return out, err
				}
				observations[k] = used
			}
			latest, err := req.Ledger.ReadBudget(ctx, site)
			if err != nil {
				return out, err
			}
			if latest.Head != remote.Head || latest.Cursor != before.Cursor {
				return out, record.Error(ports.ErrBindingChanged)
			}
			decision = &latest
		}
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, run, err := s.owned(ctx, tx, b, false)
		if err != nil {
			return err
		}
		if b.Attempt < 1 || run.Child != nil || !record.Equal(run.Binding.OwnerEpoch, b.OwnerEpoch) ||
			!contract.ValidProduct(req.Product) || req.Guardrail == (req.Dispatch != nil) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		out = ports.VerificationDisposition{Run: b.RunID, Attempt: b.Attempt, Product: req.Product,
			InputRevision: req.Input.Revision, Policy: t.Spec.Contract.VerificationPolicy.Effective()}
		if err = s.verificationFailureEvidence(ctx, tx, req, &out); err != nil {
			return err
		}
		events, err := loadVerificationEvents(ctx, tx, b.Task.ID)
		if err != nil {
			return err
		}
		for _, entry := range events {
			prior := entry.disposition
			if prior.Run == out.Run && prior.Attempt == out.Attempt {
				if !record.Equal(prior.Dispatch, out.Dispatch) || !record.Equal(prior.Guardrail, out.Guardrail) || prior.Product != out.Product ||
					prior.InputRevision != out.InputRevision {
					return record.Error(ports.ErrRequestConflict)
				}
				out = prior
				return nil
			}
		}
		stage, err := record.Decode[record.Object](string(run.Stage))
		if err != nil || record.Get[ports.Attempt](stage, "turn") != b.Attempt || record.Get[string](stage, "stage_id") != "verify" {
			return record.Error(ports.ErrBindingChanged)
		}
		issues, index := verificationIssues(events)
		for i, issue := range out.Issues {
			if n, ok := index[issue.VerificationIssueKey]; ok {
				out.Issues[i].AutoReworks = issues[n].AutoReworks
				out.Issues[i].EnvironmentRechecks = issues[n].EnvironmentRechecks
			}
		}
		failures := record.Get[int](stage, "verification_failures")
		var bound *ports.BudgetSnapshot
		if run.Preparation != nil && run.Preparation.RetryAuthority != nil {
			q := s.localBudget(ctx, tx)
			binding := run.Preparation.RetryAuthority.Run
			site := binding.Head.Location
			split := site.Site.Authority != ports.LocalAuthority || site.Key.Parent != ""
			if split {
				if remote == nil || *remote != binding || decision == nil {
					return record.Error(ports.ErrBindingChanged)
				}
				bound = decision
			} else {
				snap, err := q.LiveBudget(binding)
				if err != nil {
					return err
				}
				bound = &snap
			}
			failures = bound.Verification.Used
			for i := range out.Issues {
				issue := &out.Issues[i]
				k := issue.VerificationIssueKey
				if !split {
					usage, err := q.IssueHistory(site, k)
					if err != nil {
						return err
					}
					observations[k] = usage
				}
				used, ok := observations[k]
				if !ok {
					return record.Error(ports.ErrInvalidEvidence)
				}
				issue.AutoReworks, issue.EnvironmentRechecks = used.AutoReworks, used.EnvironmentRechecks
			}
		}
		eligible := req.RepairEligible && failures+1 < max(1, t.Spec.Contract.MaxAttempts) && run.Kind != ports.RunRecheck &&
			(run.Preparation == nil || !run.Preparation.VerificationOnly)
		if bound != nil {
			eligible = req.RepairEligible && failures+1 < bound.Verification.Limit && !run.Preparation.RetryAuthority.Run.VerificationOnly
		}
		out.Action, out.Reason = task.VerificationAction(out.Policy, eligible, out.Issues)
		out.RepairAuthorized = out.Action == "worker_rework"
		out.Responsible = "controller"
		if out.Action == "host_recheck" {
			out.Responsible = "execution_host"
		}
		if out.RepairAuthorized {
			out.Responsible = "worker"
			for i := range out.Issues {
				out.Issues[i].AutoReworks++
			}
		}
		ref, err := s.event(ctx, tx, b.Task.ID, &b.RunID, ports.VerificationDispositionEvent, out)
		out.Event = ref.ID
		return err
	})
	return out, err
}

func (s *Local) verificationFailureEvidence(ctx context.Context, tx *sql.Tx, req ports.VerificationDecision, d *ports.VerificationDisposition) error {
	b := req.Run
	if req.Guardrail {
		var raw string
		var id ports.EventID
		err := tx.QueryRowContext(ctx, `SELECT id,detail_json FROM events WHERE task_id=? AND run_id=? AND kind='guardrail_violation'
			AND json_extract(detail_json,'$.attempt')=? AND json_extract(detail_json,'$.product_id')=?
			AND json_extract(detail_json,'$.input_revision')=? AND json_extract(detail_json,'$.input_sha256')=? ORDER BY id DESC LIMIT 1`,
			b.Task.ID, b.RunID, b.Attempt, req.Product, req.Input.Revision, req.Input.Digest).Scan(&id, &raw)
		if err != nil {
			return err
		}
		doc, err := record.Decode[record.Object](raw)
		if err != nil {
			return err
		}
		violations := record.Get[[]task.GuardrailViolation](doc, "violations")
		if len(violations) == 0 {
			return record.Error(ports.ErrInvalidEvidence)
		}
		d.Guardrail = &id
		for _, v := range violations {
			signature, err := contract.Digest([]string{v.Rule, v.Path, v.Change})
			if err != nil {
				return err
			}
			issue, err := contract.GuardrailVerificationIssue(signature)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(d.Issues, func(other ports.VerificationIssue) bool {
				return issue.VerificationIssueKey == other.VerificationIssueKey
			}) {
				d.Issues = append(d.Issues, issue)
			}
		}
		return nil
	}
	ref := req.Dispatch
	if ref.SourceInstance != s.instance || ref.TaskID != b.Task.ID || !record.Equal(ref.RunID, &b.RunID) {
		return record.Error(ports.ErrBindingChanged)
	}
	var failure *ports.ErrorCode
	err := tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.failure')
		FROM events WHERE task_id=? AND run_id=? AND kind='checks_finished'
		AND json_extract(detail_json,'$.passed')=0 AND json_extract(detail_json,'$.dispatch_id')=?
		AND json_extract(detail_json,'$.attempt')=? AND json_extract(detail_json,'$.product_id')=?
		AND json_extract(detail_json,'$.input_revision')=? AND json_extract(detail_json,'$.input_sha256')=?`,
		b.Task.ID, b.RunID, ref.ID, b.Attempt, req.Product, req.Input.Revision, req.Input.Digest).Scan(&failure)
	if err != nil {
		return err
	}
	d.Dispatch = &ref.ID
	if failure != nil {
		issue, err := contract.CheckBatchVerificationIssue(*failure)
		d.Issues = []ports.VerificationIssue{issue}
		return err
	}
	rows, err := s.checkRows(ctx, tx, "SELECT "+checkFields+",0 FROM checks c WHERE c.task_id=? AND c.run_id=? AND c.attempt=? AND c.state='failed' ORDER BY c.id",
		b.Task.ID, b.RunID, b.Attempt)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Diagnostic == nil || !record.Equal(row.Proof.Binding.ProductID, &req.Product) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		issue, err := contract.CheckVerificationIssue(row)
		if err != nil {
			return err
		}
		d.Issues = append(d.Issues, issue)
	}
	if len(d.Issues) == 0 {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}

func pendingVerificationEnvironment(ctx context.Context, tx *sql.Tx, t taskRow) (*ports.VerificationDisposition, error) {
	if t.Product == nil || t.Spec.Contract.VerificationPolicy != ports.VerificationFingerprintV1 {
		return nil, nil
	}
	var id ports.EventID
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT e.id,e.detail_json FROM events e
		JOIN runs r ON r.id=e.run_id AND r.task_id=e.task_id
		WHERE e.task_id=? AND e.kind=? AND r.error_code=? AND json_extract(e.detail_json,'$.product_id')=?
		AND NOT EXISTS(SELECT 1 FROM events later WHERE later.task_id=e.task_id AND later.id>e.id
			AND later.kind='checks_finished' AND json_extract(later.detail_json,'$.product_id')=?
			AND json_extract(later.detail_json,'$.failure') IS NULL)
		ORDER BY e.id DESC LIMIT 1`, t.Summary.Task.ID, ports.VerificationDispositionEvent,
		ports.ErrVerificationEnvironment, t.Product.ID, t.Product.ID).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d, err := record.Decode[ports.VerificationDisposition](raw)
	if err != nil {
		return nil, err
	}
	if d.Action != "host_recheck" {
		return nil, record.Error(ports.ErrInvalidEvidence)
	}
	d.Event = id
	return &d, nil
}

// blockedWorkerRecovery identifies the settled worker before preparation
// replaces the active run. Older attempts can lack a retained snapshot. In
// that case the verification executor pins the live product before checks.
func blockedWorkerRecovery(ctx context.Context, tx *sql.Tx, t taskRow) (*ports.VerificationRecheckEvidence, error) {
	if !t.present || t.HostGit != nil || t.Summary.State != "blocked" || t.Summary.Blocker == nil ||
		*t.Summary.Blocker != "WORKER_BLOCKED" {
		return nil, nil
	}
	var e ports.VerificationRecheckEvidence
	if t.active == nil {
		return &e, nil
	}
	e.WorkerRun = *t.active
	err := tx.QueryRowContext(ctx, `SELECT f.id, json_extract(f.detail_json,'$.attempt'),
		COALESCE((SELECT json_extract(a.detail_json,'$.snapshot.product_id') FROM events a
		  WHERE a.task_id=f.task_id AND a.run_id=f.run_id AND a.kind=? AND a.id<f.id
		    AND json_extract(a.detail_json,'$.dispatch_id')=json_extract(f.detail_json,'$.dispatch_id')
		  ORDER BY a.id DESC LIMIT 1),'')
		FROM events f WHERE f.task_id=? AND f.run_id=? AND f.kind='worker_finished'
		AND json_extract(f.detail_json,'$.status')='blocked' AND json_extract(f.detail_json,'$.reported')=1
		AND COALESCE(json_extract(f.detail_json,'$.exit_code'),0)=0
		ORDER BY f.id DESC LIMIT 1`, ports.AttemptAfterEvent, t.Summary.Task.ID, *t.active).
		Scan(&e.FailureEvent, &e.WorkerAttempt, &e.Product)
	if errors.Is(err, sql.ErrNoRows) {
		return &e, nil
	}
	return &e, err
}

func (s *Local) VerificationRecoveryCandidate(ctx context.Context, target ports.TaskBinding) (out *ports.ProductID, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, target.ID)
		if err != nil {
			return err
		}
		if !taskBindingMatches(t.Summary.Task, target) {
			return record.Error(ports.ErrBindingChanged)
		}
		if worker, err := blockedWorkerRecovery(ctx, tx, t); err != nil || worker != nil {
			if worker != nil {
				// A non-nil, empty candidate defers the snapshot until the
				// executor owns the retained worktree.
				out = &worker.Product
			}
			return err
		}
		d, err := pendingVerificationEnvironment(ctx, tx, t)
		if d != nil {
			out = &d.Product
		}
		return err
	})
	return out, err
}

func boundVerificationRecheck(ctx context.Context, tx *sql.Tx, b ports.RunBinding, product ports.ProductID) (bool, error) {
	evidence, err := readVerificationRecheck(ctx, tx, b.Task.ID, b.RunID)
	return evidence != nil && evidence.Product == product, err
}

func readVerificationRecheck(ctx context.Context, tx *sql.Tx, task ports.TaskID, run ports.RunID) (*ports.VerificationRecheckEvidence, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind=? ORDER BY id DESC LIMIT 1`,
		task, run, ports.VerificationRecheckEvent).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	evidence, err := record.Decode[ports.VerificationRecheckEvidence](raw)
	return &evidence, err
}

// BindVerificationRecheck pins an environment recovery run and counts it once.
func (s *Local) BindVerificationRecheck(ctx context.Context, b ports.RunBinding, product ports.ProductID) (bound bool, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, run, err := s.owned(ctx, tx, b, false)
		if err != nil {
			return err
		}
		if run.Kind != ports.RunRecheck || !record.Equal(run.Binding.OwnerEpoch, b.OwnerEpoch) {
			return record.Error(ports.ErrBindingChanged)
		}
		prior, err := readVerificationRecheck(ctx, tx, b.Task.ID, b.RunID)
		if err != nil {
			return err
		}
		if prior != nil {
			if prior.Product != product {
				return record.Error(ports.ErrProductChanged)
			}
			bound = true
			return nil
		}
		var prepared string
		err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='worker_blocked_recheck_prepared'`,
			b.Task.ID, b.RunID).Scan(&prepared)
		if err == nil {
			worker, err := record.Decode[ports.VerificationRecheckEvidence](prepared)
			if err != nil {
				return err
			}
			if worker.Product != "" && worker.Product != product {
				return record.Error(ports.ErrProductChanged)
			}
			rows, err := inputs(ctx, tx, b.Task.ID)
			if err != nil {
				return err
			}
			if len(rows) > 0 {
				source, err := s.snapshot(ctx, tx, ports.RunBinding{Task: b.Task, RunID: worker.WorkerRun}, rows, false)
				if err != nil {
					return err
				}
				if int(source.Revision) != len(rows) {
					return record.Error(ports.ErrInputPending)
				}
			}
			worker.Run, worker.Product = b.RunID, product
			_, err = s.event(ctx, tx, b.Task.ID, &b.RunID, ports.VerificationRecheckEvent, worker)
			bound = err == nil
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		d, err := pendingVerificationEnvironment(ctx, tx, t)
		if err != nil || d == nil {
			return err
		}
		if d.Product != product {
			return record.Error(ports.ErrProductChanged)
		}
		if t.HostGit == nil && t.Spec.Contract.CommitOnCompletion {
			rows, err := inputs(ctx, tx, b.Task.ID)
			if err != nil {
				return err
			}
			if len(rows) > 0 {
				input, err := s.snapshot(ctx, tx, b, rows, false)
				if err != nil {
					return err
				}
				if !record.Equal(t.Product.InputRevision, &input.Revision) || !record.Equal(t.Product.InputSHA256, &input.Digest) {
					return record.Error(ports.ErrInputPending)
				}
			}
		}
		e := ports.VerificationRecheckEvidence{Product: product, Run: b.RunID, FailureEvent: d.Event}
		failedRun, err := s.run(ctx, tx, t, d.Run)
		if err != nil {
			return err
		}
		if failedRun.Kind != ports.RunRecheck {
			e.WorkerRun, e.WorkerAttempt = d.Run, d.Attempt
		} else {
			source, err := readVerificationRecheck(ctx, tx, b.Task.ID, d.Run)
			if err != nil {
				return err
			}
			if source != nil && source.Product == product {
				e.WorkerRun, e.WorkerAttempt = source.WorkerRun, source.WorkerAttempt
			}
		}
		for _, issue := range d.Issues {
			if issue.Attribution == ports.VerificationHostEnvironment {
				e.Issues = append(e.Issues, issue.VerificationIssueKey)
			}
		}
		if len(e.Issues) == 0 {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if _, err = s.event(ctx, tx, b.Task.ID, &b.RunID, ports.VerificationRecheckEvent, e); err != nil {
			return err
		}
		bound = true
		return nil
	})
	return bound, err
}
