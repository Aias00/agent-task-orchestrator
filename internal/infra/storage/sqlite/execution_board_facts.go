package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type boardLocalRow struct {
	taskRow
	unboundRetry bool
	run          *ports.ExecutionRunObservation
	settled      bool
	runs         int
	starts       *int
	manifest     boardManifest
	sample       boardSample
	phase        record.BoardPhase
	questions    []ports.Question
	check        boardCheck
	checkValid   bool
	review       boardReview
	updated      time.Time
	hostCheck    *ports.HostCheckGuidance
	intervention *ports.InterventionNotice
}

type boardManifest struct {
	Parent     ports.TaskID     `json:"parent_task_id"`
	Name       string           `json:"child_name"`
	Generation ports.Generation `json:"generation"`
	Input      ports.SHA256     `json:"input_digest"`
}

type boardSample struct {
	run       *ports.RunID
	revision  *ports.Revision
	sampled   *float64
	failed    bool
	diffError *string
	detail    string
}

type boardSampleDetails struct {
	MetricVersion int                      `json:"metric_version"`
	Instance      ports.InstanceID         `json:"source_instance"`
	Generation    *ports.Generation        `json:"generation"`
	Execution     string                   `json:"execution"`
	Owner         ports.ProcessDisposition `json:"owner_disposition"`
	Child         ports.ProcessDisposition `json:"child_disposition"`
	SampleError   *string                  `json:"sample_error"`
	SampleMissing bool                     `json:"sample_unavailable"`
	StallReady    bool                     `json:"stall_ready"`
	Interval      float64                  `json:"interval_seconds"`
}

func (s boardSample) bound(instance ports.InstanceID, run *ports.RunID, generation *ports.Generation, revision ports.Revision) (d boardSampleDetails, ok bool) {
	if json.Unmarshal([]byte(s.detail), &d) != nil {
		return boardSampleDetails{}, false
	}
	return d, !s.failed && d.SampleError == nil && !d.SampleMissing && instance != "" && d.Instance == instance &&
		record.Equal(s.run, run) && record.Equal(d.Generation, generation) && s.revision != nil && *s.revision == revision
}

func (s boardSample) diffUnavailable() bool {
	return s.diffError != nil && *s.diffError == "DIFF_UNAVAILABLE"
}

func boardSampleCurrent(now, at time.Time, settled bool) bool {
	return !now.Before(at) && (settled || now.Sub(at) <= ports.WorkerActivityTTL)
}

func (d boardSampleDetails) activity(running, settled bool) (string, *bool) {
	if d.Execution == "exited" && (settled || d.Owner == ports.ProcessAbsent ||
		d.Owner == ports.ProcessExited || d.Owner == ports.ProcessOther) {
		return d.Execution, new(false)
	}
	if !running || d.Owner != ports.ProcessLive ||
		(d.Execution != "quiet" && d.Execution != "progressing" && d.Execution != "active") {
		return "", nil
	}
	switch d.Child {
	case ports.ProcessLive:
		return d.Execution, new(true)
	case ports.ProcessAbsent, ports.ProcessExited, ports.ProcessOther:
		return d.Execution, new(false)
	case "":
		// Pre-metric watchdog records use the live owner as their worker witness.
		if d.MetricVersion == 0 {
			return d.Execution, new(true)
		}
	}
	return d.Execution, nil
}

type boardCheck struct {
	At      float64       `json:"at"`
	Event   ports.EventID `json:"event"`
	Receipt struct {
		Passed   bool            `json:"passed"`
		Attempt  ports.Attempt   `json:"attempt"`
		Product  ports.ProductID `json:"product_id"`
		Input    ports.SHA256    `json:"input_sha256"`
		Revision *ports.Revision `json:"input_revision"`
		Dispatch ports.EventID   `json:"dispatch_id"`
		Binding  *checkBindingV1 `json:"check_binding"`
	} `json:"receipt"`
	LastDispatch ports.EventID `json:"last_dispatch"`
	Rows         []struct {
		Criterion string          `json:"criterion"`
		State     string          `json:"state"`
		Receipt   string          `json:"receipt"`
		Base      ports.GitOID    `json:"base"`
		Product   ports.ProductID `json:"product"`
	} `json:"rows"`
	Input snapshotDocument `json:"input"`
}

