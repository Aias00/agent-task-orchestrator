package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"sort"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var _ ports.ACPJournal = (*Local)(nil)

const acpUnresolved = `(bridge_closed=0 OR (dispatch_json IS NOT NULL AND receipt_json IS NULL) OR json_extract(receipt_json,'$.delivery')='unknown')`

var acpLaunchID = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

type acpRow struct {
	task                      ports.TaskID
	run                       ports.RunID
	round                     int
	member                    string
	bridge                    string
	launch, dispatch, receipt *string
	closed                    bool
	cleanup                   string
}

func scanACP(row scanner) (r acpRow, e error) {
	e = row.Scan(&r.task, &r.run, &r.round, &r.member, &r.bridge, &r.launch, &r.dispatch, &r.receipt, &r.closed, &r.cleanup)
	return
}

const acpFields = `task_id,run_id,round,member_id,bridge_json,launch_json,dispatch_json,receipt_json,bridge_closed,cleanup`

func acpByID(ctx context.Context, tx *sql.Tx, id ports.RequestID) (acpRow, error) {
	return scanACP(tx.QueryRowContext(ctx, "SELECT "+acpFields+" FROM acpx_reviews WHERE request_id=?", id))
}

func matchACP(row acpRow, i ports.ACPIntent) bool {
	b := i.Binding
	member := ""
	if b.MemberID != nil {
		member = *b.MemberID
	}
	return row.task == b.Run.Task.ID && row.run == b.Run.RunID && row.round == b.Round && row.member == member
}

