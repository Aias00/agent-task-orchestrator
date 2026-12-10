package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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
			r.Worktree.Task.ID != r.Binding.Task.ID || branchName(t.Worktree.Ref) != branchName(r.Worktree.Ref) {
			return record.Error(ports.ErrBindingChanged)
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
		return s.bindCheckSources(ctx, tx, out)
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
		return s.bindCheckSources(ctx, tx, out)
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

func (s *Local) validateCheckReceipts(t taskRow, set ports.CheckSet) ([]string, error) {
	b := set.Binding
	expected := make([]ports.Criterion, 0)
	for _, c := range t.Spec.Contract.Acceptance {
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
		if c.Criterion != criterion.ID || len(c.Invocations) == 0 || len(c.Invocations) > len(criterion.Checks) {
			return nil, record.Error(ports.ErrInvalidEvidence)
		}
		for j, invocation := range c.Invocations {
			if !slices.Equal(invocation.Argv, criterion.Checks[j]) || invocation.Passed && invocation.ExitCode != 0 ||
				!invocation.Passed && j != len(c.Invocations)-1 {
				return nil, record.Error(ports.ErrInvalidEvidence)
			}
		}
		last := c.Invocations[len(c.Invocations)-1]
		if last.Passed {
			if c.State != "passed" || len(c.Invocations) != len(criterion.Checks) || c.Diagnostic != nil {
				return nil, record.Error(ports.ErrInvalidEvidence)
			}
		} else {
			if c.State != "failed" || c.Diagnostic == nil || c.Diagnostic.Code == "" ||
				c.Diagnostic.CommandIndex != len(c.Invocations) || c.Diagnostic.ExitCode != last.ExitCode {
				return nil, record.Error(ports.ErrInvalidEvidence)
			}
			failed = append(failed, c.Criterion)
		}
		digest, err := contract.CheckReceiptDigest(b.TaskID, c.Criterion, c.State, c.Invocations)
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
			!record.Equal(d.Binding.Generation, run.Task.Generation) || !record.Equal(d.Binding.ControlEpoch, run.Task.ControlEpoch) ||
			!record.Equal(d.Binding.Node, run.Task.Node)) {
			return record.Error(ports.ErrBindingChanged)
		}
		if e := s.validateAutomaticHostCheckReceipts(ctx, tx, t, set); e != nil {
			return e
		}
		failed, e := s.validateCheckReceipts(t, set)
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
		_, e = s.event(ctx, tx, b.TaskID, b.RunID, "verification_dispatch_resolved", map[string]any{"source": "checks", "dispatch_id": set.Dispatch.ID, "passed": set.Passed, "failure": set.Failure, "check_binding": d.Binding})
		return e
	})
}

func wireVerdict(v *ports.ReviewVerdict) (string, error) {
	if v == nil {
		return "null", nil
	}
	findings := make([]map[string]string, 0, len(v.Findings))
	for _, f := range v.Findings {
		findings = append(findings, map[string]string{"id": f.ID, "severity": f.Severity, "category": f.Category, "file": f.File, "lines": f.Lines,
			"title": f.Title, "evidence": f.Evidence, "required_fix": f.RequiredFix})
	}
	d := map[string]any{"verdict": v.Verdict, "summary": v.Summary, "findings": findings, "checked_items": append([]string{}, v.CheckedItems...), "residual_risks": append([]string{}, v.Risks...)}
	if a := v.Assessments; a != nil {
		d["assessments"] = map[string]any{"requirements": map[string]string{"conclusion": a.Requirements.Conclusion, "summary": a.Requirements.Summary},
			"code_quality":     map[string]string{"conclusion": a.CodeQuality.Conclusion, "summary": a.CodeQuality.Summary},
			"missing_evidence": append([]string{}, a.MissingEvidence...)}
	}
	return record.JSON(d)
}

