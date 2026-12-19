package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"os"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task/publication"
)

var _ ports.GitFinalizationTx = (*Local)(nil)
var _ ports.GitPublicationFence = (*Local)(nil)
var _ ports.LocalPublicationTx = (*Local)(nil)

type hostReceipt struct {
	State         string                `json:"state"`
	Run           ports.RunID           `json:"run_id"`
	Verified      ports.RunID           `json:"verified_run_id"`
	Spec          ports.SHA256          `json:"spec_sha256"`
	Branch        string                `json:"branch"`
	Base          ports.GitOID          `json:"base_commit"`
	Product       ports.ProductID       `json:"product_id"`
	Reviewer      ports.SHA256          `json:"reviewer_sha256"`
	Expected      ports.GitOID          `json:"expected_ref,omitempty"`
	Tree          ports.GitOID          `json:"tree,omitempty"`
	Commit        ports.GitOID          `json:"candidate_commit,omitempty"`
	Published     *ports.GitOID         `json:"commit,omitempty"`
	Reason        *ports.ErrorCode      `json:"error_code,omitempty"`
	PushProtocol  bool                  `json:"push_protocol,omitempty"`
	LegacyPushRun ports.RunID           `json:"legacy_push_run_id,omitempty"`
	Landing       *ports.LandingReceipt `json:"landing,omitempty"`
	Send          *publicationSend      `json:"send,omitempty"`
}

