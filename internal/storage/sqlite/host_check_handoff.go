package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

var _ ports.HostCheckHandoffTx = (*Local)(nil)

const (
	hostCheckOpened    = "host_check_handoff_opened"
	hostCheckClaimed   = "host_check_handoff_claimed"
	hostCheckReceived  = "host_check_handoff_received"
	hostCheckImported  = "host_check_handoff_imported"
	hostCheckContinued = "host_check_handoff_continued"
)

type hostCheckEvent[T any] struct {
	Open  ports.EventID `json:"open_event_id"`
	Value T             `json:"value"`
}

type hostCheckPrepared struct {
	ports.HostCheckContinuation
	ArgsSHA ports.SHA256 `json:"args_sha256"`
}

type hostCheckLedger struct {
	ports.HostCheckHandoff
	preparedSHA ports.SHA256
}

func (s *Local) ReadHostCheckHandoff(ctx context.Context, ref ports.HostCheckHandoffRef) (ports.HostCheckHandoff, error) {
	var h hostCheckLedger
	err := s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, ref.Task)
		if err != nil {
			return err
		}
		h, err = s.hostCheckLedger(ctx, tx, t, ref.Open)
		return err
	})
	return h.HostCheckHandoff, err
}

func (s *Local) hostCheckLedger(ctx context.Context, tx *sql.Tx, t taskRow, id ports.EventID) (hostCheckLedger, error) {
	h := hostCheckLedger{HostCheckHandoff: ports.HostCheckHandoff{State: ports.HostHandoffUnknown}}
	ref := ports.EventRef{TaskID: t.Summary.Task.ID}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT id,run_id,detail_json FROM events
		WHERE task_id=? AND kind=? AND (?=0 OR id=?) ORDER BY id DESC LIMIT 1`,
		ref.TaskID, hostCheckOpened, id, id).Scan(&ref.ID, &ref.RunID, &raw)
	if errors.Is(err, sql.ErrNoRows) && id == 0 {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	plan, err := record.Decode[ports.HostCheckPlan](raw)
	if err != nil {
		return h, err
	}
	if plan.Version != ports.HostCheckHandoffVersion {
		return h, record.Error(ports.ErrUnsupportedVersion)
	}
	if ref.RunID == nil || !record.Equal(plan.Dispatch.RunID, ref.RunID) || plan.Dispatch.TaskID != ref.TaskID || plan.Dispatch.SourceInstance == "" {
		return h, record.Error(ports.ErrStateCorrupt)
	}
	ref.SourceInstance = plan.Dispatch.SourceInstance
	h.Open, h.Plan, h.PlanSHA = &ref, &plan, record.Digest([]byte(raw))
	if err := h.readEvents(ctx, tx); err != nil {
		return h, err
	}
	var revision ports.Revision
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM events WHERE task_id=? AND kind='task_input_stored'", ref.TaskID).
		Scan(&revision); err != nil {
		return h, err
	}
	h.StoredInput = &revision
	switch {
	case h.Continuation != nil:
		h.State = ports.HostHandoffContinued
	case t.Stop || !t.present || t.Spec.Digest != plan.Spec || t.Spec.Base != plan.Candidate.Base ||
		t.active == nil || *t.active != *ref.RunID || t.Summary.Blocker == nil || *t.Summary.Blocker != ports.ErrHostCheckHandoffPending:
		h.State = ports.HostHandoffInactive
	case h.Input != nil:
		h.State = ports.HostHandoffImported
	case h.Receipt != nil:
		h.State = ports.HostHandoffReceived
	case len(h.Leases) == 0:
		h.State = ports.HostHandoffPending
	case time.Now().Before(h.Leases[len(h.Leases)-1].ExpiresAt):
		h.State = ports.HostHandoffClaimed
	default:
		h.State = ports.HostHandoffExpired
	}
	return h, nil
}

func (h *hostCheckLedger) readEvents(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,detail_json FROM events
		WHERE task_id=? AND run_id=? AND kind IN (?,?,?,?)
		AND json_extract(detail_json,'$.open_event_id')=? ORDER BY id`,
		h.Open.TaskID, h.Open.RunID, hostCheckClaimed, hostCheckReceived, hostCheckImported, hostCheckContinued, h.Open.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		event := *h.Open
		var kind, raw string
		if err := rows.Scan(&event.ID, &kind, &raw); err != nil {
			return err
		}
		switch kind {
		case hostCheckClaimed:
			row, err := record.Decode[hostCheckEvent[ports.HostCheckLease]](raw)
			if err != nil {
				return err
			}
			row.Value.Event = event
			h.Leases = append(h.Leases, row.Value)
		case hostCheckReceived:
			row, err := record.Decode[hostCheckEvent[ports.HostCheckReceipt]](raw)
			if err != nil {
				return err
			}
			row.Value.Event = event
			h.Receipt = &row.Value
		case hostCheckImported:
			row, err := record.Decode[hostCheckEvent[ports.HostCheckInput]](raw)
			if err != nil {
				return err
			}
			row.Value.Event = event
			h.Input = &row.Value
		case hostCheckContinued:
			row, err := record.Decode[hostCheckEvent[hostCheckPrepared]](raw)
			if err != nil {
				return err
			}
			row.Value.Event = event
			h.Continuation, h.preparedSHA = &row.Value.HostCheckContinuation, row.Value.ArgsSHA
		}
	}
	return rows.Err()
}

