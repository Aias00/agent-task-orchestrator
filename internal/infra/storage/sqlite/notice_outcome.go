package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func resultReady(t taskRow) bool {
	return t.Summary.Task.Kind == ports.StandaloneTask && t.Summary.State == "completed" &&
		t.Summary.Blocker == nil && !t.Stop && t.active != nil
}

func (s *Local) standaloneDecisionCurrent(ctx context.Context, tx *sql.Tx, t taskRow) (bool, error) {
	if t.active == nil || !task.StandaloneDecisionRunMatches(t.TaskRecord, *t.active) {
		return false, nil
	}
	if t.Product.Run.RunID == *t.active {
		return true, nil
	}
	if !resultReady(t) {
		return false, nil
	}
	current, err := s.hostVerificationCurrent(ctx, tx, t)
	if err != nil || !current {
		return false, err
	}
	// Reuse the settled publication witness without registering a target.
	_, err = s.publicationSource(ctx, tx, t, false)
	if record.Is(err, ports.ErrInvalidEvidence) || record.Is(err, ports.ErrTaskControlUnsupported) {
		return false, nil
	}
	return err == nil, err
}

func (s *Local) ReadCompletionOutcome(ctx context.Context, b ports.ExecutionBinding) (out ports.NoticeOutcome, err error) {
	if b.RunID == nil || b.Generation != nil {
		return out, nil
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, b.TaskID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || !resultReady(t) || !record.Equal(t.active, b.RunID) {
			return err
		}
		out, _, err = s.completionOutcome(ctx, tx, t)
		return err
	})
	return out, err
}

func (s *Local) ParentCompletionOutcome(ctx context.Context, p ports.ParentSnapshot) (out ports.NoticeOutcome, err error) {
	out = notice.ParentOutcome(p, ports.NoticeOutcome{})
	f := p.Final
	if p.Stop || f.State != "passed" || f.RunID == nil || f.Manifest == nil || !contract.ValidProduct(out.Product) {
		return out, nil
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, f.Task.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || t.Origin.Kind != "child_task" || t.Stop || t.Summary.State != "completed" || t.Summary.Blocker != nil ||
			!record.Equal(t.active, f.RunID) || t.Product == nil || t.Product.ID != out.Product || t.Product.Run.RunID != *f.RunID ||
			t.Product.Base != t.Spec.Base || t.Spec.Base != p.Definition.Spec.Base || t.Spec.Digest != p.Definition.Spec.Digest {
			return err
		}
		binding, err := watchdogBinding(ctx, tx, t)
		if err != nil || !record.Equal(binding.Generation, &f.Generation) || !record.Equal(binding.ParentID, &p.Task.ID) || binding.Kind != ports.FinalTask {
			return err
		}
		t.Summary.Task = f.Task
		missing, err := s.childManifestMissing(ctx, tx, t.TaskRecord, *f.Manifest)
		if record.Is(err, ports.ErrInvalidEvidence) || missing {
			return nil
		}
		if err != nil {
			return err
		}
		product := *t.Product
		product.Run.Task = f.Task
		tech := ports.NoticeOutcome{Product: product.ID}
		if out.Checks != "" {
			tech.CheckAttempt, err = s.outcomeCheckAttempt(ctx, tx, t, &product)
			if err != nil {
				return err
			}
			if tech.CheckAttempt > 0 {
				tech.Checks = ports.NoticeStepPassed
			}
		}
		if out.Review != "" && t.Reviewer != nil && t.Reviewer.Digest == p.Definition.Spec.Reviewer.Digest {
			tech.Review, err = s.outcomeReview(ctx, tx, t, &product)
			if err != nil {
				return err
			}
		}
		out = notice.ParentOutcome(p, tech)
		return nil
	})
	return out, err
}

func (s LocalOutbox) ReadParentCompletionOutcome(ctx context.Context, root ports.TaskID, b ports.ExecutionProductBinding) (out ports.NoticeOutcome, err error) {
	err = s.Parents.read(ctx, func(tx *sql.Tx) error {
		p, err := s.Parents.parent(ctx, tx, root)
		if err != nil || p.Mirror || p.Backend != "local" || p.Stop || (p.Status != "notifying" && p.Status != "completed") ||
			!memberOutcomeMatches(p.Final, b) {
			return err
		}
		out, err = s.ParentCompletionOutcome(ctx, p.ParentSnapshot)
		return err
	})
	return out, err
}