func branchName(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") }

func (s *Local) publicationEvidence(ctx context.Context, tx *sql.Tx, t taskRow, p ports.Product, verified ports.RunID) (ports.SHA256, error) {
	if s.codec == nil || t.Worktree == nil || !hostGitEnabled(t.Spec.Document) || p.ID == "" || p.Base != t.Spec.Base || branchName(p.Branch) != branchName(t.Worktree.Ref) ||
		verified == "" || !json.Valid(p.Document) {
		return "", record.Error(ports.ErrInvalidEvidence)
	}
	block, e := blockers(ctx, tx, t.Summary.Task.ID)
	if e != nil {
		return "", e
	}
	if block != "" {
		return "", record.Error(block)
	}
	var spec struct {
		Worker struct {
			Criteria []struct {
				ID   string
				Kind string
			} `json:"acceptance"`
		} `json:"worker_contract"`
	}
	if e = json.Unmarshal(t.Spec.Document, &spec); e != nil {
		return "", record.Error(ports.ErrStateCorrupt)
	}
	var attempt ports.Attempt
	var passed bool
	task := t.Summary.Task.ID
	if e = tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.attempt'),json_extract(detail_json,'$.passed')
		FROM events WHERE task_id=? AND run_id=? AND kind='checks_finished' ORDER BY id DESC LIMIT 1`, task, verified).Scan(&attempt, &passed); e != nil {
		return "", e
	}
	if !passed || attempt < 1 {
		return "", record.Error(ports.ErrChecksRequired)
	}
	if t.Spec.CheckFiles != nil {
		if e = s.requireCompletionChecks(ctx, tx, t, ports.RunBinding{Task: t.Summary.Task, RunID: verified, Attempt: attempt}, &p, true); e != nil {
			return "", e
		}
	}
	workerRun, workerAttempt := verified, attempt
	recovery, e := readVerificationRecheck(ctx, tx, task, verified)
	if e != nil {
		return "", e
	}
	if recovery != nil {
		// A recovery run inherits worker provenance only for the candidate
		// that the worker handed to the host before its environment failed.
		if recovery.Product != p.ID || recovery.WorkerRun == "" || recovery.WorkerAttempt < 1 {
			return "", record.Error(ports.ErrInvalidEvidence)
		}
		workerRun, workerAttempt = recovery.WorkerRun, recovery.WorkerAttempt
	}
	var worker bool
	if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events started JOIN events finished ON started.task_id=finished.task_id
		AND started.run_id=finished.run_id AND started.id<finished.id
		WHERE started.task_id=? AND started.run_id=? AND started.kind='worker_started' AND finished.kind='worker_finished'
		AND json_extract(started.detail_json,'$.attempt')=? AND json_extract(finished.detail_json,'$.attempt')=?
		AND json_extract(started.detail_json,'$.dispatch_id') IS json_extract(finished.detail_json,'$.dispatch_id')
		AND (json_extract(finished.detail_json,'$.status')='completed' OR
			(json_extract(finished.detail_json,'$.status')='blocked' AND json_extract(finished.detail_json,'$.reported')=1
			AND COALESCE(json_extract(finished.detail_json,'$.exit_code'),0)=0
			AND (? OR (json_array_length(finished.detail_json,'$.acceptance_suggestions')>0 AND EXISTS(
				SELECT 1 FROM events before JOIN events after ON before.task_id=after.task_id AND before.run_id=after.run_id
				WHERE before.task_id=started.task_id AND before.run_id=started.run_id
				AND before.kind='worker_attempt_snapshot_before' AND after.kind='worker_attempt_snapshot_after'
				AND started.id<before.id AND before.id<after.id AND after.id<finished.id
				AND json_extract(before.detail_json,'$.attempt')=? AND json_extract(after.detail_json,'$.attempt')=?
				AND json_extract(before.detail_json,'$.dispatch_id')=json_extract(started.detail_json,'$.dispatch_id')
				AND json_extract(after.detail_json,'$.dispatch_id')=json_extract(started.detail_json,'$.dispatch_id')
				AND json_extract(before.detail_json,'$.snapshot.base')=?
				AND json_extract(after.detail_json,'$.snapshot.base')=?
				AND length(json_extract(before.detail_json,'$.snapshot.product_id'))=72
				AND json_extract(before.detail_json,'$.snapshot.product_id') GLOB 'product-*'
				AND substr(json_extract(before.detail_json,'$.snapshot.product_id'),9) NOT GLOB '*[^0-9a-f]*'
				AND json_extract(before.detail_json,'$.snapshot.product_id')<>json_extract(after.detail_json,'$.snapshot.product_id')
				AND json_extract(after.detail_json,'$.snapshot.product_id')=?))))))`,
		task, workerRun, workerAttempt, workerAttempt, recovery != nil, workerAttempt, workerAttempt, p.Base, p.Base, p.ID).Scan(&worker); e != nil {
		return "", e
	}
	if !worker {
		return "", record.Error(ports.ErrInvalidEvidence)
	}
	rows, e := s.checkRows(ctx, tx, "SELECT "+checkFields+",0 FROM checks c WHERE c.task_id=? AND c.run_id=? AND c.attempt=? ORDER BY c.id", task, verified, attempt)
	if e != nil {
		return "", e
	}
	expected := map[string]bool{}
	for _, c := range spec.Worker.Criteria {
		if c.Kind == "command" {
			expected[c.ID] = true
		}
	}
	if len(expected) != len(rows) {
		return "", record.Error(ports.ErrChecksRequired)
	}
	receipts := make([]string, 0, len(rows))
	for _, c := range rows {
		b := c.Proof.Binding
		if !expected[c.Criterion] || c.State != "passed" || b.Base == nil || *b.Base != p.Base || b.ProductID == nil || *b.ProductID != p.ID {
			return "", record.Error(ports.ErrChecksRequired)
		}
		delete(expected, c.Criterion)
		receipts = append(receipts, c.Proof.ReceiptID)
	}
	doc, e := record.JSON(receipts)
	if e != nil {
		return "", e
	}
	canonical, e := s.codec.CanonicalJSON(record.Document(doc))
	if e != nil {
		return "", e
	}
	if record.Digest(canonical) != p.ChecksSHA256 {
		return "", record.Error(ports.ErrInvalidEvidence)
	}
	cfg := record.Digest([]byte("null"))
	if t.Reviewer != nil {
		cfg = t.Reviewer.Digest
		var approved bool
		verdictTable, config, verdict := "reviews", "reviewer_sha256", "verdict='approve'"
		if len(t.Reviewer.Members) > 0 {
			return cfg, s.requirePanelApproval(ctx, tx, t, &p, verified, true)
		}
		e = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT run_id=? AND product_id=? AND `+config+`=? AND (`+verdict+`)
			FROM `+verdictTable+` WHERE task_id=? ORDER BY id DESC LIMIT 1),0)`, verified, p.ID, cfg, task).Scan(&approved)
		if e != nil {
			return "", e
		}
		if !approved {
			return "", record.Error(ports.ErrInvalidEvidence)
		}
	}
	return cfg, nil
}

func receiptFromProduct(p *ports.Product) (hostReceipt, error) {
	if p == nil {
		return hostReceipt{}, record.Error(ports.ErrInvalidEvidence)
	}
	fields, e := record.Decode[record.Object](string(p.Document))
	if e != nil {
		return hostReceipt{}, e
	}
	receipt := fields["host_finalization"]
	if len(receipt) == 0 || string(receipt) == "null" {
		return hostReceipt{}, record.Error(ports.ErrInvalidEvidence)
	}
	return record.Decode[hostReceipt](string(receipt))
}

func productWithReceipt(p ports.Product, h hostReceipt) (ports.Product, error) {
	var data record.Object
	if e := json.Unmarshal(p.Document, &data); e != nil || data == nil {
		return p, record.Error(ports.ErrInvalidEvidence)
	}
	if e := data.Set("host_finalization", h); e != nil {
		return p, e
	}
	doc, e := record.JSON(data)
	p.Document = record.Document(doc)
	return p, e
}

func (s *Local) publicationRun(ctx context.Context, tx *sql.Tx, b ports.RunBinding) (taskRow, ports.RunRecord, hostReceipt, error) {
	var r ports.RunRecord
	var h hostReceipt
	t, e := s.task(ctx, tx, b.Task.ID)
	if e != nil {
		return t, r, h, e
	}
	if t.Stop {
		return t, r, h, record.Error(ports.ErrStopped)
	}
	if !taskBindingMatches(t.Summary.Task, b.Task) || t.active == nil || *t.active != b.RunID || !t.present {
		return t, r, h, record.Error(ports.ErrBindingChanged)
	}
	r, e = s.run(ctx, tx, t, b.RunID)
	if e != nil {
		return t, r, h, e
	}
	if r.Child != nil || r.State != ports.RunSettled || r.Reason == nil || *r.Reason != ports.ErrHostFinalizationPending {
		return t, r, h, record.Error(ports.ErrInvalidEvidence)
	}
	if t.Origin.Kind != "cluster_host_git" {
		if r.Executor == nil || r.Executor.PID != os.Getpid() || b.Owner == "" || b.Owner != r.Binding.Owner || s.inspector == nil {
			return t, r, h, record.Error(ports.ErrBindingChanged)
		}
		current, err := s.inspector.Identify(ctx, os.Getpid())
		if err != nil || current != *r.Executor {
			return t, r, h, record.Error(ports.ErrBindingChanged)
		}
	}
	h, e = receiptFromProduct(t.Product)
	if e == nil && h.Expected == "" && h.Commit != "" {
		h.Expected = h.Base
	}
	if e == nil && (h.State != "pending" || h.Run != b.RunID || h.Spec != t.Spec.Digest || h.Product != t.Product.ID ||
		h.Base != t.Spec.Base || t.Worktree == nil || h.Branch != branchName(t.Worktree.Ref)) {
		e = record.Error(ports.ErrInvalidEvidence)
	}
	return t, r, h, e
}

func (s *Local) checkCandidate(ctx context.Context, tx *sql.Tx, c ports.GitCandidate, snap ports.InputSnapshot) (taskRow, hostReceipt, error) {
	t, _, h, e := s.publicationRun(ctx, tx, c.Run)
	if e != nil {
		return t, h, e
	}
	if c.Product.ID != h.Product || c.Product.Base != h.Base || branchName(c.Ref) != h.Branch ||
		c.Ref != "refs/heads/"+h.Branch || !contract.ValidOID(c.Expected) || c.Commit == "" || c.Tree == "" {
		return t, h, record.Error(ports.ErrBindingChanged)
	}
	cfg, e := s.publicationEvidence(ctx, tx, t, *t.Product, h.Verified)
	if e != nil {
		return t, h, e
	}
	if cfg != h.Reviewer {
		return t, h, record.Error(ports.ErrBindingChanged)
	}
	rows, e := inputs(ctx, tx, c.Run.Task.ID)
	if e != nil {
		return t, h, e
	}
	if ports.Revision(len(rows)) != snap.Revision {
		return t, h, record.Error(ports.ErrInputPending)
	}
	verified := c.Run
	verified.RunID = h.Verified
	if snap.Revision > 0 || snap.Digest != "" {
		current, e := s.snapshot(ctx, tx, verified, rows, false)
		if e != nil {
			return t, h, e
		}
		if current.Revision != snap.Revision || current.Digest != snap.Digest {
			return t, h, record.Error(ports.ErrBindingChanged)
		}
	}
	if snap.Revision > 0 && (t.Product.InputRevision == nil || *t.Product.InputRevision != snap.Revision || t.Product.InputSHA256 == nil || *t.Product.InputSHA256 != snap.Digest) {
		return t, h, record.Error(ports.ErrInvalidEvidence)
	}
	if t.Product.Tree != nil && *t.Product.Tree != c.Tree {
		return t, h, record.Error(ports.ErrBindingChanged)
	}
	return t, h, nil
}

func (s *Local) savePublication(ctx context.Context, tx *sql.Tx, t taskRow, p ports.Product, h hostReceipt) error {
	if e := affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET product_json=?,revision=revision+1,updated_at=?
		WHERE id=? AND revision=? AND active_run_id=? AND stop_requested=0`, string(p.Document), record.Now(), t.Summary.Task.ID, t.Revision, h.Run); e != nil {
		return e
	}
	_, e := s.event(ctx, tx, t.Summary.Task.ID, &h.Run, "host_git_finalization", h)
	return e
}