func (s *Local) OpenHostCheckHandoff(ctx context.Context, actor ports.HostCheckActor, req ports.HostCheckHandoffOpen) (out ports.HostCheckHandoff, err error) {
	b, p := req.Run, req.Plan
	if err = task.CheckHandoffActor(actor, p.Offer); err != nil {
		return out, err
	}
	doc, err := record.JSON(p)
	if err != nil {
		return out, err
	}
	sha := record.Digest([]byte(doc))
	err = s.write(ctx, func(tx *sql.Tx) error {
		if p.Dispatch.TaskID != b.Task.ID || !record.Equal(p.Dispatch.RunID, &b.RunID) || p.Dispatch.SourceInstance != s.instance ||
			p.Attempt != b.Attempt || !record.Equal(p.Generation, b.Task.Generation) || !record.Equal(p.ControlEpoch, b.Task.ControlEpoch) ||
			b.Task.Node != nil && *b.Task.Node != actor.Identity.Node ||
			b.Task.Node == nil && actor.Identity.Node != (ports.NodeBinding{Instance: s.instance}) {
			return record.Error(ports.ErrBindingChanged)
		}
		t, e := s.task(ctx, tx, b.Task.ID)
		if e != nil {
			return e
		}
		var id ports.EventID
		e = tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind=?
			AND json_extract(detail_json,'$.key')=?`, b.Task.ID, b.RunID, hostCheckOpened, p.Key).Scan(&id)
		if e == nil {
			h, e := s.hostCheckLedger(ctx, tx, t, id)
			if e == nil && h.PlanSHA != sha {
				e = record.Error(ports.ErrRequestConflict)
			}
			out = h.HostCheckHandoff
			return e
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		t, run, e := s.owned(ctx, tx, b, false)
		if e != nil {
			return e
		}
		if !record.Equal(run.Binding.OwnerEpoch, b.OwnerEpoch) ||
			run.Preparation != nil && (run.Preparation.ChecksOnly || run.Preparation.VerificationOnly ||
				!record.Equal(run.Preparation.Generation, p.Generation)) {
			return record.Error(ports.ErrBindingChanged)
		}
		if e = task.ValidateHostCheckPlan(p, t.Spec); e != nil {
			return e
		}
		if !validHandoffProbe(p.WorkerProbe) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if e = s.verifyHostCheckOrigin(ctx, tx, b, p); e != nil {
			return e
		}
		if code, e := blockers(ctx, tx, b.Task.ID); e != nil {
			return e
		} else if code != "" {
			return record.Error(code)
		}
		ref, e := s.event(ctx, tx, b.Task.ID, &b.RunID, hostCheckOpened, record.Document(doc))
		if e != nil {
			return e
		}
		reason := ports.ErrHostCheckHandoffPending
		next := "Wait for the authorized host check receipt and its import into task input."
		var notice *ports.Notification
		if t.Origin.Kind == "codex" && t.Origin.SessionID != nil && *t.Origin.SessionID != "" {
			notice = &ports.Notification{TaskID: b.Task.ID, Kind: ports.NoticeFailure,
				DedupeKey: fmt.Sprintf("failure:%s:%s", b.Task.ID, b.RunID), Target: t.Origin.SessionID,
				Body:   fmt.Sprintf("ATO 任务 %s 正在等待授权检查方提交冻结命令的回执。请在 ato status 查看处理角色、缺失证据和下一步。", b.Task.ID),
				Origin: t.Origin, Repository: t.Summary.Task.Repository, State: ports.NoticePending}
		}
		_, e = s.settleRun(ctx, tx, ports.RunOutcome{Run: b, ExpectedRevision: req.ExpectedRevision, State: "blocked",
			Reason: &reason, NextStep: &next, Notify: notice, Stage: record.Document(`{"stage_id":"host_check_handoff","steps":[]}`)}, nil)
		if e == nil {
			out = ports.HostCheckHandoff{Open: &ref, Plan: &p, PlanSHA: sha, State: ports.HostHandoffPending, StoredInput: &p.InputRevision}
		}
		return e
	})
	if err != nil {
		return ports.HostCheckHandoff{}, err
	}
	return out, nil
}

func (s *Local) verifyHostCheckOrigin(ctx context.Context, tx *sql.Tx, b ports.RunBinding, p ports.HostCheckPlan) error {
	var applied bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events d JOIN events r
		ON r.task_id=d.task_id AND r.run_id=d.run_id AND r.id>d.id AND r.kind='worker_dispatch_resolved'
		AND json_extract(r.detail_json,'$.dispatch_id')=d.id AND json_extract(r.detail_json,'$.state')='applied'
		WHERE d.task_id=? AND d.run_id=? AND d.id=? AND d.kind='worker_dispatch_open'
		AND json_extract(d.detail_json,'$.attempt')=? AND json_extract(d.detail_json,'$.spec_sha256')=?
		AND json_extract(d.detail_json,'$.revision')=? AND json_extract(d.detail_json,'$.input_sha256')=?
		AND NOT EXISTS(SELECT 1 FROM events later WHERE later.task_id=d.task_id AND later.run_id=d.run_id
			AND later.kind='worker_dispatch_open' AND later.id>d.id))`,
		b.Task.ID, b.RunID, p.Dispatch.ID, p.Attempt, p.Spec, p.InputRevision, p.InputSHA).Scan(&applied)
	if err != nil {
		return err
	}
	if !applied {
		return record.Error(ports.ErrBindingChanged)
	}
	rows, err := inputs(ctx, tx, b.Task.ID)
	if err != nil {
		return err
	}
	snap, err := s.snapshot(ctx, tx, b, rows, false)
	if err != nil {
		return err
	}
	if snap.Revision != p.InputRevision || snap.Digest != p.InputSHA {
		return record.Error(ports.ErrBindingChanged)
	}
	if snap.Revision != ports.Revision(len(rows)) {
		return record.Error(ports.ErrInputPending)
	}
	return nil
}

func validHandoffProbe(p ports.HostCheckProbe) bool {
	return !p.At.IsZero() && contract.ValidSHA(p.Digest) &&
		(p.State == ports.ObservationWitnessed || p.State == ports.ObservationUnavailable || p.State == ports.ObservationUnsupported) &&
		(p.Reason == "" || contract.ValidToken(string(p.Reason)))
}

func (s *Local) withHostCheck(ctx context.Context, tx *sql.Tx, ref ports.HostCheckHandoffRef) (taskRow, hostCheckLedger, error) {
	if ref.Open <= 0 {
		return taskRow{}, hostCheckLedger{}, record.Error(ports.ErrUsage)
	}
	t, err := s.task(ctx, tx, ref.Task)
	if err != nil {
		return t, hostCheckLedger{}, err
	}
	h, err := s.hostCheckLedger(ctx, tx, t, ref.Open)
	return t, h, err
}

func requireHostCheckActive(h hostCheckLedger) error {
	if h.State == ports.HostHandoffInactive || h.State == ports.HostHandoffContinued {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

func (s *Local) ClaimHostCheckHandoff(ctx context.Context, actor ports.HostCheckActor, ref ports.HostCheckHandoffRef, claim ports.HostCheckClaim) (ports.HostCheckLease, bool, error) {
	claim.Probe.At = claim.Probe.At.UTC()
	var out ports.HostCheckLease
	var created bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, h, e := s.withHostCheck(ctx, tx, ref)
		if e != nil {
			return e
		}
		if e = task.CheckHandoffActor(actor, h.Plan.Execute); e != nil {
			return e
		}
		for _, lease := range h.Leases {
			if lease.Claim.Key == claim.Key {
				if lease.Claim != claim {
					return record.Error(ports.ErrRequestConflict)
				}
				out = lease
				return nil
			}
		}
		if e = requireHostCheckActive(h); e != nil {
			return e
		}
		if h.Receipt != nil {
			return record.Error(ports.ErrRequestConflict)
		}
		if claim.PlanSHA != h.PlanSHA {
			return record.Error(ports.ErrBindingChanged)
		}
		now := time.Now().UTC()
		if !contract.ValidRequestKey(string(claim.Key)) || claim.TTL <= 0 ||
			!validHandoffProbe(claim.Probe) || claim.Probe.State != ports.ObservationWitnessed {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if last := len(h.Leases) - 1; last >= 0 {
			prior := h.Leases[last]
			if now.Before(prior.ExpiresAt) {
				return record.Error(ports.ErrBusy)
			}
			if claim.Replaces != prior.Event.ID || !contract.ValidSHA(claim.RecoverySHA) {
				return record.Error(ports.ErrExecutionUnknown)
			}
		} else if claim.Replaces != 0 || claim.RecoverySHA != "" {
			return record.Error(ports.ErrBindingChanged)
		}
		out = ports.HostCheckLease{Claim: claim, Executor: actor.Identity, ClaimedAt: now, ExpiresAt: now.Add(claim.TTL)}
		out.Event, e = s.event(ctx, tx, ref.Task, h.Open.RunID, hostCheckClaimed, hostCheckEvent[ports.HostCheckLease]{ref.Open, out})
		created = e == nil
		return e
	})
	if err != nil {
		return ports.HostCheckLease{}, false, err
	}
	return out, created, nil
}

func (s *Local) RecordHostCheckReceipt(ctx context.Context, actor ports.HostCheckActor, ref ports.HostCheckHandoffRef, report ports.HostCheckReport) (ports.HostCheckReceipt, error) {
	report.StartedAt, report.FinishedAt = report.StartedAt.UTC(), report.FinishedAt.UTC()
	doc, err := record.JSON(report)
	if err != nil {
		return ports.HostCheckReceipt{}, err
	}
	digest := record.Digest([]byte(doc))
	var out ports.HostCheckReceipt
	err = s.write(ctx, func(tx *sql.Tx) error {
		_, h, e := s.withHostCheck(ctx, tx, ref)
		if e != nil {
			return e
		}
		if e = task.CheckHandoffActor(actor, h.Plan.Execute); e != nil {
			return e
		}
		if h.Receipt != nil {
			if digest != h.Receipt.Digest {
				return record.Error(ports.ErrRequestConflict)
			}
			out = *h.Receipt
			return nil
		}
		if e = requireHostCheckActive(h); e != nil {
			return e
		}
		if len(h.Leases) == 0 {
			return record.Error(ports.ErrLeaseLost)
		}
		lease, now := h.Leases[len(h.Leases)-1], time.Now()
		if lease.Event.ID != report.Lease || !now.Before(lease.ExpiresAt) {
			return record.Error(ports.ErrLeaseLost)
		}
		if e = task.ValidateHostCheckReport(report, h.HostCheckHandoff, lease); e != nil {
			return e
		}
		out = ports.HostCheckReceipt{Digest: digest, Executor: actor.Identity, Report: report}
		out.Event, e = s.event(ctx, tx, ref.Task, h.Open.RunID, hostCheckReceived, hostCheckEvent[ports.HostCheckReceipt]{ref.Open, out})
		return e
	})
	if err != nil {
		return ports.HostCheckReceipt{}, err
	}
	return out, nil
}

func (s *Local) ImportHostCheckReceipt(ctx context.Context, actor ports.HostCheckActor, ref ports.HostCheckHandoffRef, req ports.HostCheckImport) (ports.HostCheckInput, error) {
	var out ports.HostCheckInput
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, h, e := s.withHostCheck(ctx, tx, ref)
		if e != nil {
			return e
		}
		if e = task.CheckHandoffActor(actor, h.Plan.Import); e != nil {
			return e
		}
		if h.Input != nil {
			if h.Input.Key != req.Key || h.Input.Receipt != req.Receipt || h.Input.Digest != req.Digest || h.Input.ObjectsVerified != req.ObjectsVerified {
				return record.Error(ports.ErrRequestConflict)
			}
			out = *h.Input
			return nil
		}
		if e = requireHostCheckActive(h); e != nil {
			return e
		}
		if !contract.ValidRequestKey(string(req.Key)) {
			return record.Error(ports.ErrUsage)
		}
		if h.Receipt == nil {
			return record.Error(ports.ErrHostCheckHandoffPending)
		}
		if h.Receipt.Event.ID != req.Receipt || h.Receipt.Digest != req.Digest {
			return record.Error(ports.ErrBindingChanged)
		}
		if h.Plan.Environment != nil && !req.ObjectsVerified {
			return record.Error(ports.ErrInvalidEvidence)
		}
		rows, e := inputs(ctx, tx, ref.Task)
		if e != nil {
			return e
		}
		if ports.Revision(len(rows)) != h.Plan.InputRevision {
			return record.Error(ports.ErrInputPending)
		}
		in, e := s.appendHostCheckInput(ctx, tx, ref, h, rows, req)
		if e != nil {
			return e
		}
		out = ports.HostCheckInput{Key: req.Key, Receipt: req.Receipt, Digest: req.Digest, InputID: in.ID, Revision: in.Revision, Actor: actor.Identity, ObjectsVerified: req.ObjectsVerified}
		out.Event, e = s.event(ctx, tx, ref.Task, h.Open.RunID, hostCheckImported, hostCheckEvent[ports.HostCheckInput]{ref.Open, out})
		return e
	})
	if err != nil {
		return ports.HostCheckInput{}, err
	}
	return out, nil
}