func memberOutcomeMatches(child ports.ChildSnapshot, b ports.ExecutionProductBinding) bool {
	return child.Task.ID == b.TaskID && b.RunID != nil && record.Equal(child.RunID, b.RunID) && record.Equal(&child.Generation, b.Generation) &&
		child.Artifact != nil && child.Artifact.TaskID == b.TaskID && child.Artifact.RunID == *b.RunID && child.Artifact.Generation == child.Generation &&
		contract.ValidProduct(b.ProductID) && child.Artifact.ProductID == b.ProductID
}

func (s *Local) OriginCompletionCovered(ctx context.Context, b ports.ExecutionBinding, target string) (covered bool, err error) {
	if b.RunID == nil || b.Generation != nil || !queueUUID.MatchString(target) {
		return false, nil
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, b.TaskID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || !resultReady(t) || !record.Equal(t.active, b.RunID) || t.Origin.Kind != "codex" || t.Origin.SessionID == nil {
			return err
		}
		_, revision, err := s.completionOutcome(ctx, tx, t)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notifications WHERE task_id=? AND kind='completion'
			AND dedupe_key=? AND target_session=? COLLATE NOCASE AND target_session=? COLLATE NOCASE
			AND `+originResultRetained+`)`, b.TaskID,
			completionNoticeKey(b.TaskID, *b.RunID, revision), target, *t.Origin.SessionID).Scan(&covered)
	})
	return covered, err
}

const originResultRetained = `(state IN ('pending','claimed') OR state='sent' AND COALESCE(receipt_id,'')<>''
	OR state='unknown' AND COALESCE(json_extract(delivery_json,'$.attempt'),'')<>'')`

// completionOutcome uses receipts for the product's verifying run even when a
// later host-only run settled publication. The human receipt uses the active
// decision run. Worktree retention cannot establish a commit or delivery here.
func (s *Local) completionOutcome(ctx context.Context, tx *sql.Tx, t taskRow) (o ports.NoticeOutcome, revision ports.EventID, err error) {
	o.Stage = ports.NoticeRunFinished
	for _, c := range t.Spec.Contract.Acceptance {
		switch c.Kind {
		case ports.CommandCriterion:
			o.Checks = ports.NoticeStepUnverified
		case ports.ManualCriterion:
			o.ManualCount++
			o.Manual = ports.NoticeStepPending
		}
	}
	if t.Reviewer != nil {
		o.Review = ports.NoticeStepUnverified
	}
	if t.Spec.Contract.CommitOnCompletion {
		o.Commit = ports.NoticeStepUnverified
	}
	if t.Spec.PushEnabled() {
		o.Push = ports.NoticePushUnverified
	}
	p := t.Product
	current, err := s.standaloneDecisionCurrent(ctx, tx, t)
	if err != nil {
		return o, 0, err
	}
	if !resultReady(t) || !current || !contract.ValidProduct(p.ID) || p.Base != t.Spec.Base || !contract.ValidID(string(p.Run.RunID), "run") {
		if o.Manual == ports.NoticeStepPending {
			o.Manual = ports.NoticeStepUnverified
		}
		return o, 0, nil
	}
	o.Product = p.ID
	if o.Checks != "" {
		o.CheckAttempt, err = s.outcomeCheckAttempt(ctx, tx, t, p)
		if o.CheckAttempt > 0 {
			o.Checks = ports.NoticeStepPassed
		}
		if err != nil {
			return o, 0, err
		}
	}
	if t.Reviewer != nil {
		o.Review, err = s.outcomeReview(ctx, tx, t, p)
		if err != nil {
			return o, 0, err
		}
	}
	if o.ManualCount > 0 && t.Acceptance != nil && !task.ManualDecisionPending(t.TaskRecord, *t.active) {
		o.Manual = ports.NoticeStepUnverified
		f := task.CriterionFacts{TaskID: t.Summary.Task.ID, RunID: t.active, Base: p.Base, ProductID: &p.ID}
		if err := s.bindAcceptanceSource(ctx, tx, t.Acceptance, t.active, &f); err != nil {
			return o, 0, err
		}
		missing := slices.ContainsFunc(task.CriterionEvidence(t.Spec.Contract.Acceptance, f), func(c ports.CriterionEvidence) bool {
			return c.Criterion.Kind == ports.ManualCriterion && c.State != "passed"
		})
		if !missing {
			o.Manual = ports.NoticeStepPassed
			if f.Acceptance.Event != nil {
				revision = f.Acceptance.Event.ID
			}
		}
	}
	if err := s.applyNoticeDeliveryReceipts(ctx, tx, t, &o); err != nil {
		return o, 0, err
	}
	return o, max(revision, o.Update), nil
}

func (s *Local) outcomeCheckAttempt(ctx context.Context, tx *sql.Tx, t taskRow, p *ports.Product) (ports.Attempt, error) {
	if err := s.requireCompletionChecks(ctx, tx, t, p.Run, p, true); err != nil {
		if record.Is(err, ports.ErrChecksRequired) || record.Is(err, ports.ErrInvalidEvidence) {
			return 0, nil
		}
		return 0, err
	}
	const query = `SELECT ` + boardCheckSQL + `, (SELECT detail_json FROM events WHERE task_id=t.id AND run_id=r.id
		AND kind='verification_dispatch_open' AND json_extract(detail_json,'$.source')='checks' ORDER BY id DESC LIMIT 1),
		(SELECT count(*) FROM events WHERE task_id=t.id AND kind='task_input_stored')
		FROM tasks t JOIN runs r ON r.task_id=t.id WHERE t.id=? AND r.id=?`
	var batch, opened *string
	var inputCount ports.Revision
	if err := tx.QueryRowContext(ctx, query, t.Summary.Task.ID, p.Run.RunID).Scan(&batch, &opened, &inputCount); err != nil {
		return 0, err
	}
	if batch == nil || opened == nil {
		return 0, nil
	}
	c, err := record.Decode[boardCheck](*batch)
	if err != nil {
		return 0, nil
	}
	d, err := record.Decode[checkDispatch](*opened)
	if err != nil || d.Product == nil || *d.Product != p.ID || d.Base != p.Base || d.Attempt != c.Receipt.Attempt ||
		d.Binding == nil || d.Binding.Version != 1 || d.Binding.Source == "" || !reflect.DeepEqual(d.Binding, c.Receipt.Binding) ||
		d.Revision == nil || *d.Revision != inputCount || !record.Equal(d.Revision, c.Receipt.Revision) || d.Input != c.Receipt.Input ||
		c.LastDispatch >= c.Event {
		return 0, nil
	}
	r := boardLocalRow{taskRow: t, check: c, checkValid: true}
	f := ports.ExecutionPhaseFacts{Kind: t.Summary.Task.Kind, ExecutionProductBinding: ports.ExecutionProductBinding{
		ExecutionBinding: ports.ExecutionBinding{TaskID: t.Summary.Task.ID, RunID: &p.Run.RunID, Generation: p.Run.Task.Generation}, ProductID: p.ID},
		Technical: execution.ExecutionTechnicalContract(t.Spec)}
	r.applyChecks(&f)
	if f.Technical.Checks == nil {
		return 0, nil
	}
	checks, err := s.checkRows(ctx, tx, "SELECT "+checkFields+",0 FROM checks c WHERE c.task_id=? AND c.run_id=? AND c.attempt=? ORDER BY c.id", t.Summary.Task.ID, p.Run.RunID, d.Attempt)
	if err != nil {
		return 0, err
	}
	if err := s.bindCheckSourcesForSpec(ctx, tx, checks, t.Spec); err != nil {
		return 0, err
	}
	for _, c := range checks {
		if c.Proof.Event == nil || c.Proof.Event.ID != r.check.LastDispatch {
			return 0, nil
		}
	}
	return d.Attempt, nil
}

func (s *Local) applyNoticeDeliveryReceipts(ctx context.Context, tx *sql.Tx, t taskRow, o *ports.NoticeOutcome) error {
	id := t.Summary.Task.ID
	var source ports.RemoteDeliveryScope
	if t.Spec.Contract.CommitOnCompletion || t.Product.Commit != nil {
		var err error
		source, err = s.publicationSource(ctx, tx, t, false)
		if err != nil && !record.Is(err, ports.ErrInvalidEvidence) && !record.Is(err, ports.ErrTaskControlUnsupported) {
			return err
		}
		if source.Source != "" {
			o.Commit, o.CommitID = ports.NoticeStepPassed, source.Source
			if h, err := receiptFromProduct(t.Product); err == nil {
				if h.Landing != nil && completedLandingMatches(t, h) {
					applyNoticeLanding(o, *h.Landing)
				} else if h.Expected != "" && h.Commit != h.Expected || h.Expected == "" && h.Commit != h.Base {
					o.Landed = ports.NoticeStepUnverified
				}
			}
		}
	}
	landing, version, err := noticeLanding(ctx, tx, id, *t.active, o.Product)
	if err != nil {
		return err
	}
	if landing != nil {
		applyNoticeLanding(o, *landing)
		o.Update, o.LandingEvent = version, version
	}
	if source.Source == "" {
		return nil
	}
	histories, err := readRemoteDelivery(ctx, tx, id)
	if err != nil {
		return err
	}
	current := func(h *remoteDeliveryHistory) bool {
		return h.receipt.Task == source.Task && h.receipt.Run == source.Run && h.receipt.Product == source.Product && h.receipt.Source == source.Source
	}
	for _, h := range histories {
		if current(h) {
			o.Update = max(o.Update, h.noticeUpdate)
		}
	}
	for _, h := range histories {
		if !current(h) || h.noticeOpened > o.Update {
			continue
		}
		o.RemoteTargets++
		switch h.noticeState {
		case "verified":
			o.RemoteVerified++
		case "not_contained":
			o.RemoteMissing++
		case "target_absent":
			o.RemoteAbsent++
		}
	}
	return nil
}

const noticeLandingEvent = "task_landing_recorded"

type noticeLandingReceipt struct {
	Product ports.ProductID `json:"product_id"`
	ports.LandingReceipt
}

func noticeLanding(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID, product ports.ProductID) (*ports.LandingReceipt, ports.EventID, error) {
	var raw string
	var version ports.EventID
	err := tx.QueryRowContext(ctx, `SELECT id,detail_json FROM events WHERE task_id=? AND run_id=? AND kind=?
		AND json_extract(detail_json,'$.product_id')=? ORDER BY id DESC LIMIT 1`, id, run, noticeLandingEvent, product).Scan(&version, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	saved, err := record.Decode[noticeLandingReceipt](raw)
	if err != nil || !validNoticeLanding(saved.LandingReceipt) {
		return nil, 0, nil
	}
	return &saved.LandingReceipt, version, nil
}

func validNoticeLanding(r ports.LandingReceipt) bool {
	if !contract.ValidOID(r.Head) || r.NonFastForward {
		return false
	}
	if r.Target == "" {
		return r.Push == "skipped"
	}
	return contract.ValidLandingBranchRef(r.Target) && (r.Push == "" || r.Push == "pushed" || r.Push == "observed" || r.Push == "skipped")
}

func applyNoticeLanding(o *ports.NoticeOutcome, r ports.LandingReceipt) {
	if r.Target != "" {
		o.Landed = ports.NoticeStepPassed
	}
	if o.LandingTarget != r.Target || o.LandingHead != r.Head {
		o.Push = ""
	}
	o.LandingTarget, o.LandingHead = r.Target, r.Head
	if r.Push != "" {
		o.Push = ports.NoticePush(r.Push)
	}
}

// RecordLandingOutcome stores the receipt from the already authorized landing
// command. It runs no Git operation and verifies the command's task binding.
func (s *Local) RecordLandingOutcome(ctx context.Context, expected ports.TaskRecord, run ports.RunID, r ports.LandingReceipt) error {
	if !validNoticeLanding(r) || expected.Product == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		id := expected.Summary.Task.ID
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if !resultReady(t) || *t.active != run || t.Revision != expected.Revision || t.Product == nil ||
			t.Product.ID != expected.Product.ID || t.Product.Run.RunID != expected.Product.Run.RunID {
			return record.Error(ports.ErrBindingChanged)
		}
		prior, _, err := noticeLanding(ctx, tx, id, run, t.Product.ID)
		if err != nil {
			return err
		}
		if prior != nil && prior.Target == r.Target && prior.Head == r.Head && (r.Push == "" || prior.Push == r.Push ||
			prior.Push == "pushed" && r.Push == "observed") {
			return nil
		}
		before, _, err := s.completionOutcome(ctx, tx, t)
		if err != nil {
			return err
		}
		after := before
		applyNoticeLanding(&after, r)
		if after == before && before.LandingTarget == r.Target && before.LandingHead == r.Head {
			return nil
		}
		if _, err := s.event(ctx, tx, id, &run, noticeLandingEvent, noticeLandingReceipt{Product: t.Product.ID, LandingReceipt: r}); err != nil {
			return err
		}
		return s.enqueueCompletionOutcome(ctx, tx, id, nil)
	})
}

func (s *Local) outcomeReview(ctx context.Context, tx *sql.Tx, t taskRow, p *ports.Product) (ports.NoticeStep, error) {
	unknown := ports.NoticeStepUnverified
	id, run := t.Summary.Task.ID, p.Run.RunID
	input, err := goalRunInputs(ctx, tx, id, run)
	if err != nil || input == nil || p.InputSHA256 != nil && *p.InputSHA256 != input.Digest ||
		p.InputRevision != nil && *p.InputRevision != input.Revision {
		return unknown, err
	}
	var reuse bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs r JOIN events e ON e.task_id=r.task_id AND e.run_id=r.id
		WHERE r.task_id=? AND r.id=? AND r.kind='recheck' AND r.phase='settled' AND r.outcome='completed'
		AND e.kind='recheck_completed' AND json_extract(e.detail_json,'$.passed')=1 AND json_extract(e.detail_json,'$.checks_only')=1
		AND json_extract(e.detail_json,'$.product_id')=?)`, id, run, p.ID).Scan(&reuse)
	if err != nil {
		return unknown, err
	}
	var publishedSource ports.RunID
	if h, err := receiptFromProduct(p); err == nil {
		publishedSource = h.Verified
	}
	if len(t.Reviewer.Members) > 0 {
		err = s.recheckPanelApproval(ctx, tx, t, p, run, publishedSource, *input, reuse)
	} else {
		err = s.recheckSingleApproval(ctx, tx, t, *p, run, publishedSource, *input, reuse)
	}
	if record.Is(err, "REVIEW_REQUIRED") || record.Is(err, ports.ErrInvalidEvidence) || errors.Is(err, sql.ErrNoRows) {
		return unknown, nil
	}
	if err == nil {
		return ports.NoticeStepPassed, nil
	}
	return unknown, err
}