func decodeVerdict(doc *string) (*ports.ReviewVerdict, error) {
	if doc == nil || *doc == "null" {
		return nil, nil
	}
	d, e := record.Decode[record.Object](*doc)
	if e != nil {
		return nil, e
	}
	out := &ports.ReviewVerdict{Verdict: record.Get[string](d, "verdict"), Summary: record.Get[string](d, "summary")}
	for _, raw := range record.Get[[]json.RawMessage](d, "findings") {
		f, e := record.Decode[record.Object](string(raw))
		if e != nil {
			return nil, e
		}
		out.Findings = append(out.Findings, ports.Finding{ID: record.Get[string](f, "id"), Severity: record.Get[string](f, "severity"),
			Category: record.Get[string](f, "category"), File: record.Get[string](f, "file"), Lines: record.Get[string](f, "lines"),
			Title: record.Get[string](f, "title"), Evidence: record.Get[string](f, "evidence"), RequiredFix: record.Get[string](f, "required_fix"), Document: raw})
	}
	for _, section := range []struct {
		key string
		dst *[]string
	}{{"checked_items", &out.CheckedItems}, {"residual_risks", &out.Risks}} {
		for _, raw := range record.Get[[]json.RawMessage](d, section.key) {
			var value string
			if e = json.Unmarshal(raw, &value); e != nil {
				o, e := record.Decode[record.Object](string(raw))
				if e != nil {
					return nil, e
				}
				value = record.Get[string](o, "text")
			}
			*section.dst = append(*section.dst, value)
		}
	}
	if a := record.Get[record.Object](d, "assessments"); a != nil {
		requirements := record.Get[record.Object](a, "requirements")
		code := record.Get[record.Object](a, "code_quality")
		out.Assessments = &ports.ReviewAssessments{Requirements: ports.Assessment{Conclusion: record.Get[string](requirements, "conclusion"), Summary: record.Get[string](requirements, "summary")},
			CodeQuality: ports.Assessment{Conclusion: record.Get[string](code, "conclusion"), Summary: record.Get[string](code, "summary")}, MissingEvidence: record.Get[[]string](a, "missing_evidence")}
	}
	return out, nil
}

// Single and panel reviews both publish their final round verdict in reviews.
func (s *Local) ReworkFindings(ctx context.Context, task ports.TaskID, run ports.RunID, product ports.ProductID, config ports.SHA256) ([]ports.Finding, error) {
	var findings []ports.Finding
	err := s.read(ctx, func(tx *sql.Tx) error {
		var doc string
		err := tx.QueryRowContext(ctx, `SELECT verdict_json FROM reviews
			WHERE task_id=? AND run_id=? AND product_id=? AND reviewer_sha256=? ORDER BY id DESC LIMIT 1`,
			task, run, product, config).Scan(&doc)
		if errors.Is(err, sql.ErrNoRows) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if err != nil {
			return err
		}
		v, err := decodeVerdict(&doc)
		if err != nil {
			return err
		}
		if v == nil || v.Verdict != "request_changes" || len(v.Findings) == 0 {
			return record.Error(ports.ErrInvalidEvidence)
		}
		findings = v.Findings
		return nil
	})
	return findings, err
}