type boardReview struct {
	Product       ports.ProductID        `json:"product"`
	Config        ports.SHA256           `json:"config"`
	Verdict       string                 `json:"verdict"`
	Adapter       ports.ProviderKind     `json:"adapter"`
	At            float64                `json:"at"`
	Applicability *approvalApplicability `json:"applicability"`
	Input         snapshotDocument       `json:"input"`
	panelApproved bool
}

const boardLocalOrigins = "origin_kind NOT IN ('cluster','cluster_host_git','cluster_workflow','workflow')"

const boardSampleColumns = "w.run_id,w.revision,w.sampled_at,w.sample_error IS NOT NULL,w.diff_error,COALESCE(w.metrics_json,'{}')"

// A dispatch may be canceled after worker_started and before the adapter
// starts. Count the process witness once per dispatch when it is available.
const boardWorkerStartsSQL = `(SELECT CASE WHEN EXISTS(SELECT 1 FROM events
	WHERE task_id=t.id AND kind='worker_started' AND json_extract(detail_json,'$.dispatch_id') IS NULL)
	THEN NULL ELSE count(DISTINCT json_extract(detail_json,'$.dispatch_id')) END
	FROM events WHERE task_id=t.id AND kind='worker_process_observed')`

const boardInputSQL = `(SELECT detail_json FROM events WHERE task_id=t.id AND run_id=r.id AND kind='task_input_snapshot' ORDER BY id DESC LIMIT 1)`

const boardCheckSQL = `
	(SELECT json_object('event',e.id,'at',e.created_at,'receipt',json(e.detail_json),
		'last_dispatch',(SELECT id FROM events WHERE task_id=t.id AND run_id=r.id AND kind='verification_dispatch_open'
			AND json_extract(detail_json,'$.source')='checks' ORDER BY id DESC LIMIT 1),
		'rows',json((SELECT json_group_array(json_object('criterion',criterion_id,'state',state,'receipt',receipt_id,'base',base_commit,'product',product_id) ORDER BY id)
			FROM checks WHERE task_id=t.id AND run_id=r.id AND attempt=json_extract(e.detail_json,'$.attempt'))),
		'input',json(` + boardInputSQL + `))
		FROM events e WHERE e.task_id=t.id AND e.run_id=r.id AND e.kind='checks_finished' ORDER BY e.id DESC LIMIT 1)`

const boardReviewSQL = `
	(SELECT json_object('product',v.product_id,'config',v.reviewer_sha256,'verdict',v.verdict,'adapter',v.reviewer_kind,'at',v.created_at,
		'input',json(` + boardInputSQL + `),
		'applicability',json((SELECT detail_json FROM events WHERE task_id=t.id AND run_id=r.id AND kind='single_review_applicability'
			AND json_extract(detail_json,'$.review_id')=v.id ORDER BY id DESC LIMIT 1)))
		FROM reviews v WHERE v.task_id=t.id AND v.run_id=r.id ORDER BY v.id DESC LIMIT 1)`