func (s *Local) appendHostCheckInput(ctx context.Context, tx *sql.Tx, ref ports.HostCheckHandoffRef, h hostCheckLedger, rows []inputRow, req ports.HostCheckImport) (ports.InputRecord, error) {
	var passed, failed, skipped int
	for _, result := range h.Receipt.Report.Commands {
		switch result.Result {
		case ports.HostCheckPassed:
			passed++
		case ports.HostCheckFailed:
			failed++
		case ports.HostCheckSkipped:
			skipped++
		}
	}
	key := ports.RequestKey(fmt.Sprintf("host-check:%d", ref.Open))
	msg := fmt.Sprintf("Host check receipt %d for handoff %d and original run %s attempt %d. Commands passed %d, failed %d, skipped %d. Verify receipt SHA256 %s and its candidate applicability before continuing.",
		req.Receipt, ref.Open, *h.Open.RunID, h.Plan.Attempt, passed, failed, skipped, req.Digest)
	in, created, err := record.AppendInput(s.codec, inputRecords(rows), ref.Task, h.Plan.Import.Executor.Principal, ports.Origin("host_check"), ports.InputAddRequest{
		Mutation: ports.Mutation{Key: &key}, Text: msg, SourceRef: &ports.SourceRef{Version: 1, System: "ato", Project: string(ref.Task),
			Scope: "host_check", Locator: fmt.Sprint(req.Receipt), Checksum: string(req.Digest), Witness: string(h.Receipt.Executor.Node.Instance),
			Applicability: string(h.PlanSHA), ExcerptSHA256: record.Digest([]byte(msg))},
	}, func() error { return nil })
	if err != nil {
		return in, err
	}
	if !created {
		return in, record.Error(ports.ErrRequestConflict)
	}
	return in, s.saveInput(ctx, tx, ref.Task, in)
}

