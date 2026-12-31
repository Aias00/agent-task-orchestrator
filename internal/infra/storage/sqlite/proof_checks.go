package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.VerificationTx = (*Local)(nil)
var _ ports.ProofReader = (*Local)(nil)

func (s *Local) OpenCheckDispatch(ctx context.Context, r ports.CheckRequest) (out ports.EventRef, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, _, e := s.owned(ctx, tx, r.Binding, false)
		if e != nil {
			return e
		}
		if r.Binding.Attempt < 1 || r.Snapshot == nil || !contract.ValidProduct(*r.Snapshot) || t.Worktree == nil || t.Worktree.Path != r.Worktree.Path || t.Worktree.Base != r.Worktree.Base ||
			r.Worktree.Task.ID != r.Binding.Task.ID || ports.BranchName(t.Worktree.Ref) != ports.BranchName(r.Worktree.Ref) {
			return record.Error(ports.ErrBindingChanged)
		}
		if r.CheckFilesSHA256 != t.Spec.CheckFilesDigest() {
			return record.Error(ports.ErrBindingChanged)
		}
		if t.Spec.CheckFiles != nil && (r.Handoff != 0 || r.Binding.Task.Node != nil) {
			return record.Error(ports.ErrUnsupportedCapability)
		}
		pending, e := dispatchPending(ctx, tx, r.Binding.Task.ID)
		if e != nil {
			return e
		}
		if pending {
			return record.Error(ports.ErrExecutionUnknown)
		}
		var registered bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=?
			AND kind='verification_dispatch_open' AND json_extract(detail_json,'$.source')='checks'
			AND json_extract(detail_json,'$.attempt')=?)`, r.Binding.Task.ID, r.Binding.RunID, r.Binding.Attempt).Scan(&registered); e != nil {
			return e
		}
		if registered {
			return record.Error(ports.ErrRequestConflict)
		}
		rows, e := inputs(ctx, tx, r.Binding.Task.ID)
		if e != nil {
			return e
		}
		snap, e := s.snapshot(ctx, tx, r.Binding, rows, false)
		if e != nil {
			return e
		}
		if snap.Digest != r.Inputs.Digest || snap.Revision != r.Inputs.Revision ||
			(r.Inputs.Ref != nil && !sameCheckEvent(r.Inputs.Ref, snap.Ref)) {
			return record.Error(ports.ErrBindingChanged)
		}
		profile, e := record.JSON(t.Spec.Contract.Acceptance)
		if e != nil {
			return e
		}
		binding := checkBindingV1{Version: 1, Source: s.instance, Spec: t.Spec.Digest, Criteria: record.Digest([]byte(profile)),
			CheckFiles: r.CheckFilesSHA256,
			Generation: r.Binding.Task.Generation, ControlEpoch: r.Binding.Task.ControlEpoch, Node: r.Binding.Task.Node,
			CWD: record.Digest([]byte(r.Worktree.Path)), Head: r.Worktree.Head}
		if t.Reviewer != nil {
			binding.Reviewer = &t.Reviewer.Digest
		}
		out, e = s.event(ctx, tx, r.Binding.Task.ID, &r.Binding.RunID, "verification_dispatch_open", map[string]any{
			"source": "checks", "attempt": r.Binding.Attempt, "product_id": r.Snapshot, "base_commit": t.Spec.Base, "input_sha256": snap.Digest, "input_revision": snap.Revision,
			"owner": r.Binding.Owner, "owner_epoch": r.Binding.OwnerEpoch, "input_snapshot": r.Inputs.Ref, "check_binding": binding})
		return e
	})
	return
}

func (s *Local) checkRows(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]ports.CheckReceipt, error) {
	return readRows(ctx, tx, func(row scanner) (ports.CheckReceipt, error) {
		c := ports.CheckReceipt{Proof: ports.ProofRef{Source: ports.ProofHostCheck, Instance: s.instance}}
		var diagnostic *string
		err := row.Scan(&c.Proof.RowID, &c.Proof.Binding.TaskID, &c.Proof.Binding.RunID, &c.Proof.Binding.Attempt, &c.Criterion, &c.State,
			&c.Proof.ReceiptID, &c.Excerpt, &diagnostic, &c.Proof.Binding.ProductID, &c.Proof.Binding.Base, &c.Superseded)
		if err != nil {
			return c, err
		}
		if diagnostic != nil {
			c.RawDiagnostic = record.Document(*diagnostic)
			err = projectCheckDiagnostic(&c)
		}
		return c, err
	}, query, args...)
}

func projectCheckDiagnostic(c *ports.CheckReceipt) error {
	doc, e := record.Decode[record.Object](string(c.RawDiagnostic))
	if e != nil {
		return e
	}
	c.Delegated = record.Get[*ports.EventRef](doc, "delegated_receipt")
	index := record.Get[*int](doc, "command_index")
	code := record.Get[ports.ErrorCode](doc, "code")
	exit := record.Get[*int](doc, "returncode")
	if index != nil && code != "" && exit != nil {
		c.Diagnostic = &ports.CheckDiagnostic{CommandIndex: *index, Code: code, ExitCode: *exit}
		c.Diagnostic.FailureIDs = record.Get[[]string](doc, "failure_ids")
		c.Diagnostic.OutputSHA256 = record.Get[ports.SHA256](doc, "failure_output_sha256")
		c.Diagnostic.Probe = record.Get[*ports.CheckFailureProbe](doc, "diagnostic_probe")
	}
	if raw := record.Get[[]json.RawMessage](doc, "invocations"); raw != nil {
		invocations := make([]ports.CheckInvocation, 0, len(raw))
		for _, value := range raw {
			var w struct {
				Argv   []*string `json:"argv"`
				Exit   *int      `json:"returncode"`
				Passed *bool     `json:"passed"`
			}
			if e := json.Unmarshal(value, &w); e != nil || w.Argv == nil || w.Exit == nil || w.Passed == nil {
				return nil
			}
			argv := make([]string, 0, len(w.Argv))
			for _, arg := range w.Argv {
				if arg == nil {
					return nil
				}
				argv = append(argv, *arg)
			}
			invocations = append(invocations, ports.CheckInvocation{Argv: argv, ExitCode: *w.Exit, Passed: *w.Passed})
		}
		c.Invocations = invocations
	}
	return nil
}

const checkFields = `c.id,c.task_id,c.run_id,c.attempt,c.criterion_id,c.state,c.receipt_id,c.output_excerpt,c.diagnostic_json,c.product_id,c.base_commit`

const latestChecks = `WITH latest AS(SELECT c.run_id,c.attempt FROM checks c LEFT JOIN runs r ON r.id=c.run_id AND r.task_id=c.task_id
	WHERE c.task_id=? AND (? IS NULL OR c.run_id=?) ORDER BY r.rowid DESC,c.attempt DESC,c.id DESC LIMIT 1) `

func (s *Local) CurrentChecks(ctx context.Context, task ports.TaskID, run *ports.RunID) (out []ports.CheckReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = s.checkRows(ctx, tx, latestChecks+"SELECT "+checkFields+",0 FROM checks c JOIN latest l ON c.run_id=l.run_id AND c.attempt IS l.attempt WHERE c.task_id=? ORDER BY c.id",
			task, run, run, task)
		if err != nil {
			return err
		}
		return s.bindTaskCheckSources(ctx, tx, task, out)
	})
	return
}

func (s *Local) CheckHistory(ctx context.Context, task ports.TaskID) (out []ports.CheckReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = s.checkRows(ctx, tx, latestChecks+"SELECT "+checkFields+`,
			NOT EXISTS(SELECT 1 FROM latest l WHERE c.run_id=l.run_id AND c.attempt IS l.attempt) FROM checks c WHERE c.task_id=? ORDER BY c.id`,
			task, nil, nil, task)
		if err != nil {
			return err
		}
		return s.bindTaskCheckSources(ctx, tx, task, out)
	})
	return
}

func checkDiagnostic(r ports.CheckReceipt) (string, error) {
	if r.Diagnostic == nil && r.Invocations == nil && r.Delegated == nil {
		return "null", nil
	}
	d := map[string]any{}
	if r.Delegated != nil {
		d["delegated_receipt"] = r.Delegated
	}
	if r.Invocations != nil {
		d["invocations"] = r.Invocations
	}
	if r.Diagnostic != nil {
		d["command_index"], d["returncode"], d["code"] = r.Diagnostic.CommandIndex, r.Diagnostic.ExitCode, r.Diagnostic.Code
		if len(r.Diagnostic.FailureIDs) > 0 {
			d["failure_ids"] = r.Diagnostic.FailureIDs
		}
		if r.Diagnostic.OutputSHA256 != "" {
			d["failure_output_sha256"] = r.Diagnostic.OutputSHA256
		}
		if r.Diagnostic.Probe != nil {
			d["diagnostic_probe"] = r.Diagnostic.Probe
		}
	}
	return record.JSON(d)
}

type checkBindingV1 struct {
	Version      int                `json:"version"`
	Source       ports.InstanceID   `json:"source_instance"`
	Spec         ports.SHA256       `json:"spec_sha256"`
	Criteria     ports.SHA256       `json:"criteria_sha256"`
	CheckFiles   ports.SHA256       `json:"check_files_sha256,omitempty"`
	CWD          ports.SHA256       `json:"cwd_sha256"`
	Head         *ports.GitOID      `json:"head,omitempty"`
	Generation   *ports.Generation  `json:"generation,omitempty"`
	ControlEpoch *ports.Epoch       `json:"control_epoch,omitempty"`
	Node         *ports.NodeBinding `json:"node,omitempty"`
	Reviewer     *ports.SHA256      `json:"reviewer_sha256,omitempty"`
}

type checkDispatch struct {
	Binding  *checkBindingV1  `json:"check_binding"`
	Source   string           `json:"source"`
	Attempt  ports.Attempt    `json:"attempt"`
	Product  *ports.ProductID `json:"product_id"`
	Base     ports.GitOID     `json:"base_commit"`
	Input    ports.SHA256     `json:"input_sha256"`
	Revision *ports.Revision  `json:"input_revision"`
	Owner    ports.OwnerID    `json:"owner"`
	Epoch    *ports.Epoch     `json:"owner_epoch"`
	Snapshot *ports.EventRef  `json:"input_snapshot"`
}

func sameCheckEvent(a, b *ports.EventRef) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ID == b.ID && a.SourceInstance == b.SourceInstance &&
		a.TaskID == b.TaskID && record.Equal(a.RunID, b.RunID)
}

func matchesCheckInput(input *ports.InputSnapshot, expected ports.InputSnapshot) bool {
	return input != nil && input.Revision == expected.Revision && input.Digest == expected.Digest &&
		sameCheckEvent(input.Ref, expected.Ref)
}

func (s *Local) validateCheckReceipts(spec ports.FrozenSpec, set ports.CheckSet) ([]string, error) {
	b := set.Binding
	expected := make([]ports.Criterion, 0)
	for _, c := range spec.Contract.Acceptance {
		if c.Kind == ports.CommandCriterion {
			expected = append(expected, c)
		}
	}
	if len(expected) != len(set.Receipts) {
		return nil, record.Error(ports.ErrInvalidEvidence)
	}
	failed := []string{}
	for i, c := range set.Receipts {
		p := c.Proof.Binding
		if c.Proof.Source != ports.ProofHostCheck || c.Proof.Instance != s.instance || c.Proof.Event == nil ||
			c.Proof.Event.ID != set.Dispatch.ID || c.Proof.Event.SourceInstance != s.instance ||
			c.Proof.Event.TaskID != b.TaskID || !record.Equal(c.Proof.Event.RunID, b.RunID) ||
			p.TaskID != b.TaskID || !record.Equal(p.RunID, b.RunID) || !record.Equal(p.Attempt, b.Attempt) ||
			!record.Equal(p.Base, b.Base) || !record.Equal(p.Generation, b.Generation) || !matchesCheckInput(p.Input, set.ExpectedInputs) ||
			(p.ProductID == nil && set.Failure == nil) || (p.ProductID != nil && !record.Equal(p.ProductID, b.ProductID)) {
			return nil, record.Error(ports.ErrBindingChanged)
		}
		criterion := expected[i]
		if spec.CheckFiles != nil && c.Delegated != nil {
			return nil, record.Error(ports.ErrInvalidEvidence)
		}
		if !checkInvocationsMatch(c, criterion) {
			return nil, record.Error(ports.ErrInvalidEvidence)
		}
		if c.State == "failed" {
			failed = append(failed, c.Criterion)
		}
		digest, err := contract.CheckEvidenceDigest(spec, b, c)
		if err != nil || string(digest) != c.Proof.ReceiptID {
			return nil, record.Error(ports.ErrInvalidEvidence)
		}
	}
	sort.Strings(failed)
	if set.Passed != (len(failed) == 0 && set.Failure == nil) {
		return nil, record.Error(ports.ErrInvalidEvidence)
	}
	return failed, nil
}

func checkInvocationsMatch(c ports.CheckReceipt, criterion ports.Criterion) bool {
	if criterion.Kind != ports.CommandCriterion || c.Criterion != criterion.ID ||
		len(c.Invocations) == 0 || len(c.Invocations) > len(criterion.Checks) {
		return false
	}
	for j, invocation := range c.Invocations {
		if !slices.Equal(invocation.Argv, criterion.Checks[j]) || invocation.Passed && invocation.ExitCode != 0 ||
			!invocation.Passed && j != len(c.Invocations)-1 {
			return false
		}
	}
	last := c.Invocations[len(c.Invocations)-1]
	if last.Passed {
		return c.State == "passed" && len(c.Invocations) == len(criterion.Checks) && c.Diagnostic == nil
	}
	return c.State == "failed" && c.Diagnostic != nil && c.Diagnostic.Code != "" &&
		c.Diagnostic.CommandIndex == len(c.Invocations) && c.Diagnostic.ExitCode == last.ExitCode
}

func (s *Local) SaveChecks(ctx context.Context, set ports.CheckSet) error {
	b, run := set.Binding, set.Run
	if set.Dispatch == nil || set.Dispatch.SourceInstance != s.instance || b.RunID == nil || b.Attempt == nil ||
		*b.Attempt < 1 || b.Base == nil || b.ProductID == nil || !matchesCheckInput(b.Input, set.ExpectedInputs) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if set.Failure != nil && *set.Failure != ports.ErrProductChanged && *set.Failure != ports.ErrGuardrailViolation {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if run.Task.ID != b.TaskID || run.RunID != *b.RunID || run.Attempt != *b.Attempt ||
		!record.Equal(run.Task.Generation, b.Generation) || set.Dispatch.TaskID != b.TaskID || !record.Equal(set.Dispatch.RunID, b.RunID) {
		return record.Error(ports.ErrBindingChanged)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		t, _, e := s.owned(ctx, tx, run, false)
		if e != nil {
			return e
		}
		var raw string
		if e = tx.QueryRowContext(ctx, `SELECT detail_json FROM events
			WHERE id=? AND task_id=? AND run_id=? AND kind='verification_dispatch_open'`,
			set.Dispatch.ID, b.TaskID, b.RunID).Scan(&raw); e != nil {
			return e
		}
		d, e := record.Decode[checkDispatch](raw)
		if e != nil {
			return e
		}
		if d.Source != "checks" || d.Attempt != *b.Attempt || !record.Equal(d.Product, b.ProductID) ||
			t.Spec.Base != *b.Base || d.Base != *b.Base || d.Input != set.ExpectedInputs.Digest ||
			d.Revision == nil || *d.Revision != set.ExpectedInputs.Revision || d.Owner != run.Owner || !record.Equal(d.Epoch, run.OwnerEpoch) ||
			!sameCheckEvent(set.ExpectedInputs.Ref, d.Snapshot) {
			return record.Error(ports.ErrBindingChanged)
		}
		if d.Binding != nil && (d.Binding.Version != 1 || d.Binding.Source != s.instance || d.Binding.Spec != t.Spec.Digest ||
			d.Binding.CheckFiles != t.Spec.CheckFilesDigest() ||
			!record.Equal(d.Binding.Generation, run.Task.Generation) || !record.Equal(d.Binding.ControlEpoch, run.Task.ControlEpoch) ||
			!record.Equal(d.Binding.Node, run.Task.Node)) {
			return record.Error(ports.ErrBindingChanged)
		}
		if set.CheckFilesSHA256 != t.Spec.CheckFilesDigest() || t.Spec.CheckFiles != nil &&
			(d.Binding == nil || set.DelegatedCandidate != nil || run.Task.Node != nil) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if t.Spec.CheckFiles != nil {
			claimed, err := checkExecutionRegistration(ctx, tx, b.TaskID, *b.RunID, set.Dispatch.ID, nil)
			if err != nil {
				return err
			}
			if claimed == 0 {
				return record.Error(ports.ErrInvalidEvidence)
			}
		}
		if e := s.validateAutomaticHostCheckReceipts(ctx, tx, t, set); e != nil {
			return e
		}
		failed, e := s.validateCheckReceipts(t.Spec, set)
		if e != nil {
			return e
		}
		existing, e := s.checkRows(ctx, tx, "SELECT "+checkFields+",0 FROM checks c WHERE c.task_id=? AND c.run_id=? AND c.attempt=? ORDER BY c.id", b.TaskID, b.RunID, b.Attempt)
		if e != nil {
			return e
		}
		var saved struct {
			Passed  *bool            `json:"passed"`
			Failure *ports.ErrorCode `json:"failure"`
		}
		e = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='verification_dispatch_resolved'
			AND json_extract(detail_json,'$.dispatch_id')=? ORDER BY id DESC LIMIT 1`, b.TaskID, b.RunID, set.Dispatch.ID).Scan(&raw)
		if e == nil {
			if json.Unmarshal([]byte(raw), &saved) != nil || saved.Passed == nil || *saved.Passed != set.Passed ||
				!record.Equal(saved.Failure, set.Failure) || len(existing) != len(set.Receipts) {
				return record.Error(ports.ErrRequestConflict)
			}
			for i, r := range existing {
				row := set.Receipts[i]
				query, err := checkDiagnostic(row)
				if err != nil {
					return err
				}
				prior, err := checkDiagnostic(r)
				if err != nil {
					return err
				}
				if r.Criterion != row.Criterion || r.State != row.State || r.Proof.ReceiptID != row.Proof.ReceiptID ||
					r.Excerpt != row.Excerpt || query != prior || !record.Equal(r.Proof.Binding.ProductID, row.Proof.Binding.ProductID) ||
					!record.Equal(r.Proof.Binding.Base, row.Proof.Binding.Base) {
					return record.Error(ports.ErrRequestConflict)
				}
			}
			if t.Spec.CheckFiles != nil {
				var finished ports.EventID
				e := tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='checks_finished'
					AND json_extract(detail_json,'$.dispatch_id')=? ORDER BY id DESC LIMIT 1`, b.TaskID, b.RunID, set.Dispatch.ID).Scan(&finished)
				if errors.Is(e, sql.ErrNoRows) {
					return record.Error(ports.ErrInvalidEvidence)
				}
				if e != nil {
					return e
				}
				batch, err := s.readProtectedCheckBatch(ctx, tx, t.Spec, b.TaskID, *b.RunID, finished)
				if err != nil {
					return err
				}
				if batch == nil {
					return record.Error(ports.ErrInvalidEvidence)
				}
			}
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var last ports.EventID
		if e = tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind IN ('verification_dispatch_open','verification_dispatch_resolved') ORDER BY id DESC LIMIT 1`,
			b.TaskID, b.RunID).Scan(&last); e != nil {
			return e
		}
		if last != set.Dispatch.ID || len(existing) > 0 {
			return record.Error(ports.ErrRequestConflict)
		}
		rowIDs := make([]int64, 0, len(set.Receipts))
		for _, c := range set.Receipts {
			diag, e := checkDiagnostic(c)
			if e != nil {
				return e
			}
			var id int64
			e = tx.QueryRowContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,output_excerpt,attempt,diagnostic_json,product_id,base_commit,created_at)
				VALUES(?,?,?,?,?,?,?,?,?,?,?) RETURNING id`, b.TaskID, b.RunID, c.Criterion, c.State, c.Proof.ReceiptID, c.Excerpt, b.Attempt, diag, c.Proof.Binding.ProductID, b.Base, record.Now()).Scan(&id)
			if e != nil {
				return e
			}
			rowIDs = append(rowIDs, id)
		}
		if _, e = s.event(ctx, tx, b.TaskID, b.RunID, "checks_finished", map[string]any{"attempt": b.Attempt, "passed": set.Passed, "failed_criteria": failed,
			"failure": set.Failure, "dispatch_id": set.Dispatch.ID, "check_row_ids": rowIDs, "check_binding": d.Binding, "product_id": b.ProductID, "input_sha256": d.Input, "input_revision": d.Revision}); e != nil {
			return e
		}
		_, e = s.event(ctx, tx, b.TaskID, b.RunID, "verification_dispatch_resolved", map[string]any{"source": "checks", "dispatch_id": set.Dispatch.ID, "attempt": b.Attempt, "passed": set.Passed, "failure": set.Failure, "check_binding": d.Binding})
		return e
	})
}

// requireCompletionChecks proves the independently executed command
// criteria from the last attempt of this run.
func (s *Local) requireCompletionChecks(ctx context.Context, tx *sql.Tx, t taskRow, b ports.RunBinding, p *ports.Product, bound bool) error {
	bound = bound || t.Spec.CheckFiles != nil
	command := map[string]bool{}
	for _, c := range t.Spec.Contract.Acceptance {
		if c.Kind == ports.CommandCriterion {
			command[c.ID] = true
		}
	}
	if len(command) == 0 && !bound {
		return nil
	}
	if p == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	var passed *bool
	var attempt *ports.Attempt
	var event ports.EventID
	e := tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.passed'),json_extract(detail_json,'$.attempt'),id FROM events
		WHERE task_id=? AND run_id=? AND kind='checks_finished' ORDER BY id DESC LIMIT 1`, b.Task.ID, b.RunID).Scan(&passed, &attempt, &event)
	if errors.Is(e, sql.ErrNoRows) {
		return record.Error(ports.ErrChecksRequired)
	}
	if e != nil {
		return e
	}
	var checks []ports.CheckReceipt
	if t.Spec.CheckFiles != nil {
		batch, err := s.readProtectedCheckBatch(ctx, tx, t.Spec, b.Task.ID, b.RunID, event)
		if err != nil {
			return err
		}
		if batch == nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if !batch.result.Passed || b.Attempt > 0 && batch.attempt != b.Attempt {
			return record.Error(ports.ErrChecksRequired)
		}
		checks = batch.receipts
	} else {
		if passed == nil || !*passed || attempt == nil || *attempt < 1 || b.Attempt > 0 && b.Attempt != *attempt {
			return record.Error(ports.ErrChecksRequired)
		}
		checks, e = s.checkRows(ctx, tx, "SELECT "+checkFields+",0 FROM checks c WHERE c.task_id=? AND c.run_id=? AND c.attempt=? ORDER BY c.id", b.Task.ID, b.RunID, *attempt)
		if e != nil {
			return e
		}
	}
	if len(checks) != len(command) {
		return record.Error(ports.ErrChecksRequired)
	}
	ids := make([]string, 0, len(checks))
	for _, c := range checks {
		proof := c.Proof.Binding
		if !command[c.Criterion] || c.State != "passed" || c.Proof.ReceiptID == "" ||
			(proof.ProductID != nil && *proof.ProductID != p.ID) || (proof.Base != nil && *proof.Base != t.Spec.Base) ||
			(bound && (proof.ProductID == nil || proof.Base == nil)) {
			return record.Error(ports.ErrChecksRequired)
		}
		delete(command, c.Criterion)
		if t.Spec.CheckFiles != nil && (c.CheckFilesSHA256 != t.Spec.CheckFilesDigest() ||
			!record.Equal(proof.Generation, b.Task.Generation)) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		ids = append(ids, c.Proof.ReceiptID)
	}
	if bound {
		digest, err := contract.ProductChecksDigest(ids)
		if err != nil || digest != p.ChecksSHA256 {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	return nil
}