// These scalar lookups use the existing task, run and event indexes. Only
// current-run arguments and receipt bindings enter the projection query.
const boardMetadataSQL = `SELECT t.id,
	(SELECT count(*) FROM runs WHERE task_id=t.id),
	` + boardWorkerStartsSQL + `,
	r.phase,r.kind,r.settled_at,
	(SELECT detail_json FROM events WHERE task_id=t.id AND run_id=r.id AND kind='run_prepared' ORDER BY id DESC LIMIT 1),
	(SELECT detail_json FROM events WHERE task_id=t.id AND kind='dependency_manifest'
		AND json_extract(detail_json,'$.version')=1 AND json_extract(detail_json,'$.producer') IN ('parent_admission','parent_readmission')
		AND json_extract(detail_json,'$.worktree')=t.worktree_path AND json_extract(detail_json,'$.spec_sha256')=t.spec_sha256
		AND json_extract(detail_json,'$.repo_root')=t.repo_root AND json_extract(detail_json,'$.repo_key')=t.repo_key
		ORDER BY id DESC LIMIT 1),
	` + boardSampleColumns + `,
	(SELECT detail_json FROM events WHERE task_id=t.id AND kind='execution_board_phase' ORDER BY id DESC LIMIT 1),
	` + boardCheckSQL + `,` + boardReviewSQL + `,
	(SELECT created_at FROM events WHERE task_id=t.id AND run_id=r.id AND kind IN
		('checks_finished','verification_dispatch_open','single_review_applicability','task_input_snapshot') ORDER BY id DESC LIMIT 1),
	EXISTS(SELECT 1 FROM events WHERE task_id=t.id AND kind='host_check_handoff_opened')
	FROM tasks t LEFT JOIN runs r ON r.id=t.active_run_id AND r.task_id=t.id
	LEFT JOIN watchdog_state w ON w.task_id=t.id WHERE t.` + boardLocalOrigins

func (s *Local) boardRows(ctx context.Context) (out map[ports.TaskID]boardLocalRow, err error) {
	out = map[ports.TaskID]boardLocalRow{}
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err := readRows(ctx, tx, s.scanTask, "SELECT "+taskColumns+" FROM tasks WHERE "+boardLocalOrigins)
		if err != nil {
			return err
		}
		for _, row := range rows {
			out[row.Summary.Task.ID] = boardLocalRow{taskRow: row}
		}
		metadata, err := tx.QueryContext(ctx, boardMetadataSQL)
		if err != nil {
			return err
		}
		defer metadata.Close()
		var handoffs, panels []ports.TaskID
		for metadata.Next() {
			var id ports.TaskID
			var runs int
			var starts *int
			var hasHandoff bool
			var phase *ports.RunState
			var kind *ports.RunKind
			var settled, changed *float64
			var prepared, manifest, anchor, check, review *string
			var sample boardSample
			if err := metadata.Scan(&id, &runs, &starts, &phase, &kind, &settled, &prepared, &manifest, &sample.run,
				&sample.revision, &sample.sampled, &sample.failed, &sample.diffError, &sample.detail, &anchor, &check, &review, &changed, &hasHandoff); err != nil {
				return err
			}
			if hasHandoff {
				handoffs = append(handoffs, id)
			}
			row := out[id]
			row.runs, row.starts, row.sample = runs, starts, sample
			row.updated = row.Summary.Updated
			if at := boardTime(changed); at != nil && at.After(row.updated) {
				row.updated = *at
			}
			for _, pair := range []struct {
				raw *string
				dst any
			}{{manifest, &row.manifest}, {anchor, &row.phase}, {check, &row.check}, {review, &row.review}} {
				if pair.raw != nil && json.Unmarshal([]byte(*pair.raw), pair.dst) != nil {
					return record.Error(ports.ErrStateCorrupt)
				}
			}
			if at := boardTime(&row.review.At); at != nil && at.After(row.updated) {
				row.updated = *at
			}
			if row.Reviewer != nil && len(row.Reviewer.Members) > 0 && row.review.Adapter == "panel" {
				panels = append(panels, id)
			}
			if phase != nil {
				run := ports.RunRecord{Binding: ports.RunBinding{Task: row.Summary.Task, RunID: *row.active},
					Kind: *kind, State: *phase, FinishedAt: boardTime(settled), Stop: row.Stop}
				if row.stage != nil && (record.Equal(row.phase.StageRun, row.active) || row.hasBoardFinalizationStage(*phase)) {
					run.Stage = record.Document(*row.stage)
				}
				if err := applyRunPreparation(&run, prepared); err != nil {
					return err
				}
				row.run = execution.ObserveExecutionRun(run, true)
				row.settled = *phase == ports.RunSettled
			}
			out[id] = row
		}
		if err := metadata.Err(); err != nil {
			return err
		}
		if err := metadata.Close(); err != nil {
			return err
		}
		now := time.Now()
		for id, row := range out {
			// A host retry uses a different decision run from its product.
			// Check the independent verification ledger in this same snapshot.
			if resultReady(row.taskRow) && row.Product != nil && *row.active != row.Product.Run.RunID && task.HasManualCriteria(row.Spec) {
				current, err := s.standaloneDecisionCurrent(ctx, tx, row.taskRow)
				if err != nil {
					return err
				}
				row.unboundRetry = !current
			}
			if row.Spec.CheckFiles != nil && row.active != nil && row.check.Event != 0 && row.check.Receipt.Passed {
				batch, err := s.readProtectedCheckBatch(ctx, tx, row.Spec, id, *row.active, row.check.Event)
				if err != nil {
					return err
				}
				row.checkValid = batch != nil && batch.result.Passed
				out[id] = row
			}
			var generation *ports.Generation
			if row.manifest.Parent != "" {
				generation = &row.manifest.Generation
			}
			if row.Summary.State == "running" {
				sample, bound := row.sample.bound(s.instance, row.active, generation, row.Revision)
				if !bound || !sample.StallReady {
					continue
				}
			}
			row.intervention, err = readIntervention(ctx, tx, row.taskRow, generation, now)
			if err != nil {
				return err
			}
			out[id] = row
		}
		for _, id := range panels {
			row := out[id]
			if err := s.verifyBoardPanel(ctx, tx, &row); err != nil {
				return err
			}
			out[id] = row
		}
		for _, id := range handoffs {
			row := out[id]
			row.hostCheck, err = s.boardHostCheck(ctx, tx, row.taskRow, row.active)
			if err != nil {
				return err
			}
			if g := row.hostCheck; g != nil && g.ProgressAt != nil && g.ProgressAt.After(row.updated) {
				row.updated = *g.ProgressAt
			}
			out[id] = row
		}
		questions, err := readRows(ctx, tx, scanBoardQuestion, "SELECT "+boardQuestionFields+`
			FROM questions WHERE state='open' AND task_id IN (SELECT id FROM tasks WHERE `+boardLocalOrigins+") ORDER BY id")
		if err != nil {
			return err
		}
		for _, q := range questions {
			row := out[q.TaskID]
			row.questions = append(row.questions, q)
			out[q.TaskID] = row
		}
		return nil
	})
	return
}