func (s *Local) SaveReview(ctx context.Context, r ports.ReviewReceipt) (out ports.ProofRef, err error) {
	b := r.Binding
	if !r.Result.OK || r.Result.Verdict == nil || b.Round < 1 || b.ConfigSHA == "" || b.Product == "" || r.Tripwire == nil ||
		r.Tripwire.State != ports.ObservationWitnessed || r.Tripwire.After == nil || r.Tripwire.Before != *r.Tripwire.After {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, _, e := s.owned(ctx, tx, b.Run, false)
		if e != nil {
			return e
		}
		if t.Reviewer == nil || t.Reviewer.Digest != b.ConfigSHA {
			return record.Error(ports.ErrBindingChanged)
		}
		doc, e := wireVerdict(r.Result.Verdict)
		if e != nil {
			return e
		}
		var id int64
		e = tx.QueryRowContext(ctx, `INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,session_id,created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?) RETURNING id`, b.Run.Task.ID, b.Run.RunID, b.Round, r.Adapter, r.Result.Verdict.Verdict, doc, b.Product, b.ConfigSHA, r.Result.SessionID, record.Now()).Scan(&id)
		if e != nil {
			return e
		}
		if b.InputSHA != "" {
			rows, e := inputs(ctx, tx, b.Run.Task.ID)
			if e != nil {
				return e
			}
			snapshot, e := s.snapshot(ctx, tx, b.Run, rows, false)
			if e != nil {
				return e
			}
			if snapshot.Digest != b.InputSHA || r.Adapter != t.Reviewer.Agent.Kind {
				return record.Error(ports.ErrBindingChanged)
			}
			facts := approvalApplicability{ReviewID: id, Product: b.Product, Base: t.Spec.Base, Config: b.ConfigSHA, Spec: t.Spec.Digest,
				Input: snapshotDocument{Revision: snapshot.Revision, Digest: snapshot.Digest}}
			if _, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "single_review_applicability", facts); e != nil {
				return e
			}
		}
		if _, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "review_result_recorded", map[string]any{
			"attempt": b.Run.Attempt, "review_id": id, "round": b.Round, "product_id": b.Product, "verdict": r.Result.Verdict.Verdict,
		}); e != nil {
			return e
		}
		out = ports.ProofRef{Source: ports.ProofReviewer, Instance: s.instance, RowID: &id, Binding: ports.ProofBinding{TaskID: b.Run.Task.ID, RunID: &b.Run.RunID, ProductID: &b.Product, ConfigSHA: &b.ConfigSHA}}
		return nil
	})
	return
}

func (s *Local) group(ctx context.Context, tx *sql.Tx, task ports.TaskID, group *int64) (*ports.ReviewGroup, error) {
	g := ports.ReviewGroup{Binding: ports.ReviewerRequestBinding{Run: ports.RunBinding{Task: ports.TaskBinding{ID: task}}}}
	var verdict *string
	var cross bool
	e := tx.QueryRowContext(ctx, `SELECT id,run_id,round,product_id,config_sha256,state,cross_review,verdict_json FROM review_groups
		WHERE task_id=? AND (? IS NULL OR id=?) ORDER BY id DESC LIMIT 1`, task, group, group).Scan(&g.ID, &g.Binding.Run.RunID, &g.Binding.Round,
		&g.Binding.Product, &g.Binding.ConfigSHA, &g.State, &cross, &verdict)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	g.Binding.GroupID = &g.ID
	g.Config.CrossReview = cross
	g.Config.Digest = g.Binding.ConfigSHA
	g.Verdict, e = decodeVerdict(verdict)
	if e != nil {
		return nil, e
	}
	g.Members, e = readRows(ctx, tx, func(row scanner) (ports.ReviewReceipt, error) {
		r := ports.ReviewReceipt{Binding: g.Binding}
		var state string
		var doc *string
		var code *ports.ErrorCode
		var started, finished *float64
		e := row.Scan(&r.Binding.MemberID, &r.Binding.Phase, &r.Binding.ConfigSHA, &state, &doc, &code, &r.Result.SessionID, &started, &finished)
		if e != nil {
			return r, e
		}
		r.Result.OK = state == "completed"
		if code != nil {
			r.Result.Code = *code
		}
		if r.Binding.Phase == ports.ReviewResponse && doc != nil {
			r.Result.Metadata = record.Document(*doc)
		} else {
			r.Result.Verdict, e = decodeVerdict(doc)
		}
		if started != nil {
			at := record.Time(*started)
			r.StartedAt = &at
		}
		if finished != nil {
			at := record.Time(*finished)
			r.FinishedAt = &at
		}
		return r, e
	}, `SELECT member_id,'initial',config_sha256,state,verdict_json,error,session_id,started_at,finished_at FROM review_members WHERE group_id=?
		UNION ALL SELECT r.member_id,'response',m.config_sha256,r.state,r.receipt_json,r.error,r.session_id,r.started_at,r.finished_at
		FROM review_responses r JOIN review_members m USING(group_id,member_id) WHERE r.group_id=?`, g.ID, g.ID)
	return &g, e
}

