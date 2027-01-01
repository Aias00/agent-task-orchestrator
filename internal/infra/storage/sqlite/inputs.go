package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.TaskMaterialTx = (*Local)(nil)

type inputRow struct {
	input ports.InputRecord
	doc   json.RawMessage
}

func inputs(ctx context.Context, tx *sql.Tx, id ports.TaskID) ([]inputRow, error) {
	return readRows(ctx, tx, func(row scanner) (inputRow, error) {
		var doc string
		if err := row.Scan(&doc); err != nil {
			return inputRow{}, err
		}
		r, err := record.DecodeInput(doc)
		return inputRow{input: r, doc: record.Document(doc)}, err
	}, `SELECT detail_json FROM events WHERE task_id=? AND kind='task_input_stored' ORDER BY id`, id)
}

func inputRecords(rows []inputRow) []ports.InputRecord {
	out := make([]ports.InputRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.input)
	}
	return out
}

// Landing holds the exclusive lease through the Git operation. Input writers
// already own the SQLite write transaction and must never wait for the lease.
func (s *Local) landingInputLock(ctx context.Context, id ports.TaskID, exclusive bool) (ports.FileLease, error) {
	path := filepath.Join(s.path+".landing-inputs", string(record.Digest([]byte(id))))
	return lock(ctx, path, exclusive, false)
}

// LockLandingInputs serializes the prefix check with any earlier saveInput
// still committing. The immediate transaction ends before any Git work starts.
func (s *Local) LockLandingInputs(ctx context.Context, expected ports.TaskRecord, bound *ports.InputSnapshot) (ports.FileLease, error) {
	id := expected.Summary.Task.ID
	lease, err := s.landingInputLock(ctx, id, true)
	if err != nil {
		return nil, err
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		p := t.Product
		if t.Revision != expected.Revision || p == nil || expected.Product == nil ||
			p.ID != expected.Product.ID || p.Run.RunID != expected.Product.Run.RunID {
			return record.Error(ports.ErrBindingChanged)
		}
		rows, err := inputs(ctx, tx, id)
		if err != nil {
			return err
		}
		rev := ports.Revision(len(rows))
		if p.InputRevision == nil && rev != 0 || p.InputRevision != nil && *p.InputRevision != rev ||
			bound != nil && bound.Revision != rev {
			return record.Error(ports.ErrInputPending)
		}
		digest, err := s.inputSnapshotDigest(rows)
		if err != nil {
			return err
		}
		if p.InputRevision != nil && (p.InputSHA256 == nil || *p.InputSHA256 != digest) ||
			p.InputRevision == nil && p.InputSHA256 != nil && *p.InputSHA256 != digest ||
			bound != nil && bound.Digest != digest {
			return record.Error(ports.ErrInputPending)
		}
		return nil
	})
	if err != nil {
		lease.Release()
		return nil, err
	}
	return lease, nil
}

func (s *Local) saveInput(ctx context.Context, tx *sql.Tx, localTask ports.TaskID, r ports.InputRecord) error {
	lease, err := s.landingInputLock(ctx, localTask, false)
	if err != nil {
		return err
	}
	defer lease.Release()
	doc, err := record.EncodeInput(r)
	if err != nil {
		return err
	}
	ref, err := s.event(ctx, tx, localTask, nil, "task_input_stored", record.Document(doc))
	if err != nil || r.Repair == nil || r.Repair.Generation != nil || r.Repair.Run == "" || r.Repair.Product == "" || r.Repair.Task != r.TaskID || r.Repair.Final != nil {
		return err
	}
	var active *ports.RunID
	if err = tx.QueryRowContext(ctx, "SELECT active_run_id FROM tasks WHERE id=?", localTask).Scan(&active); err != nil || active == nil {
		return err
	}
	b, err := s.existingLedger(ctx, tx, localTask, *active)
	if err != nil || b == nil || b.Head.Location.Key.Parent != "" {
		return err
	}
	_, err = s.journalDecision(ctx, tx, ports.BudgetEvent{Run: *b, Step: ports.BudgetNewReview, Receipt: ref.ID, Repair: r.Repair})
	return err
}