func completionNoticeKey(id ports.TaskID, run ports.RunID, revision ports.EventID) string {
	key := "completion:" + string(id) + ":" + string(run)
	if revision != 0 {
		key += fmt.Sprintf(":outcome:%d", revision)
	}
	return key
}

func completionNoticeBody(o ports.NoticeOutcome, id ports.TaskID, run ports.RunID) string {
	return "ATO " + notice.Outcome(o) + fmt.Sprintf("\n任务 %s · 运行 %s。用 ato status %s 查看产物和回执。", id, run, id)
}

// Enqueue in the transaction that observes the result. A changed receipt may
// supersede an unsent notice, while a crossed send intent remains settleable.
func (s *Local) enqueueCompletionOutcome(ctx context.Context, tx *sql.Tx, id ports.TaskID, original *ports.Notification) error {
	t, err := s.task(ctx, tx, id)
	if err != nil {
		return err
	}
	if !resultReady(t) {
		if original != nil {
			return insertNotice(ctx, tx, *original)
		}
		return nil
	}
	if original == nil && (t.Origin.Kind != "codex" || t.Origin.SessionID == nil || *t.Origin.SessionID == "") {
		return nil
	}
	o, revision, err := s.completionOutcome(ctx, tx, t)
	if err != nil || original == nil && revision == 0 {
		return err
	}
	n := ports.Notification{TaskID: id, Kind: ports.NoticeCompletion, Target: t.Origin.SessionID, State: ports.NoticePending}
	if original != nil {
		n = *original
	}
	n.Category = ports.NoticeDeliveryCategory
	if o.Manual == ports.NoticeStepPending {
		n.Category = ports.NoticeDecisionCategory
	}
	n.DedupeKey = completionNoticeKey(id, *t.active, revision)
	n.Body = completionNoticeBody(o, id, *t.active)
	return insertNotice(ctx, tx, n)
}
