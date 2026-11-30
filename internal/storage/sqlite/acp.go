package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var _ ports.ACPJournal = (*Local)(nil)

const acpUnresolved = `(bridge_closed=0 OR (dispatch_json IS NOT NULL AND receipt_json IS NULL) OR json_extract(receipt_json,'$.delivery')='unknown')`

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

func (s *Local) RecordACPLaunch(ctx context.Context, i ports.ACPIntent, p ports.ProcessGroup) error {
	bridge, e := record.Decode[record.Object](string(i.Bridge))
	if e != nil {
		return e
	}
	return s.RecordACPLaunchWitness(ctx, i, p, record.Get[string](bridge, "launch_id"))
}

// RecordACPLaunchWitness retains the bridge's native launch identity along
// with the PID-birth and process group observation.
func (s *Local) RecordACPLaunchWitness(ctx context.Context, i ports.ACPIntent, p ports.ProcessGroup, launchID string) error {
	if !queueUUID.MatchString(launchID) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if p.Leader.PID < 1 || p.PGID < 1 || p.Leader.Birth == "" {
		return record.Error(ports.ErrInvalidEvidence)
	}
	launch := acpLaunch{PID: p.Leader.PID, PGID: p.PGID, Birth: p.Leader.Birth, Witnesses: map[int]string{p.Leader.PID: p.Leader.Birth}}
	for _, w := range p.Witnesses {
		if w.PID < 1 || w.Birth == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if prior := launch.Witnesses[w.PID]; prior != "" && prior != w.Birth {
			return record.Error(ports.ErrBindingChanged)
		}
		launch.Witnesses[w.PID] = w.Birth
	}
	launch.ID = launchID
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

func (s *Local) AuthorizeACPDispatch(ctx context.Context, d ports.ACPDispatch) error {
	i := d.Intent
	native, e := record.Decode[record.Object](string(d.Native))
	if e != nil || native == nil || d.RecordID == "" {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if e = native.Set("record_id", d.RecordID); e != nil {
		return e
	}
	if d.SessionID != nil {
		if e = native.Set("session_id", d.SessionID); e != nil {
			return e
		}
	}
	doc, e := record.JSON(native)
	if e != nil {
		return e
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if e := s.acpOwner(ctx, tx, i); e != nil {
			return e
		}
		r, e := acpByID(ctx, tx, i.RequestID)
		if e != nil {
			return e
		}
		if !matchACP(r, i) || r.launch == nil || r.closed || r.cleanup != "pending" {
			return record.Error(ports.ErrBindingChanged)
		}
		if r.dispatch != nil {
			return record.Error(ports.ErrACPXDeliveryUnknown)
		}
		launch, e := record.Decode[acpLaunch](*r.launch)
		if e != nil {
			return e
		}
		if launch.PID != d.Process.Leader.PID || launch.PGID != d.Process.PGID || launch.Birth != d.Process.Leader.Birth ||
			(!queueUUID.MatchString(launch.ID) || launch.ID != record.Get[string](native, "launch_id")) {
			return record.Error(ports.ErrBindingChanged)
		}
		if launch.Witnesses == nil {
			launch.Witnesses = map[int]string{launch.PID: launch.Birth}
		}
		for _, w := range d.Process.Witnesses {
			if w.PID < 1 || w.Birth == "" {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if prior := launch.Witnesses[w.PID]; prior != "" && prior != w.Birth {
				return record.Error(ports.ErrBindingChanged)
			}
			launch.Witnesses[w.PID] = w.Birth
		}
		encoded, e := record.JSON(launch)
		if e != nil {
			return e
		}
		return affectedRow(tx, ctx, ports.ErrBindingChanged, `UPDATE acpx_reviews SET dispatch_json=?,launch_json=? WHERE request_id=? AND dispatch_json IS NULL AND bridge_closed=0`, doc, encoded, i.RequestID)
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
		if !matchACP(row, d.Intent) || row.closed || row.launch == nil || (stage == "dispatch" && row.dispatch == nil) {
			return record.Error(ports.ErrBindingChanged)
		}
		var exists bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='acpx_ack'
			AND json_extract(detail_json,'$.request_id')=? AND json_extract(detail_json,'$.stage')=?)`, row.task, row.run, d.Intent.RequestID, stage).Scan(&exists); e != nil {
			return e
		}
		if exists {
			return record.Error(ports.ErrRequestConflict)
		}
		_, e = s.event(ctx, tx, row.task, &row.run, "acpx_ack", map[string]any{"request_id": d.Intent.RequestID, "record_id": d.RecordID, "stage": stage, "applied": applied})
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
	return s.write(ctx, func(tx *sql.Tx) error {
		i := r.Dispatch.Intent
		row, e := acpByID(ctx, tx, i.RequestID)
		if e != nil {
			return e
		}
		if !matchACP(row, i) || (row.dispatch == nil && r.State != ports.EffectNotIssued) {
			return record.Error(ports.ErrBindingChanged)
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
		delivery, e := record.Decode[record.Object](string(doc))
		if e != nil || record.Get[string](delivery, "delivery") == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		return affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE acpx_reviews SET receipt_json=? WHERE request_id=? AND receipt_json IS NULL", string(doc), i.RequestID)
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
			WHEN launch_json IS NULL AND ?='verified_gone' THEN 'no_process' ELSE ? END,bridge_closed=max(bridge_closed,?) WHERE request_id=?`, state, state, closed, id)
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
			result.Dispatch.Process = ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: launch.PID, Birth: launch.Birth}, PGID: launch.PGID}
			for pid, birth := range launch.Witnesses {
				result.Dispatch.Process.Witnesses = append(result.Dispatch.Process.Witnesses, ports.ProcessIdentity{PID: pid, Birth: birth})
			}
		}
		if r.dispatch != nil {
			result.Dispatch.Native = record.Document(*r.dispatch)
		}
		if r.receipt != nil {
			result.Receipt = record.Document(*r.receipt)
		}
		out = result
		return nil
	})
	return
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
		if !matchACP(row, d.Intent) || row.closed || row.cleanup != "pending" || row.launch == nil ||
			(stage == "dispatch" && row.dispatch == nil) {
			return row, record.Error(ports.ErrBindingChanged)
		}
		launch, e := record.Decode[acpLaunch](*row.launch)
		if e != nil {
			return row, e
		}
		if launch.PID != d.Process.Leader.PID || launch.PGID != d.Process.PGID || launch.Birth != d.Process.Leader.Birth {
			return row, record.Error(ports.ErrBindingChanged)
		}
		if stage == "dispatch" {
			doc, e := record.Decode[record.Object](*row.dispatch)
			if e != nil {
				return row, e
			}
			if d.RecordID == "" || d.RecordID != record.Get[string](doc, "record_id") {
				return row, record.Error(ports.ErrBindingChanged)
			}
		}
		return row, nil
	}
	data := map[string]any{"request_id": d.Intent.RequestID, "record_id": d.RecordID, "stage": stage}
	if e := s.write(ctx, func(tx *sql.Tx) error {
		row, e := validate(tx)
		if e != nil {
			return e
		}
		var attempted bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind IN ('acpx_ack','acpx_ack_intent')
			AND json_extract(detail_json,'$.request_id')=? AND json_extract(detail_json,'$.stage')=?)`, row.task, row.run, d.Intent.RequestID, stage).Scan(&attempted); e != nil {
			return e
		}
		if attempted {
			return record.Error(ports.ErrACPXDeliveryUnknown)
		}
		_, e = s.event(ctx, tx, row.task, &row.run, "acpx_ack_intent", data)
		return e
	}); e != nil {
		return e
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		row, e := validate(tx)
		if e != nil {
			return e
		}
		if e = write(ctx); e != nil {
			return record.Error(ports.ErrACPXDeliveryUnknown)
		}
		data["applied"] = true
		_, e = s.event(ctx, tx, row.task, &row.run, "acpx_ack", data)
		return e
	})
}