func (s *Local) ReadReviewGroup(ctx context.Context, task ports.TaskID, id *int64) (out *ports.ReviewGroup, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error { out, err = s.group(ctx, tx, task, id); return err })
	return
}

func (s *Local) BeginReviewGroup(ctx context.Context, g ports.ReviewGroup) (out ports.ReviewGroup, err error) {
	b := g.Binding
	if g.Config.Digest != b.ConfigSHA || len(g.Config.Members) < 2 || b.Round < 1 || b.Product == "" {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, _, e := s.owned(ctx, tx, b.Run, false)
		if e != nil {
			return e
		}
		if t.Reviewer == nil || t.Reviewer.Digest != b.ConfigSHA || t.Reviewer.CrossReview != g.Config.CrossReview ||
			len(t.Reviewer.Members) != len(g.Config.Members) {
			return record.Error(ports.ErrBindingChanged)
		}
		var pending bool
		if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND "+acpUnresolved+")", b.Run.Task.ID).Scan(&pending); e != nil {
			return e
		}
		if pending {
			return record.Error(ports.ErrCleanupBlocked)
		}
		var id int64
		e = tx.QueryRowContext(ctx, `INSERT INTO review_groups(task_id,run_id,round,product_id,product_fingerprint,config_sha256,policy,created_at,cross_review)
			VALUES(?,?,?,?,?,?,'all',?,?) RETURNING id`, b.Run.Task.ID, b.Run.RunID, b.Round, b.Product, strings.TrimPrefix(string(b.Product), "product-"), b.ConfigSHA, record.Now(), g.Config.CrossReview).Scan(&id)
		if e != nil {
			return e
		}
		for i, m := range g.Config.Members {
			doc, digest, e := s.effectiveReviewMember(t.Reviewer, i, m.ID)
			if e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO review_members(group_id,member_id,position,config_sha256,config_json) VALUES(?,?,?,?,?)`,
				id, m.ID, i, digest, doc); e != nil {
				return e
			}
			if g.Config.CrossReview {
				if _, e = tx.ExecContext(ctx, "INSERT INTO review_responses(group_id,member_id) VALUES(?,?)", id, m.ID); e != nil {
					return e
				}
			}
		}
		saved, e := s.group(ctx, tx, b.Run.Task.ID, &id)
		if e == nil {
			out = *saved
			out.Binding.Run = b.Run
		}
		return e
	})
	return
}

func (s *Local) ownedGroup(ctx context.Context, tx *sql.Tx, b ports.ReviewerRequestBinding, allowStop bool) (*ports.ReviewGroup, error) {
	if b.GroupID == nil {
		return nil, record.Error(ports.ErrUsage)
	}
	t, _, e := s.owned(ctx, tx, b.Run, allowStop)
	if e != nil {
		return nil, e
	}
	g, e := s.group(ctx, tx, b.Run.Task.ID, b.GroupID)
	if e != nil {
		return nil, e
	}
	if g == nil || g.State != "running" || g.Binding.Run.RunID != b.Run.RunID || g.Binding.Product != b.Product ||
		g.Binding.Round != b.Round || t.Reviewer == nil || t.Reviewer.Digest != g.Binding.ConfigSHA {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	return g, nil
}

func reviewTable(phase ports.ReviewPhase) (string, string, error) {
	switch phase {
	case "", ports.ReviewInitial:
		return "review_members", "verdict_json", nil
	case ports.ReviewResponse:
		return "review_responses", "receipt_json", nil
	}
	return "", "", record.Error(ports.ErrUsage)
}

func (s *Local) StartReviewMember(ctx context.Context, b ports.ReviewerRequestBinding) error {
	table, _, e := reviewTable(b.Phase)
	if e != nil {
		return e
	}
	if b.MemberID == nil {
		return record.Error(ports.ErrUsage)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		g, e := s.ownedGroup(ctx, tx, b, false)
		if e != nil {
			return e
		}
		if table == "review_responses" {
			var count int
			if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM review_members WHERE group_id=? AND state='completed'", g.ID).Scan(&count); e != nil {
				return e
			}
			if !g.Config.CrossReview || count != 2 {
				return record.Error(ports.ErrInvalidEvidence)
			}
		}
		if g.Config.CrossReview {
			var member string
			if e = tx.QueryRowContext(ctx, `SELECT m.member_id FROM review_members m JOIN `+table+` t USING(group_id,member_id)
				WHERE m.group_id=? AND t.state<>'completed' ORDER BY m.position LIMIT 1`, g.ID).Scan(&member); e != nil {
				return e
			}
			if member != *b.MemberID {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		if e = affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE "+table+" SET state='running',started_at=? WHERE group_id=? AND member_id=? AND state='pending'", record.Now(), g.ID, b.MemberID); e != nil {
			return e
		}
		_, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "review_turn_started", map[string]any{"group_id": g.ID, "round": b.Round, "member_id": b.MemberID, "review_phase": b.Phase})
		return e
	})
}

func (s *Local) SaveReviewMember(ctx context.Context, r ports.ReviewReceipt) error {
	b := r.Binding
	table, column, e := reviewTable(b.Phase)
	if e != nil {
		return e
	}
	if b.MemberID == nil {
		return record.Error(ports.ErrUsage)
	}
	if r.Result.OK && (r.Tripwire == nil || r.Tripwire.State != ports.ObservationWitnessed || r.Tripwire.After == nil || r.Tripwire.Before != *r.Tripwire.After) {
		return record.Error(ports.ErrGuardrailViolation)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		g, e := s.ownedGroup(ctx, tx, b, false)
		if e != nil {
			return e
		}
		doc, e := wireVerdict(r.Result.Verdict)
		if e != nil {
			return e
		}
		if table == "review_responses" && r.Result.OK {
			responses := make([]map[string]string, 0, len(r.Result.Responses))
			for _, reply := range r.Result.Responses {
				responses = append(responses, map[string]string{"finding_id": reply.FindingID, "disposition": reply.Disposition, "rationale": reply.Rationale})
			}
			doc, e = record.JSON(map[string]any{"responses": responses, "verdict": record.Document(doc)})
			if e != nil {
				return e
			}
		}
		state, kind := "completed", "review_turn_recorded"
		var code *ports.ErrorCode
		if !r.Result.OK {
			state, kind, code = "error", "review_turn_failed", &r.Result.Code
		}
		if e = affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE "+table+" SET state=?,"+column+"=?,error=?,session_id=?,finished_at=? WHERE group_id=? AND member_id=? AND state='running'",
			state, doc, code, r.Result.SessionID, record.Now(), g.ID, b.MemberID); e != nil {
			return e
		}
		_, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, kind, map[string]any{"group_id": g.ID, "round": b.Round, "member_id": b.MemberID, "review_phase": b.Phase})
		return e
	})
}

func (s *Local) FinishReviewGroup(ctx context.Context, f ports.GroupFinish) (out ports.ReviewGroup, err error) {
	b := f.Group.Binding
	err = s.write(ctx, func(tx *sql.Tx) error {
		g, e := s.ownedGroup(ctx, tx, b, f.AbortCode != nil)
		if e != nil {
			return e
		}
		now := record.Now()
		if f.AbortCode != nil {
			for _, table := range []string{"review_members", "review_responses"} {
				if _, e = tx.ExecContext(ctx, "UPDATE "+table+" SET state=CASE WHEN state='pending' THEN 'not_run' ELSE 'error' END,error=?,finished_at=? WHERE group_id=? AND state IN ('pending','running')",
					f.AbortCode, now, g.ID); e != nil {
					return e
				}
			}
			if e = affectedRow(tx, ctx, ports.ErrBusy, "UPDATE review_groups SET state='incomplete',error=?,finished_at=? WHERE id=? AND state='running'", f.AbortCode, now, g.ID); e != nil {
				return e
			}
			if _, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "review_group_interrupted", map[string]any{"group_id": g.ID, "round": b.Round}); e != nil {
				return e
			}
		} else {
			if g.Config.CrossReview {
				w := f.Witness
				if w == nil || w.Product.ID != g.Binding.Product || w.ExpectedTaskRevision < 1 {
					return record.Error(ports.ErrProductChanged)
				}
				var fingerprint string
				var base ports.GitOID
				var revision ports.Revision
				if e = tx.QueryRowContext(ctx, `SELECT g.product_fingerprint,t.base_commit,t.revision
					FROM review_groups g JOIN tasks t ON t.id=g.task_id WHERE g.id=?`, g.ID).
					Scan(&fingerprint, &base, &revision); e != nil {
					return e
				}
				if fingerprint == "" || string(w.Product.ID) != "product-"+fingerprint ||
					w.Product.Base != base || w.ExpectedTaskRevision != revision {
					return record.Error(ports.ErrProductChanged)
				}
			}
			var outstanding int
			if e = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM review_members WHERE group_id=? AND state<>'completed')+
				(SELECT count(*) FROM review_responses WHERE group_id=? AND state<>'completed')`, g.ID, g.ID).Scan(&outstanding); e != nil {
				return e
			}
			if outstanding != 0 {
				return record.Error(ports.ErrInvalidEvidence)
			}
			var acp bool
			if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND "+acpUnresolved+")", b.Run.Task.ID).Scan(&acp); e != nil {
				return e
			}
			if acp {
				return record.Error(ports.ErrCleanupBlocked)
			}
			doc, decision, e := s.aggregateReview(ctx, tx, *g)
			if e == nil && f.Group.Verdict != nil && f.Group.Verdict.Verdict != decision {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if e != nil {
				return e
			}
			if e = affectedRow(tx, ctx, ports.ErrBusy, "UPDATE review_groups SET state='completed',verdict_json=?,finished_at=? WHERE id=? AND state='running'", doc, now, g.ID); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,created_at)
				VALUES(?,?,?,'panel',?,?,?,?,?)`, b.Run.Task.ID, b.Run.RunID, b.Round, decision, doc, b.Product, g.Binding.ConfigSHA, now); e != nil {
				return e
			}
			if _, e = s.event(ctx, tx, b.Run.Task.ID, &b.Run.RunID, "review_result_recorded", map[string]any{
				"attempt": b.Run.Attempt, "group_id": g.ID, "round": b.Round, "product_id": b.Product, "verdict": decision,
			}); e != nil {
				return e
			}
		}
		saved, e := s.group(ctx, tx, b.Run.Task.ID, &g.ID)
		if e == nil {
			out = *saved
		}
		return e
	})
	return
}

// requireCompletionChecks proves the independently executed command
// criteria from the last attempt of this run.
func (s *Local) requireCompletionChecks(ctx context.Context, tx *sql.Tx, t taskRow, b ports.RunBinding, p *ports.Product, bound bool) error {
	command := map[string]bool{}
	for _, c := range t.Spec.Contract.Acceptance {
		if c.Kind == ports.CommandCriterion {
			command[c.ID] = true
		}
	}
	if len(command) == 0 && !bound {
		return nil
	}
	var passed bool
	var attempt ports.Attempt
	e := tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.passed'),json_extract(detail_json,'$.attempt') FROM events
		WHERE task_id=? AND run_id=? AND kind='checks_finished' ORDER BY id DESC LIMIT 1`, b.Task.ID, b.RunID).Scan(&passed, &attempt)
	if errors.Is(e, sql.ErrNoRows) {
		return record.Error(ports.ErrChecksRequired)
	}
	if e != nil {
		return e
	}
	if !passed || attempt < 1 || (b.Attempt > 0 && b.Attempt != attempt) {
		return record.Error(ports.ErrChecksRequired)
	}
	checks, e := s.checkRows(ctx, tx, "SELECT "+checkFields+",0 FROM checks c WHERE c.task_id=? AND c.run_id=? AND c.attempt=? ORDER BY c.id", b.Task.ID, b.RunID, attempt)
	if e != nil {
		return e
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