const boardQuestionFields = `id,task_id,kind,created_at,question,reason,
	(SELECT e.run_id FROM events e WHERE e.task_id=questions.task_id
		AND e.kind='question_opened' AND json_extract(e.detail_json,'$.request_id')=questions.id ORDER BY e.id DESC LIMIT 1),
	(SELECT json_extract(e.detail_json,'$.occurrence') FROM events e WHERE e.task_id=questions.task_id
		AND e.kind='question_opened' AND json_extract(e.detail_json,'$.request_id')=questions.id ORDER BY e.id DESC LIMIT 1)`

func scanBoardQuestion(row scanner) (q ports.Question, err error) {
	var at float64
	var occurrence *string
	if err = row.Scan(&q.ID, &q.TaskID, &q.Kind, &at, &q.Text, &q.Reason, &q.RunID, &occurrence); err != nil {
		return
	}
	q.OpenedAt = record.Time(at)
	if occurrence != nil {
		// A missing or historically malformed occurrence cannot authorize an answer.
		_ = json.Unmarshal([]byte(*occurrence), &q.Occurrence)
	}
	return
}

func boardTime(value *float64) *time.Time {
	if value == nil || *value <= 0 {
		return nil
	}
	t := record.Time(*value)
	return &t
}

func boardGap(f *ports.ExecutionPhaseFacts, instance ports.InstanceID, at *time.Time, code string) {
	f.MissingSources = append(f.MissingSources, ports.ActionItemGap{
		Source: "local", TaskID: f.TaskID, SourceInstance: instance, ObservedAt: at, Code: code,
	})
}