func (s *Local) acpOwner(ctx context.Context, tx *sql.Tx, i ports.ACPIntent) error {
	b := i.Binding
	if s.inspector == nil {
		return record.Error(ports.ErrUnsupportedCapability)
	}
	t, _, e := s.owned(ctx, tx, b.Run, false)
	if e != nil {
		return e
	}
	if t.Reviewer == nil || (len(t.Reviewer.Members) > 0) != (b.MemberID != nil) {
		return record.Error(ports.ErrBindingChanged)
	}
	if b.MemberID == nil {
		if t.Reviewer.Digest != b.ConfigSHA {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	}
	if _, e = s.ownedGroup(ctx, tx, b, false); e != nil {
		return e
	}
	table, _, e := reviewTable(b.Phase)
	if e != nil {
		return e
	}
	var running bool
	if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+table+` WHERE group_id=? AND member_id=? AND state='running')`, b.GroupID, b.MemberID).Scan(&running); e != nil {
		return e
	}
	if !running {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

func (s *Local) BeginACP(ctx context.Context, i ports.ACPIntent) error {
	if i.RequestID == "" || i.Binding.Round < 1 || !json.Valid(i.Bridge) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if e := s.acpOwner(ctx, tx, i); e != nil {
			return e
		}
		var pending bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND "+acpUnresolved+")", i.Binding.Run.Task.ID).Scan(&pending); e != nil {
			return e
		}
		if pending {
			return record.Error(ports.ErrACPXDeliveryUnknown)
		}
		member := ""
		if i.Binding.MemberID != nil {
			member = *i.Binding.MemberID
		}
		return affectedRow(tx, ctx, ports.ErrRequestConflict, `INSERT INTO acpx_reviews(request_id,task_id,run_id,round,bridge_json,member_id)
			VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, i.RequestID, i.Binding.Run.Task.ID, i.Binding.Run.RunID, i.Binding.Round, string(i.Bridge), member)
	})
}

type acpLaunch struct {
	ID        string         `json:"launch_id,omitempty"`
	PID       int            `json:"pid"`
	PGID      int            `json:"group_id"`
	Birth     string         `json:"birth"`
	Witnesses map[int]string `json:"witnesses,omitempty"`
}

func (s *Local) RecordACPLaunch(ctx context.Context, i ports.ACPIntent, w ports.ACPLaunchWitness) error {
	p := w.Process
	if !acpLaunchID.MatchString(w.LaunchID) || p.Leader.PID < 1 || p.PGID != p.Leader.PID || p.Leader.Birth == "" {
		return record.Error(ports.ErrInvalidEvidence)
	}
	launch := acpLaunch{ID: w.LaunchID, PID: p.Leader.PID, PGID: p.PGID, Birth: p.Leader.Birth}
	if e := launch.addWitnesses(p.Witnesses); e != nil {
		return e
	}
	doc, e := record.JSON(launch)
	if e != nil {
		return e
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		r, e := acpByID(ctx, tx, i.RequestID)
		if e != nil {
			return e
		}
		if !matchACP(r, i) || r.closed {
			return record.Error(ports.ErrBindingChanged)
		}
		if r.launch != nil {
			if *r.launch == doc {
				return nil
			}
			return record.Error(ports.ErrRequestConflict)
		}
		return affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE acpx_reviews SET launch_json=? WHERE request_id=? AND launch_json IS NULL AND bridge_closed=0", doc, i.RequestID)
	})
}

func (l *acpLaunch) addWitnesses(witnesses []ports.ProcessIdentity) error {
	if l.Witnesses == nil {
		l.Witnesses = map[int]string{}
	}
	l.Witnesses[l.PID] = l.Birth
	for _, w := range witnesses {
		if w.PID < 1 || w.Birth == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if prior := l.Witnesses[w.PID]; prior != "" && prior != w.Birth {
			return record.Error(ports.ErrBindingChanged)
		}
		l.Witnesses[w.PID] = w.Birth
	}
	return nil
}

func (r acpRow) boundLaunch(d ports.ACPDispatch) (acpLaunch, error) {
	if !matchACP(r, d.Intent) || r.launch == nil {
		return acpLaunch{}, record.Error(ports.ErrBindingChanged)
	}
	launch, e := record.Decode[acpLaunch](*r.launch)
	if e != nil {
		return launch, e
	}
	if !acpLaunchID.MatchString(d.LaunchID) || launch.ID != d.LaunchID ||
		launch.PID != d.Process.Leader.PID || launch.PGID != d.Process.PGID || launch.Birth != d.Process.Leader.Birth {
		return launch, record.Error(ports.ErrBindingChanged)
	}
	return launch, nil
}

func acpDispatchDocument(d ports.ACPDispatch) (string, error) {
	native, e := record.Decode[record.Object](string(d.Native))
	if e != nil || native == nil || d.RecordID == "" {
		return "", record.Error(ports.ErrInvalidEvidence)
	}
	if record.Get[string](native, "launch_id") != d.LaunchID ||
		(native["record_id"] != nil && record.Get[string](native, "record_id") != d.RecordID) {
		return "", record.Error(ports.ErrBindingChanged)
	}
	delete(native, capabilityDetail)
	if e = native.Set("record_id", d.RecordID); e != nil {
		return "", e
	}
	if d.SessionID != nil {
		if native["session_id"] != nil && !record.Equal(record.Get[*string](native, "session_id"), d.SessionID) {
			return "", record.Error(ports.ErrBindingChanged)
		}
		if e = native.Set("session_id", d.SessionID); e != nil {
			return "", e
		}
	}
	return record.JSON(native)
}

func (r acpRow) boundDispatch(d ports.ACPDispatch) error {
	if r.dispatch == nil {
		return record.Error(ports.ErrBindingChanged)
	}
	doc, e := acpDispatchDocument(d)
	if e != nil {
		return e
	}
	saved, e := record.Decode[record.Object](*r.dispatch)
	if e != nil {
		return e
	}
	delete(saved, capabilityDetail)
	prior, e := record.JSON(saved)
	if e != nil {
		return e
	}
	if doc != prior {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

func (s *Local) AuthorizeACPDispatch(ctx context.Context, d ports.ACPDispatch) error {
	doc, e := acpDispatchDocument(d)
	if e != nil {
		return e
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if e := s.acpOwner(ctx, tx, d.Intent); e != nil {
			return e
		}
		r, e := acpByID(ctx, tx, d.Intent.RequestID)
		if e != nil {
			return e
		}
		if r.closed || r.cleanup != "pending" {
			return record.Error(ports.ErrBindingChanged)
		}
		launch, e := r.boundLaunch(d)
		if e != nil {
			return e
		}
		if r.dispatch != nil {
			return record.Error(ports.ErrACPXDeliveryUnknown)
		}
		if e = launch.addWitnesses(d.Process.Witnesses); e != nil {
			return e
		}
		encoded, e := record.JSON(launch)
		if e != nil {
			return e
		}
		if binding := capabilityBinding(d.Intent.Binding.Run, d.Intent.Binding.ConfigSHA, s.instance); binding != nil {
			fields, e := record.Decode[record.Object](doc)
			if e != nil {
				return e
			}
			if e = fields.Set(capabilityDetail, binding); e != nil {
				return e
			}
			doc, e = record.JSON(fields)
			if e != nil {
				return e
			}
		}
		return affectedRow(tx, ctx, ports.ErrBindingChanged, `UPDATE acpx_reviews SET dispatch_json=?,launch_json=? WHERE request_id=? AND dispatch_json IS NULL AND bridge_closed=0`, doc, encoded, d.Intent.RequestID)
	})
}

func (s *Local) RecordACPAck(ctx context.Context, d ports.ACPDispatch, stage string, applied bool) error {
	if stage != "launch" && stage != "dispatch" {
		return record.Error(ports.ErrUsage)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		row, e := acpByID(ctx, tx, d.Intent.RequestID)
		if e != nil {
			return e
		}
		if e = row.bindAck(d, stage); e != nil {
			return e
		}
		exists, e := acpAckExists(ctx, tx, row, d.Intent.RequestID, stage, false)
		if e != nil {
			return e
		}
		if exists {
			return record.Error(ports.ErrRequestConflict)
		}
		_, e = s.event(ctx, tx, row.task, &row.run, "acpx_ack", map[string]any{
			"request_id": d.Intent.RequestID, "launch_id": d.LaunchID, "record_id": d.RecordID, "stage": stage, "applied": applied})
		return e
	})
}

func (s *Local) RecordACPReceipt(ctx context.Context, r ports.ACPReceipt) error {
	if s.codec == nil || !json.Valid(r.Receipt) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	doc, e := s.codec.CanonicalJSON(r.Receipt)
	if e != nil {
		return e
	}
	receipt, e := record.Decode[record.Object](string(doc))
	if e != nil {
		return e
	}
	delivery := record.Get[string](receipt, "delivery")
	switch delivery {
	case "unsent", "finished", "failed", "unknown":
	default:
		return record.Error(ports.ErrInvalidEvidence)
	}
	if (r.State == ports.EffectUnknown && delivery != "unknown") || (r.State == ports.EffectNotIssued && delivery != "unsent") {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		d := r.Dispatch
		i := d.Intent
		row, e := acpByID(ctx, tx, i.RequestID)
		if e != nil {
			return e
		}
		if !matchACP(row, i) || (row.dispatch == nil && (delivery != "unsent" || r.State != ports.EffectNotIssued)) {
			return record.Error(ports.ErrBindingChanged)
		}
		if row.launch != nil || d.LaunchID != "" {
			if _, e = row.boundLaunch(d); e != nil {
				return e
			}
		}
		if row.dispatch != nil {
			if e = row.boundDispatch(d); e != nil {
				return e
			}
		}
		if row.receipt != nil {
			prior, e := s.codec.CanonicalJSON(record.Document(*row.receipt))
			if e != nil {
				return e
			}
			if string(prior) != string(doc) {
				return record.Error(ports.ErrRequestConflict)
			}
			return nil
		}
		if e = affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE acpx_reviews SET receipt_json=? WHERE request_id=? AND receipt_json IS NULL", string(doc), i.RequestID); e != nil {
			return e
		}
		b := i.Binding.Run
		binding := capabilityBinding(b, i.Binding.ConfigSHA, s.instance)
		if binding == nil || row.dispatch == nil || !r.Accepted || r.State != ports.EffectApplied {
			return nil
		}
		fields, e := record.Decode[record.Object](*row.dispatch)
		if e != nil {
			return e
		}
		frozen := record.Get[*capabilityEvidence](fields, capabilityDetail)
		want, e := record.JSON(binding)
		if e != nil {
			return e
		}
		prior, e := record.JSON(frozen)
		if e != nil {
			return e
		}
		if want != prior {
			return nil
		}
		// The durable receipt and its witness event commit together. The source
		// validation also checks the correlated request, launch and native turn.
		ref := ports.EventRef{SourceInstance: s.instance, TaskID: row.task, RunID: &row.run}
		var at float64
		e = tx.QueryRowContext(ctx, `SELECT id,created_at FROM events WHERE task_id=? AND run_id=?
			AND kind='acpx_ack' AND json_extract(detail_json,'$.request_id')=?
			AND json_extract(detail_json,'$.launch_id')=? AND json_extract(detail_json,'$.stage')='dispatch'
			AND json_extract(detail_json,'$.applied')=1 ORDER BY id DESC LIMIT 1`,
			row.task, row.run, i.RequestID, d.LaunchID).Scan(&ref.ID, &at)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		// The SQLite event source and node-journal incarnation are
		// independent identities. Validate the native receipt against
		// the local source and retain the original node binding below.
		local := r
		local.Dispatch.Intent.Binding.Run.Task.Node = nil
		if _, e = provider.ACPWitness(local, ref, record.Time(at)); e != nil {
			return nil
		}
		_, e = s.event(ctx, tx, row.task, &row.run, "acpx_capability_witness", map[string]any{
			"request_id": i.RequestID, "ack_event_id": ref.ID, capabilityDetail: binding,
		})
		return e
	})
}

func (s *Local) RecordACPCleanup(ctx context.Context, id ports.RequestID, process ports.ProcessDisposition, closed bool) error {
	state := "cleanup_blocked"
	switch process {
	case ports.ProcessAbsent:
		state = "verified_gone"
	case ports.ProcessExited, ports.ProcessOther:
		state = "verified_gone"
	case ports.ProcessLive, ports.ProcessUnknown:
	default:
		return record.Error(ports.ErrUsage)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		return affectedRow(tx, ctx, ports.ErrBindingChanged, `UPDATE acpx_reviews SET cleanup=CASE WHEN cleanup IN ('verified_gone','no_process') THEN cleanup
			WHEN launch_json IS NULL AND ?='verified_gone' THEN 'no_process' ELSE ? END,bridge_closed=max(bridge_closed,?)
			WHERE request_id=? AND (NOT ? OR ?='verified_gone' OR cleanup IN ('verified_gone','no_process'))`, state, state, closed, id, closed, state)
	})
}

func (s *Local) UnsettledACP(ctx context.Context, task ports.TaskID) (out *ports.ACPReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var id ports.RequestID
		e := tx.QueryRowContext(ctx, "SELECT request_id FROM acpx_reviews WHERE task_id=? AND "+acpUnresolved+" ORDER BY rowid DESC LIMIT 1", task).Scan(&id)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		r, e := acpByID(ctx, tx, id)
		if e != nil {
			return e
		}
		t, e := s.task(ctx, tx, task)
		if e != nil {
			return e
		}
		run, e := s.run(ctx, tx, t, r.run)
		if e != nil {
			return e
		}
		b := ports.ReviewerRequestBinding{Run: run.Binding, Round: r.round}
		if r.member != "" {
			b.MemberID = &r.member
		}
		result := &ports.ACPReceipt{Dispatch: ports.ACPDispatch{Intent: ports.ACPIntent{RequestID: id, Binding: b, Bridge: record.Document(r.bridge)}}, State: ports.EffectUnknown}
		if r.launch != nil {
			launch, e := record.Decode[acpLaunch](*r.launch)
			if e != nil {
				return e
			}
			result.Dispatch.LaunchID = launch.ID
			result.Dispatch.Process = ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: launch.PID, Birth: launch.Birth}, PGID: launch.PGID}
			for pid, birth := range launch.Witnesses {
				result.Dispatch.Process.Witnesses = append(result.Dispatch.Process.Witnesses, ports.ProcessIdentity{PID: pid, Birth: birth})
			}
			sort.Slice(result.Dispatch.Process.Witnesses, func(i, j int) bool {
				return result.Dispatch.Process.Witnesses[i].PID < result.Dispatch.Process.Witnesses[j].PID
			})
		}
		if r.dispatch != nil {
			native, e := record.Decode[record.Object](*r.dispatch)
			if e != nil {
				return e
			}
			result.Dispatch.Native = record.Document(*r.dispatch)
			result.Dispatch.RecordID = record.Get[string](native, "record_id")
			result.Dispatch.SessionID = record.Get[*string](native, "session_id")
		}
		if r.receipt != nil {
			result.Receipt = record.Document(*r.receipt)
		}
		out = result
		return nil
	})
	return
}

func (r acpRow) bindAck(d ports.ACPDispatch, stage string) error {
	if r.closed || r.cleanup != "pending" {
		return record.Error(ports.ErrBindingChanged)
	}
	if _, e := r.boundLaunch(d); e != nil {
		return e
	}
	if stage == "dispatch" {
		return r.boundDispatch(d)
	}
	if len(d.Native) > 0 {
		native, e := record.Decode[record.Object](string(d.Native))
		if e != nil || record.Get[string](native, "launch_id") != d.LaunchID {
			return record.Error(ports.ErrBindingChanged)
		}
	}
	return nil
}

func acpAckExists(ctx context.Context, tx *sql.Tx, row acpRow, id ports.RequestID, stage string, includeIntent bool) (bool, error) {
	var exists bool
	e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=?
		AND (kind='acpx_ack' OR (? AND kind='acpx_ack_intent'))
		AND json_extract(detail_json,'$.request_id')=? AND json_extract(detail_json,'$.stage')=?)`,
		row.task, row.run, includeIntent, id, stage).Scan(&exists)
	return exists, e
}