func (s *Local) OpenPublication(ctx context.Context, c ports.GitCandidate, i ports.InputSnapshot) (out ports.GitPublication, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, h, e := s.checkCandidate(ctx, tx, c, i)
		if e != nil {
			return e
		}
		out = ports.GitPublication{Candidate: c, State: ports.EffectUnknown}
		if h.Commit != "" {
			if h.Commit != c.Commit || h.Expected != c.Expected || h.Tree != c.Tree {
				return record.Error(ports.ErrRequestConflict)
			}
			return nil
		}
		h.Expected, h.Tree, h.Commit = c.Expected, c.Tree, c.Commit
		h.PushProtocol = t.Spec.PushEnabled()
		p, e := productWithReceipt(*t.Product, h)
		if e != nil {
			return e
		}
		if e = s.savePublication(ctx, tx, t, p, h); e != nil {
			return e
		}
		out.State = ports.EffectPrepared
		return nil
	})
	if err != nil {
		return ports.GitPublication{}, err
	}
	return
}

func (s *Local) WithPublicationFence(ctx context.Context, c ports.GitCandidate, i ports.InputSnapshot, update func(context.Context) (ports.GitPublication, error)) (out ports.GitPublication, err error) {
	if update == nil {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, h, e := s.checkCandidate(ctx, tx, c, i)
		if e != nil {
			return e
		}
		if h.Commit != c.Commit || h.Expected != c.Expected || h.Tree != c.Tree {
			return record.Error(ports.ErrBindingChanged)
		}
		if t.Origin.Kind == "cluster_host_git" && !record.ClusterFenceMatches(ctx, c.Run) {
			return record.Error(ports.ErrLeaseLost)
		}
		out, e = update(ctx)
		return e
	})
	return
}