func (r boardLocalRow) belongsToMember(b ports.TaskBinding) bool {
	return r.Origin.Kind == "child_task" && b.ParentID != nil && r.manifest.Parent == *b.ParentID &&
		r.manifest.Name == b.ChildName && r.Summary.Task.Repository.Root == b.Repository.Root &&
		r.Summary.Task.Repository.Key == b.Repository.Key
}

func (r boardLocalRow) matchesMember(ch ports.ChildSnapshot) bool {
	return r.belongsToMember(ch.Task) && r.manifest.Generation == ch.Generation && ch.Manifest != nil &&
		r.manifest.Input == ch.Manifest.Digest && record.Equal(r.active, ch.RunID)
}

// Receipt applicability follows the current product binding. A verified
// product can remain bound even when new input blocks settlement.
func boardBoundProduct(t taskRow, run *ports.RunID) *ports.Product {
	p := t.Product
	if p == nil || run == nil || !record.Equal(run, t.active) ||
		p.Run.RunID != *run || p.Base != t.Spec.Base || !contract.ValidProduct(p.ID) {
		return nil
	}
	return p
}

func (r boardLocalRow) apply(instance ports.InstanceID, now time.Time, f *ports.ExecutionPhaseFacts) {
	if f.Kind == ports.StandaloneTask && r.unboundRetry {
		f.ManualPending, f.ManualUnverified = nil, true
	}
	f.Title = boardTitle(r.Spec.Contract.Objective)
	f.HostCheck = r.hostCheck
	if r.settled && !r.Stop && r.Summary.State == "blocked" && r.stage != nil &&
		r.Summary.Blocker != nil && *r.Summary.Blocker == f.RawReason && record.Equal(r.active, f.RunID) {
		f.NoticeEvidence = notice.Settled(record.Document(*r.stage), f.RunID, f.RawReason)
	}
	if n := r.intervention; n != nil && record.Equal(n.RunID, f.RunID) && record.Equal(n.Generation, f.Generation) {
		f.Intervention = n
	}
	if r.run != nil {
		run := *r.run
		run.Generation = f.Generation
		f.Run = &run
	} else if f.RunID != nil {
		boardGap(f, "", nil, "run_unavailable")
	}
	if p := boardBoundProduct(r.taskRow, f.RunID); p != nil && f.ProductID == "" {
		f.ProductID = p.ID
		if f.Kind != ports.StandaloneTask && r.manifest.Input != "" {
			f.InputSHA = r.manifest.Input
		}
	}
	f.Technical = execution.ExecutionTechnicalContract(r.Spec)
	f.Technical.ReviewerConfigured = r.Reviewer != nil
	r.applyChecks(f)
	r.applyReview(f)
	r.applySample(instance, now, f)
	r.applyQuestions(instance, f)
	applyBoardPhase(r.phase, f)
	if f.PhaseSince == nil && execution.ProjectExecutionPhase(f.TaskID, *f).DisplayPhase == ports.PhaseAwaitingParentReceipt {
		f.PhaseSince = f.ChecksPassedAt
		if f.Technical.ReviewPassed != nil {
			if at := boardTime(&r.review.At); at != nil && (f.PhaseSince == nil || at.After(*f.PhaseSince)) {
				f.PhaseSince = at
			}
		}
	}
}

func (r boardLocalRow) applyReview(f *ports.ExecutionPhaseFacts) {
	v := r.review
	if r.Reviewer == nil || v.Config != r.Reviewer.Digest || v.Product == "" || v.Product != f.ProductID || v.Verdict != "approve" {
		return
	}
	if len(r.Reviewer.Members) > 0 {
		if !v.panelApproved {
			return
		}
	} else {
		a := v.Applicability
		if v.Adapter != r.Reviewer.Agent.Kind || a == nil || a.Config != v.Config || a.Spec != r.Spec.Digest ||
			a.Product != v.Product || a.Base != r.Spec.Base || !contract.ValidSHA(a.Input.Digest) ||
			a.Input.Digest != v.Input.Digest || a.Input.Revision != v.Input.Revision {
			return
		}
		if p := r.Product; p != nil && p.ID == v.Product &&
			(p.InputSHA256 != nil && *p.InputSHA256 != a.Input.Digest || p.InputRevision != nil && *p.InputRevision != a.Input.Revision) {
			return
		}
		if f.Technical.Checks != nil && (r.check.Receipt.Input != a.Input.Digest || *r.check.Receipt.Revision != a.Input.Revision) {
			return
		}
	}
	binding := f.ExecutionProductBinding
	f.Technical.ReviewPassed = &binding
}