// WithACPAck runs the already-authorized bridge acknowledgement while the
// same writer excludes STOP. The launch or dispatch record must be durable
// before entry. An ambiguous write leaves the original intent outstanding.
func (s *Local) WithACPAck(ctx context.Context, d ports.ACPDispatch, stage string, write func(context.Context) error) error {
	if write == nil || (stage != "launch" && stage != "dispatch") {
		return record.Error(ports.ErrUsage)
	}
	validate := func(tx *sql.Tx) (acpRow, error) {
		if e := s.acpOwner(ctx, tx, d.Intent); e != nil {
			return acpRow{}, e
		}
		row, e := acpByID(ctx, tx, d.Intent.RequestID)
		if e != nil {
			return row, e
		}
		if row.receipt != nil || (stage == "launch" && row.dispatch != nil) {
			return row, record.Error(ports.ErrACPXDeliveryUnknown)
		}
		return row, row.bindAck(d, stage)
	}
	data := map[string]any{"request_id": d.Intent.RequestID, "launch_id": d.LaunchID, "record_id": d.RecordID, "stage": stage}
	if e := s.write(ctx, func(tx *sql.Tx) error {
		row, e := validate(tx)
		if e != nil {
			return e
		}
		pending, e := acpAckExists(ctx, tx, row, d.Intent.RequestID, stage, true)
		if e != nil {
			return e
		}
		if pending {
			return record.Error(ports.ErrACPXDeliveryUnknown)
		}
		_, e = s.event(ctx, tx, row.task, &row.run, "acpx_ack_intent", data)
		return e
	}); e != nil {
		return e
	}
	attempted := false
	e := s.write(ctx, func(tx *sql.Tx) error {
		row, e := validate(tx)
		if e != nil {
			return e
		}
		recorded, e := acpAckExists(ctx, tx, row, d.Intent.RequestID, stage, false)
		if e != nil {
			return e
		}
		if recorded {
			return record.Error(ports.ErrACPXDeliveryUnknown)
		}
		attempted = true
		if e = write(ctx); e != nil {
			return e
		}
		data["applied"] = true
		_, e = s.event(ctx, tx, row.task, &row.run, "acpx_ack", data)
		return e
	})
	if e != nil && attempted {
		return record.Error(ports.ErrACPXDeliveryUnknown)
	}
	return e
}