func (s *Local) AppendInput(ctx context.Context, b ports.TaskBinding, actor ports.PrincipalID, origin ports.Origin, req ports.InputAddRequest) (result ports.InputRecord, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, b.ID)
		if e != nil {
			return e
		}
		if !taskBindingMatches(t.Summary.Task, b) {
			return record.Error(ports.ErrBindingChanged)
		}
		rows, e := inputs(ctx, tx, b.ID)
		if e != nil {
			return e
		}
		records := inputRecords(rows)
		r, created, e := record.AppendInput(s.codec, records, b.ID, actor, origin, req, func() error {
			if err := requireCurrentTask(ctx, tx, b.ID); err != nil {
				return err
			}
			if publicationSendPending(t) {
				return record.Error(ports.ErrBusy)
			}
			if p := req.ExpectedProduct; p != nil {
				if b.Kind != ports.StandaloneTask || t.Summary.Task.Kind != ports.StandaloneTask {
					return record.Error(ports.ErrUsage)
				}
				if err := task.ValidateStandaloneDecision(t.TaskRecord, p); err != nil {
					return err
				}
				if t.active == nil || *t.active != p.RunID {
					return record.Error(ports.ErrProductChanged)
				}
				if t.Stop {
					return record.Error(ports.ErrStopped)
				}
				if t.Summary.State != "blocked" {
					return record.Error(ports.ErrNotResumable)
				}
			}
			if t.Summary.State == "completed" || t.Summary.ForegroundClosure != nil {
				return record.Error(ports.ErrInputTaskCompleted)
			}
			if req.Withdraws != "" {
				rev, e := contract.ValidateInputTarget(records, req.Withdraws, "")
				if e != nil {
					return e
				}
				var offered bool
				if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events offer WHERE offer.task_id=? AND
					((offer.kind='native_input_offered' AND json_extract(offer.detail_json,'$.input_id')=? AND
					 NOT EXISTS(SELECT 1 FROM events outcome WHERE outcome.task_id=offer.task_id AND outcome.run_id=offer.run_id
					 AND outcome.id>offer.id AND outcome.kind='native_input_rejected'
					 AND json_extract(outcome.detail_json,'$.input_id')=json_extract(offer.detail_json,'$.input_id')))
					 OR (offer.kind='task_input_offer' AND json_extract(offer.detail_json,'$.revision')>=?)))`,
					b.ID, req.Withdraws, rev).Scan(&offered); e != nil {
					return e
				}
				if offered {
					return record.Error(ports.ErrInputRebuildRequired)
				}
			}
			return nil
		})
		if e != nil {
			return e
		}
		result = r
		if created {
			return s.saveInput(ctx, tx, b.ID, r)
		}
		return nil
	})
	return
}

func (s *Local) StoredInputs(ctx context.Context, id ports.TaskID) (out []ports.InputRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, e := inputs(ctx, tx, id)
		out = inputRecords(rows)
		return e
	})
	return
}

func (s *Local) SyncInputs(ctx context.Context, b ports.RunBinding, incoming []ports.InputRecord) error {
	local := b.Task
	if local.LocalTaskID != nil && *local.LocalTaskID != "" {
		local.ID = *local.LocalTaskID
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, local.ID)
		if e != nil {
			return e
		}
		if !taskBindingMatches(t.Summary.Task, local) || (b.RunID != "" && (t.active == nil || *t.active != b.RunID)) {
			return record.Error(ports.ErrBindingChanged)
		}
		rows, e := inputs(ctx, tx, local.ID)
		if e != nil {
			return e
		}
		if len(incoming) < len(rows) || len(incoming) > 64 {
			return record.Error(ports.ErrBindingChanged)
		}
		if len(incoming) > len(rows) && publicationSendPending(t) {
			return record.Error(ports.ErrBusy)
		}
		total := 0
		for i, r := range incoming {
			if e = record.VerifyInput(s.codec, r, b.Task.ID, ports.Revision(i+1)); e != nil {
				return e
			}
			total += r.Bytes
			if total > 24*1024 {
				return record.Error(ports.ErrInputLimit)
			}
			if i < len(rows) {
				normalized, _ := record.EncodeInput(r)
				prior, _ := record.EncodeInput(rows[i].input)
				if normalized != prior {
					return record.Error(ports.ErrBindingChanged)
				}
				continue
			}
			if e = s.saveInput(ctx, tx, local.ID, r); e != nil {
				return e
			}
		}
		if t.Summary.State == "completed" || (t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrHostFinalizationPending) {
			covered := ports.Revision(0)
			if t.Product != nil && t.Product.InputRevision != nil {
				covered = *t.Product.InputRevision
			}
			if ports.Revision(len(incoming)) > covered {
				var product any
				if t.Product != nil {
					doc, e := record.Decode[map[string]json.RawMessage](string(t.Product.Document))
					if e != nil {
						return e
					}
					delete(doc, "host_finalization")
					value, e := record.JSON(doc)
					if e != nil {
						return e
					}
					product = value
				}
				state, reason := "blocked", ports.ErrInputPending
				if t.Stop {
					state, reason = "stopped", ports.ErrStopped
				}
				if _, e = s.event(ctx, tx, local.ID, t.active, "task_input_continuation_required", map[string]any{"revision": len(incoming), "covered_revision": covered}); e != nil {
					return e
				}
				return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET status=?,reason=?,product_json=?,acceptance_json=NULL,
					stage_json='{"stage_id":"input_pending","steps":[]}',revision=revision+1,updated_at=? WHERE id=? AND revision=?`,
					state, reason, product, record.Now(), local.ID, t.Revision)
			}
		}
		return nil
	})
}