func (s *Local) verifyBoardPanel(ctx context.Context, tx *sql.Tx, r *boardLocalRow) error {
	v := &r.review
	if r.active == nil || r.Reviewer == nil || len(r.Reviewer.Members) == 0 || v.Adapter != "panel" ||
		v.Verdict != "approve" || v.Config != r.Reviewer.Digest || !contract.ValidProduct(v.Product) {
		return nil
	}
	err := s.requirePanelApproval(ctx, tx, r.taskRow, &ports.Product{ID: v.Product}, *r.active, true)
	if record.Is(err, ports.ErrInvalidEvidence) {
		return nil
	}
	v.panelApproved = err == nil
	return err
}

func (r boardLocalRow) applyChecks(f *ports.ExecutionPhaseFacts) {
	c := r.check
	receipt := c.Receipt
	at := boardTime(&c.At)
	if r.Spec.CheckFiles != nil && !r.checkValid || f.RunID == nil || c.Event == 0 || at == nil || !receipt.Passed || receipt.Attempt < 1 || receipt.Dispatch == 0 ||
		receipt.Dispatch != c.LastDispatch || !contract.ValidProduct(receipt.Product) ||
		!contract.ValidSHA(receipt.Input) || receipt.Input != c.Input.Digest ||
		receipt.Revision == nil || *receipt.Revision != c.Input.Revision ||
		!record.Equal(c.Input.Generation, f.Generation) ||
		receipt.Binding != nil && (receipt.Binding.Spec != r.Spec.Digest || !record.Equal(receipt.Binding.Generation, f.Generation)) ||
		f.ProductID != "" && f.ProductID != receipt.Product {
		return
	}
	if f.ProductID == "" && (f.Run == nil || !f.Run.Active || f.Run.Stage != "verify" && f.Run.Stage != "review") {
		return
	}
	required := f.Technical.CommandCriteria
	if len(c.Rows) != len(required) {
		return
	}
	passed, ids := make([]string, 0, len(required)), make([]string, 0, len(required))
	for _, check := range c.Rows {
		if check.Product != receipt.Product || check.Base != r.Spec.Base || check.State != "passed" || check.Receipt == "" ||
			!slices.Contains(required, check.Criterion) || slices.Contains(passed, check.Criterion) {
			return
		}
		passed, ids = append(passed, check.Criterion), append(ids, check.Receipt)
	}
	legacyManualBinding := false
	if p := r.Product; p != nil && p.ID == receipt.Product && p.Run.RunID == *f.RunID {
		// A recheck can retain the producing attempt of an earlier run.
		producedHere := p.ProducingRun == "" || p.ProducingRun == *f.RunID
		if p.Base != r.Spec.Base || producedHere && p.ProducingAttempt > 0 && p.ProducingAttempt != receipt.Attempt ||
			p.InputSHA256 != nil && *p.InputSHA256 != receipt.Input || p.InputRevision != nil && *p.InputRevision != *receipt.Revision {
			return
		}
		digest, err := contract.ProductChecksDigest(ids)
		if err != nil || digest != p.ChecksSHA256 {
			// Legacy tasks awaiting manual acceptance can recover their input
			// binding from the receipt without claiming verified product checks.
			legacyManualBinding = p.ChecksSHA256 == "" && p.InputSHA256 == nil && p.InputRevision == nil &&
				f.Kind == ports.StandaloneTask && f.ManualPending != nil
			if !legacyManualBinding {
				return
			}
		}
	}
	if f.ProductID == "" {
		f.ProductID = receipt.Product
	}
	if f.InputSHA == "" {
		f.InputSHA = receipt.Input
		if f.Kind != ports.StandaloneTask {
			f.InputSHA = r.manifest.Input
		}
		if f.InputSHA != "" {
			if f.ManualPending != nil && f.ManualPending.ProductID == f.ProductID && f.ManualPending.InputSHA == "" {
				f.ManualPending.InputSHA = f.InputSHA
			}
			if f.ParentCheckpoint != nil && f.ParentCheckpoint.Passed != nil &&
				f.ParentCheckpoint.Passed.ProductID == f.ProductID && f.ParentCheckpoint.Passed.InputSHA == "" {
				f.ParentCheckpoint.Passed.InputSHA = f.InputSHA
			}
		}
	}
	if legacyManualBinding {
		return
	}
	f.Technical.Checks = &ports.ExecutionCheckEvidence{Binding: f.ExecutionProductBinding, PassedCriteria: passed}
	f.ChecksPassedAt = at
}