// ACPReviewStatus projects only public receipt attributes, preferring an
// unresolved review over a newer settled one as the historical reader did.
func (s *Local) ACPReviewStatus(ctx context.Context, task ports.TaskID, liveRun *ports.RunID) (out map[string]any, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		r, err := scanACP(tx.QueryRowContext(ctx, "SELECT "+acpFields+" FROM acpx_reviews WHERE task_id=? ORDER BY "+acpUnresolved+" DESC,rowid DESC LIMIT 1", task))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = map[string]any{"run_id": r.run, "round": r.round, "dispatch_recorded": r.dispatch != nil,
			"group_cleanup": r.cleanup, "execution_cleanup_verified": r.closed,
			"transport": nil, "cancel_requested": nil, "cancel_written": nil, "cancel_acknowledged": nil}
		if r.member != "" {
			out["member_id"] = r.member
		}
		delivery := "unsent"
		if r.dispatch != nil {
			delivery = "unknown"
		}
		if r.receipt == nil {
			if liveRun != nil && *liveRun == r.run {
				delivery = "pending"
				if r.dispatch != nil {
					delivery = "approval_recorded"
				}
			}
		} else {
			receipt, err := record.Decode[record.Object](*r.receipt)
			if err != nil {
				return err
			}
			switch v := record.Get[string](receipt, "delivery"); v {
			case "unsent", "finished", "failed", "unknown":
				delivery = v
			default:
				delivery = "unknown"
			}
			switch v := record.Get[string](receipt, "transport"); v {
			case "not_dispatched", "response", "rpc_error", "no_response":
				out["transport"] = v
			}
			for _, key := range []string{"cancel_requested", "cancel_written", "cancel_acknowledged"} {
				out[key] = record.Get[*bool](receipt, key)
			}
		}
		out["delivery"] = delivery
		return nil
	})
	return
}