func (s *Local) FinishPublication(ctx context.Context, p ports.GitPublication, o ports.RunOutcome) error {
	c := p.Candidate
	if c.Run.RunID != o.Run.RunID || c.Run.Task.ID != o.Run.Task.ID {
		return record.Error(ports.ErrBindingChanged)
	}
	return s.write(ctx, func(tx *sql.Tx) error { return s.finishPublication(ctx, tx, p, o) })
}

// PublishAndFinish holds the local writer across the short ref compare-and-swap
// and settlement. Only a previously committed candidate may cross this fence.
func (s *Local) PublishAndFinish(ctx context.Context, c ports.GitCandidate, o ports.RunOutcome, update func(context.Context) (ports.GitPublication, error)) (out ports.GitPublication, err error) {
	if update == nil || !samePublicationRun(c.Run, o.Run) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, h, e := s.checkCandidate(ctx, tx, c, o.ExpectedInputs)
		if e != nil {
			return e
		}
		if t.Origin.Kind == "cluster_host_git" && !record.ClusterFenceMatches(ctx, c.Run) {
			return record.Error(ports.ErrLeaseLost)
		}
		if h.Commit != c.Commit || h.Expected != c.Expected || h.Tree != c.Tree || t.Revision != o.ExpectedRevision {
			return record.Error(ports.ErrBindingChanged)
		}
		out, e = update(ctx)
		if e != nil {
			return e
		}
		if !samePublicationRun(out.Candidate.Run, c.Run) || out.Candidate.Product.ID != c.Product.ID ||
			out.Candidate.Product.Base != c.Product.Base || out.Candidate.Commit != c.Commit || out.Candidate.Expected != c.Expected || out.Candidate.Tree != c.Tree || out.Candidate.Ref != c.Ref {
			return record.Error(ports.ErrBindingChanged)
		}
		return s.finishPublication(ctx, tx, out, o)
	})
	if err != nil {
		return ports.GitPublication{}, err
	}
	return
}