func (r boardLocalRow) applySample(instance ports.InstanceID, now time.Time, f *ports.ExecutionPhaseFacts) {
	s := r.sample
	at := boardTime(s.sampled)
	if at == nil {
		if f.RunID != nil {
			boardGap(f, "", nil, "observation_unavailable")
		}
		return
	}
	details, bound := s.bound(instance, f.RunID, f.Generation, r.Revision)
	f.LastObservedAt = at
	if !bound {
		boardGap(f, details.Instance, at, "observation_unavailable")
		return
	}
	var activity string
	var worker *bool
	exitUnsettled := false
	if f.Run != nil && !at.After(now) {
		activity, worker = details.activity(f.Run.Active, r.settled)
		exitUnsettled = activity == "exited" && f.Run.Active
		if exitUnsettled {
			// Telemetry expiry hides worker activity. The bound exit still
			// prevents the unsettled ledger row from projecting a live run.
			f.Run.Active = false
		}
	}
	if !boardSampleCurrent(now, *at, r.settled) {
		boardGap(f, details.Instance, at, "observation_stale")
		return
	}
	if s.diffUnavailable() {
		boardGap(f, details.Instance, at, "diff_unavailable")
	}
	if activity != "" {
		f.Activity, f.ActiveWorker, f.ActiveWorkerAt = activity, worker, at
		if exitUnsettled {
			boardGap(f, details.Instance, at, "worker_exit_unsettled")
		}
		return
	}
	boardGap(f, details.Instance, at, "active_worker_unavailable")
}

func (r boardLocalRow) applyQuestions(instance ports.InstanceID, f *ports.ExecutionPhaseFacts) {
	if f.StopRequested || f.StopSettled || r.Stop || slices.Contains([]ports.TaskState{"stopped", "cancelled", "passed", "completed", "awaiting_acceptance", "invalidated", "invalidating", "resetting"}, f.RawStatus) ||
		r.Summary.State == "completed" || r.Summary.State == "stopped" {
		return
	}
	for _, q := range r.questions {
		if !record.Equal(q.RunID, f.RunID) {
			boardGap(f, instance, &q.OpenedAt, "question_binding_unavailable")
			continue
		}
		binding := r.Summary.Task
		binding.ParentID, binding.Generation = nil, f.Generation
		obs := ports.ActionObservation{RunID: q.RunID, Generation: f.Generation, ObservedAt: &q.OpenedAt, SourceSeq: &r.Revision}
		if q.Kind == ports.ReviewBudgetQuestion {
			obs.ReviewBudgetID = q.ID
		}
		task.ObserveActionQuestion(&obs, q.ID, q.Occurrence, q.TaskID, f.TaskID)
		base := task.ActionItemBase(binding, binding.Repository.Alias, binding.Node, obs, "current")
		base.SourceInstance = instance
		items := task.AppendActionItems(nil, base, obs, false, false, "")
		if len(items) == 0 {
			boardGap(f, instance, &q.OpenedAt, "question_occurrence_unavailable")
		}
		for _, item := range items {
			f.Questions = append(f.Questions, ports.ExecutionQuestion{Item: item, Topic: notice.DecisionTopic(q)})
		}
	}
	if f.RawStatus == "waiting_input" && len(f.Questions) == 0 {
		boardGap(f, instance, f.LastObservedAt, "question_refs_unavailable")
	}
}