type snapshotDocument struct {
	Revision   ports.Revision    `json:"revision"`
	Digest     ports.SHA256      `json:"sha256"`
	IDs        []string          `json:"input_ids"`
	Generation *ports.Generation `json:"generation,omitempty"`
}

func (s *Local) inputSnapshotDigest(rows []inputRow) (ports.SHA256, error) {
	if s.codec == nil {
		return "", record.Error(ports.ErrInvalidJSON)
	}
	raw := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		raw = append(raw, row.doc)
	}
	encoded, err := record.JSON(raw)
	if err != nil {
		return "", err
	}
	canonical, err := s.codec.CanonicalJSON(record.Document(encoded))
	if err != nil {
		return "", err
	}
	return record.Digest(canonical), nil
}

func (s *Local) snapshot(ctx context.Context, tx *sql.Tx, b ports.RunBinding, rows []inputRow, create bool) (ports.InputSnapshot, error) {
	var out ports.InputSnapshot
	var doc string
	ref := ports.EventRef{TaskID: b.Task.ID, RunID: &b.RunID, SourceInstance: s.instance}
	err := tx.QueryRowContext(ctx, `SELECT id,detail_json FROM events WHERE task_id=? AND run_id=? AND kind='task_input_snapshot' ORDER BY id DESC LIMIT 1`, b.Task.ID, b.RunID).Scan(&ref.ID, &doc)
	if err == nil {
		d, e := record.Decode[snapshotDocument](doc)
		if e != nil {
			return out, e
		}
		if d.Revision < 0 || int(d.Revision) > len(rows) || len(d.IDs) != int(d.Revision) {
			return out, record.Error(ports.ErrStateCorrupt)
		}
		for i, id := range d.IDs {
			if id != rows[i].input.ID {
				return out, record.Error(ports.ErrBindingChanged)
			}
		}
		out = ports.InputSnapshot{Revision: d.Revision, Digest: d.Digest, Records: inputRecords(rows[:d.Revision]), Ref: &ref}
		return out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if !create {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	d := snapshotDocument{Revision: ports.Revision(len(rows)), IDs: make([]string, 0, len(rows)), Generation: b.Task.Generation}
	for _, row := range rows {
		d.IDs = append(d.IDs, row.input.ID)
	}
	var e error
	d.Digest, e = s.inputSnapshotDigest(rows)
	if e != nil {
		return out, e
	}
	ref, e = s.event(ctx, tx, b.Task.ID, &b.RunID, "task_input_snapshot", d)
	return ports.InputSnapshot{Revision: d.Revision, Digest: d.Digest, Records: inputRecords(rows), Ref: &ref}, e
}

func (s *Local) FreezeInputs(ctx context.Context, b ports.RunBinding) (out ports.InputSnapshot, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		if _, _, e := s.owned(ctx, tx, b, false); e != nil {
			return e
		}
		rows, e := inputs(ctx, tx, b.Task.ID)
		if e != nil {
			return e
		}
		out, e = s.snapshot(ctx, tx, b, rows, true)
		return e
	})
	return
}

func (s *Local) OfferInputs(ctx context.Context, b ports.RunBinding, snapshot ports.InputSnapshot, role ports.ProcessRole, member *string, prompt ports.SHA256) (ref ports.EventRef, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		if _, _, e := s.owned(ctx, tx, b, false); e != nil {
			return e
		}
		rows, e := inputs(ctx, tx, b.Task.ID)
		if e != nil {
			return e
		}
		saved, e := s.snapshot(ctx, tx, b, rows, false)
		if e != nil {
			return e
		}
		if saved.Revision != snapshot.Revision || saved.Digest != snapshot.Digest || (snapshot.Ref != nil && !reflect.DeepEqual(saved.Ref, snapshot.Ref)) {
			return record.Error(ports.ErrBindingChanged)
		}
		// Freeze is a historical selection. Verify the selected records still
		// exist in the active view before crossing the adapter boundary.
		for _, selected := range ports.ActiveInputs(saved.Records) {
			for _, late := range rows[saved.Revision:] {
				if late.input.Withdraws == selected.ID {
					return record.Error(ports.ErrStaleRequest)
				}
			}
		}
		if snapshot.Revision == 0 {
			return nil
		}
		ref, e = s.event(ctx, tx, b.Task.ID, &b.RunID, "task_input_offer", map[string]any{"revision": saved.Revision, "sha256": saved.Digest,
			"attempt": b.Attempt, "generation": b.Task.Generation, "recipient": role, "member_id": member, "state": "prepared_for_adapter", "prompt_sha256": prompt, "format_retry": nil})
		return e
	})
	return
}