func samePublicationRun(a, b ports.RunBinding) bool {
	return a.Task.ID == b.Task.ID && a.RunID == b.RunID && a.Owner == b.Owner &&
		record.Equal(a.OwnerEpoch, b.OwnerEpoch) && a.Task.Repository.Key == b.Task.Repository.Key &&
		record.Equal(a.Task.Node, b.Task.Node) && record.Equal(a.Task.ControlEpoch, b.Task.ControlEpoch)
}

func (s *Local) finishPublication(ctx context.Context, tx *sql.Tx, p ports.GitPublication, o ports.RunOutcome) error {
	c := p.Candidate
	t, h, e := s.checkCandidate(ctx, tx, c, o.ExpectedInputs)
	if e != nil {
		return e
	}
	if t.Origin.Kind == "cluster_host_git" && !record.ClusterFenceMatches(ctx, c.Run) {
		return record.Error(ports.ErrLeaseLost)
	}
	if h.Commit != c.Commit || h.Expected != c.Expected || h.Tree != c.Tree {
		return record.Error(ports.ErrBindingChanged)
	}
	if o.ExpectedRevision != t.Revision {
		return record.Error(ports.ErrBusy)
	}
	var previousSendRun ports.RunID
	if h.Send != nil && !h.Send.Settled {
		if t.Origin.Kind == "cluster_host_git" {
			lease, ok := record.ClusterPublicationLease(ctx, c.Run)
			if !ok || !h.Send.acceptsLease(&lease) {
				return record.Error(ports.ErrLeaseLost)
			}
		}
		result, e := decidePushResult(t, h, c, o.ExpectedInputs, p.Landing)
		if e != nil {
			return e
		}
		if result.Send == publication.Rejected || result.Send == publication.NotSent {
			code := ports.ErrHostPushFailed
			if result.Rejection == publication.NonFastForward || result.Rejection == publication.FetchFirst {
				code = ports.ErrLandingRepairRequired
			}
			p.State, p.Reason = ports.EffectRejected, &code
		} else if p.State != ports.EffectApplied {
			return record.Error(ports.ErrInvalidEvidence)
		}
		h.Send.Settled = true
		previousSendRun = h.Send.Push.Run
	}
	state := "blocked"
	switch p.State {
	case ports.EffectApplied:
		if p.RefHead == nil || *p.RefHead != c.Commit || p.Reason != nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		state = "completed"
		h.State, h.Published = "completed", p.RefHead
	case ports.EffectRejected:
		if p.Reason == nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		h.State, h.Reason = "blocked", p.Reason
		if *p.Reason == ports.ErrLandingRepairRequired {
			next := "Run the configured worker against the updated Git target and verify the repaired product."
			o.NextStep = &next
		}
	default:
		return record.Error(ports.ErrRequestUnresolved)
	}
	h.Landing = p.Landing
	saved, e := productWithReceipt(*t.Product, h)
	if e != nil {
		return e
	}
	// Publication may preserve only the previously settled result, never an
	// incoming stage's display evidence.
	var incoming map[string]json.RawMessage
	if json.Unmarshal(o.Stage, &incoming) == nil && incoming != nil {
		delete(incoming, "execution_result")
		if raw, err := json.Marshal(incoming); err == nil {
			o.Stage = raw
		}
	}
	// SQLite task rows omit Node. A cluster publication's PG fence binds
	// candidate.run.task.node independently of the display result.
	resultNode := t.Summary.Task.Node
	if resultNode == nil && t.Origin.Kind == "cluster_host_git" && record.ClusterFenceMatches(ctx, c.Run) {
		resultNode = c.Run.Task.Node
	}
	nodeMatches := record.Equal(t.Summary.Task.Node, c.Run.Task.Node) || t.Summary.Task.Node == nil
	// Preserve only the original settlement's evidence for this exact publication.
	if t.stage != nil && t.active != nil && *t.active == c.Run.RunID {
		var old struct {
			Run    ports.RunID            `json:"run_id"`
			Turn   ports.Attempt          `json:"turn"`
			Result *ports.ExecutionResult `json:"execution_result"`
		}
		if json.Unmarshal([]byte(*t.stage), &old) == nil && old.Run == c.Run.RunID && old.Result != nil {
			r := old.Result
			if r.TaskID == t.Summary.Task.ID && r.RunID == c.Run.RunID && r.ProductID == c.Product.ID && r.Attempt == old.Turn && r.Attempt > 0 && record.Equal(r.Generation, t.Summary.Task.Generation) && nodeMatches && (resultNode == nil && r.NodeInstance == "" || resultNode != nil && r.NodeInstance == resultNode.Instance) {
				var stage map[string]any
				if json.Unmarshal(o.Stage, &stage) != nil || stage == nil {
					stage = map[string]any{}
				}
				stage["run_id"], stage["turn"] = old.Run, old.Turn
				if base, err := json.Marshal(stage); err == nil {
					o.Stage = task.WithExecutionResult(base, *r)
				}
			}
		}
	}
	now := record.Now()
	if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET status=?,reason=?,stage_json=?,next_step=?,product_json=?,revision=revision+1,updated_at=?
			WHERE id=? AND revision=? AND stop_requested=0`, state, p.Reason, record.Value(o.Stage), o.NextStep, string(saved.Document), now, t.Summary.Task.ID, t.Revision); e != nil {
		return e
	}
	if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE runs SET outcome=?,error_code=?,settled_at=? WHERE id=? AND phase='settled' AND error_code=?`,
		state, p.Reason, now, c.Run.RunID, ports.ErrHostFinalizationPending); e != nil {
		return e
	}
	if previousSendRun != "" && previousSendRun != c.Run.RunID {
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE runs SET outcome=?,error_code=?,settled_at=?
            WHERE id=? AND task_id=? AND phase='settled' AND error_code=?`,
			state, p.Reason, now, previousSendRun, t.Summary.Task.ID, ports.ErrHostFinalizationPending); e != nil {
			return e
		}
	}
	if _, e = s.event(ctx, tx, t.Summary.Task.ID, &h.Run, "host_git_finalization", h); e != nil {
		return e
	}
	if e = s.markBoardPhase(ctx, tx, t.Summary.Task.ID); e != nil {
		return e
	}
	if o.Notify != nil && state == "completed" {
		if o.Notify.TaskID != t.Summary.Task.ID {
			return record.Error(ports.ErrBindingChanged)
		}
		return insertNotice(ctx, tx, *o.Notify)
	}
	return nil
}