func (s *Local) markBoardPhase(ctx context.Context, tx *sql.Tx, id ports.TaskID) error {
	return s.saveBoardPhase(ctx, tx, id, false)
}

func (t taskRow) hasBoardFinalizationStage(phase ports.RunState) bool {
	// Settlement writes the stage and blocker together on the current task.
	return phase == ports.RunSettled && t.Summary.State == "blocked" && t.Summary.Blocker != nil &&
		*t.Summary.Blocker == ports.ErrHostFinalizationPending && t.stage != nil &&
		boardStage(record.Document(*t.stage)) == "host_finalization"
}

func (s *Local) saveBoardPhase(ctx context.Context, tx *sql.Tx, id ports.TaskID, stageSaved bool) error {
	t, err := s.task(ctx, tx, id)
	if err != nil {
		return err
	}
	switch t.Origin.Kind {
	case "cluster", "cluster_host_git", "cluster_workflow", "workflow":
		return nil
	}
	var raw string
	var prior record.BoardPhase
	err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND kind='execution_board_phase' ORDER BY id DESC LIMIT 1`, id).Scan(&raw)
	if err == nil {
		prior, err = record.Decode[record.BoardPhase](raw)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	binding, err := watchdogBinding(ctx, tx, t)
	if err != nil {
		return err
	}
	t.Summary.Task = binding
	if t.Product != nil {
		t.Product.Run.Task = binding
	}
	f := execution.StandaloneExecutionPhaseFacts(t.TaskRecord, t.active)
	f.DependenciesReady = true
	var stageRun *ports.RunID
	if stageSaved || record.Equal(prior.StageRun, t.active) {
		stageRun = t.active
	}
	if t.active != nil {
		r, err := s.run(ctx, tx, t, *t.active)
		if err != nil {
			return err
		}
		if t.hasBoardFinalizationStage(r.State) {
			stageRun = t.active
		} else if stageRun == nil {
			r.Stage = nil
		}
		f.Run = execution.ObserveExecutionRun(r, true)
	}
	if t.Summary.State == "waiting_input" || t.Summary.State == "running" {
		questions, err := readRows(ctx, tx, scanBoardQuestion, "SELECT "+boardQuestionFields+" FROM questions WHERE task_id=? AND state='open' ORDER BY id", id)
		if err != nil {
			return err
		}
		row := boardLocalRow{taskRow: t, questions: questions}
		row.applyQuestions(s.instance, &f)
	}
	phase := execution.ProjectExecutionPhase(id, f).DisplayPhase
	at := record.Now()
	if prior.Matches(f, phase) {
		if record.Equal(prior.StageRun, stageRun) {
			return nil
		}
		at = prior.At
	}
	anchor := record.NewBoardPhase(f, phase, at)
	anchor.StageRun = stageRun
	_, err = s.event(ctx, tx, id, t.active, "execution_board_phase", anchor)
	return err
}

func (s *Local) boardHostCheck(ctx context.Context, tx *sql.Tx, row taskRow, run *ports.RunID) (*ports.HostCheckGuidance, error) {
	h, err := s.hostCheckLedger(ctx, tx, row, 0)
	if err != nil {
		return nil, err
	}
	g := task.HostCheckTaskGuidance(h.HostCheckHandoff, row.TaskRecord, run)
	if g == nil || g.Phase == "" {
		return nil, nil
	}
	if row.Summary.State == "running" && row.stage != nil && run != nil {
		fields := record.Get[record.Object](record.Object{"stage": record.Document(*row.stage)}, "stage")
		if record.Get[ports.RunID](fields, "run_id") == *run {
			task.SetHostContinuationStage(g, record.Get[string](fields, "stage_id"))
		}
	}
	// Keep the board observation bounded and leave candidate details to status.
	summary := g.Summary()
	return &summary, nil
}