func (s *Local) PrepareHostCheckContinuation(ctx context.Context, actor ports.HostCheckActor, ref ports.HostCheckHandoffRef, req ports.HostCheckResume, prep ports.RunPreparation) (ports.RunRecord, error) {
	var out ports.RunRecord
	doc, err := record.JSON(struct {
		Request     ports.HostCheckResume
		Preparation ports.RunPreparation
	}{req, prep})
	if err != nil {
		return out, err
	}
	digest := record.Digest([]byte(doc))
	err = s.withRunPreparation(ctx, ref.Task, func(tx *sql.Tx) error {
		t, h, e := s.withHostCheck(ctx, tx, ref)
		if e != nil {
			return e
		}
		if e = task.CheckHandoffActor(actor, h.Plan.Resume); e != nil {
			return e
		}
		if h.Continuation != nil {
			if h.preparedSHA != digest {
				return record.Error(ports.ErrRequestConflict)
			}
			out, e = s.run(ctx, tx, t, h.Continuation.Run)
			return e
		}
		if e = requireHostCheckActive(h); e != nil {
			return e
		}
		if !contract.ValidRequestKey(string(req.Key)) || !contract.ValidID(string(prep.RunID), "run") ||
			prep.Kind != ports.RunResume || prep.ChecksOnly || prep.VerificationOnly || prep.Quota != nil {
			return record.Error(ports.ErrUsage)
		}
		if h.Input == nil {
			return record.Error(ports.ErrHostCheckHandoffPending)
		}
		if req.Reconcile && (h.Plan.Environment == nil || !h.Input.ObjectsVerified) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		var originalNode *ports.NodeBinding
		if node := h.Plan.Offer.Executor.Node; node.Cluster != "" {
			originalNode = &node
		}
		if h.Input.Event.ID != req.Input || prep.Task.ID != ref.Task || prep.RunID == *h.Open.RunID ||
			prep.Frozen.Digest != h.Plan.Spec || prep.Frozen.Base != h.Plan.Candidate.Base ||
			!reflect.DeepEqual(prep.Frozen.Contract.Agent, t.Spec.Contract.Agent) || !record.Equal(prep.Task.Generation, h.Plan.Generation) ||
			!record.Equal(prep.Task.ControlEpoch, h.Plan.ControlEpoch) ||
			!record.Equal(prep.Task.Node, originalNode) {
			return record.Error(ports.ErrBindingChanged)
		}
		if req.Candidate != h.Plan.Candidate && (!req.Reconcile || !h.Input.ObjectsVerified ||
			req.Candidate.Base != h.Plan.Candidate.Base || !task.ValidHostCandidate(req.Candidate)) {
			return record.Error(ports.ErrBindingChanged)
		}
		rows, e := inputs(ctx, tx, ref.Task)
		if e != nil {
			return e
		}
		if ports.Revision(len(rows)) != h.Input.Revision ||
			!slices.ContainsFunc(ports.ActiveInputs(inputRecords(rows)), func(in ports.InputRecord) bool { return in.ID == h.Input.InputID }) {
			return record.Error(ports.ErrInputPending)
		}
		out, e = s.prepareRunWithHandoff(ctx, tx, prep, true)
		if e != nil {
			return e
		}
		entry := hostCheckPrepared{HostCheckContinuation: ports.HostCheckContinuation{Key: req.Key, Input: req.Input, Run: prep.RunID, Actor: actor.Identity}, ArgsSHA: digest}
		if req.Reconcile {
			assessment := task.AssessHostCheck(h.HostCheckHandoff, req.Candidate)
			entry.Assessment = &assessment
		}
		_, e = s.event(ctx, tx, ref.Task, h.Open.RunID, hostCheckContinued, hostCheckEvent[hostCheckPrepared]{ref.Open, entry})
		return e
	})
	if err != nil {
		return ports.RunRecord{}, err
	}
	return out, nil
}

func (s *Local) validateDelegatedChecks(ctx context.Context, tx *sql.Tx, t taskRow, set ports.CheckSet) error {
	hasReceipt := slices.ContainsFunc(set.Receipts, func(c ports.CheckReceipt) bool { return c.Delegated != nil })
	if !hasReceipt {
		if set.DelegatedCandidate != nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		return nil
	}
	if set.DelegatedCandidate == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	h, err := s.hostCheckLedger(ctx, tx, t, 0)
	if err != nil {
		return err
	}
	if h.Continuation == nil || h.Continuation.Assessment == nil ||
		!task.HostCheckInputMatches(h.HostCheckHandoff, set.Run.RunID, set.ExpectedInputs) ||
		h.StoredInput == nil || *h.StoredInput != set.ExpectedInputs.Revision {
		return record.Error(ports.ErrBindingChanged)
	}
	passed := task.HostCheckPassedCriteria(h.HostCheckHandoff, *set.DelegatedCandidate)
	for _, c := range set.Receipts {
		if c.Delegated != nil && (!slices.Contains(passed, c.Criterion) || c.State != "passed" ||
			!sameCheckEvent(c.Delegated, &h.Receipt.Event)) {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	var reconciled bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events d
		JOIN events r ON r.task_id=d.task_id AND r.run_id=d.run_id AND r.id>d.id AND r.kind='worker_dispatch_resolved'
			AND json_extract(r.detail_json,'$.dispatch_id')=d.id AND json_extract(r.detail_json,'$.state')='applied'
		JOIN events f ON f.task_id=d.task_id AND f.run_id=d.run_id AND f.id>r.id AND f.kind='worker_finished'
			AND json_extract(f.detail_json,'$.dispatch_id')=d.id AND json_extract(f.detail_json,'$.status')='completed'
			AND json_extract(f.detail_json,'$.reported')=1
		WHERE d.task_id=? AND d.run_id=? AND d.kind='worker_dispatch_open'
			AND json_extract(d.detail_json,'$.attempt')=? AND json_extract(d.detail_json,'$.revision')=?
			AND json_extract(d.detail_json,'$.input_sha256')=? AND f.id<?
			AND EXISTS(SELECT 1 FROM json_each(d.detail_json,'$.assembly.Items') item
				WHERE json_extract(item.value,'$.Kind')='host_check_receipt'
				AND json_extract(item.value,'$.Included')=1 AND json_extract(item.value,'$.Ref.ID')=?))`,
		set.Run.Task.ID, set.Run.RunID, set.Run.Attempt, set.ExpectedInputs.Revision, set.ExpectedInputs.Digest, set.Dispatch.ID, h.Receipt.Event.ID).Scan(&reconciled)
	if err != nil {
		return err
	}
	if !reconciled {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}
