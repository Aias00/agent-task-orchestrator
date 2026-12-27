package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.LiveInputTx = (*Local)(nil)

const liveUnresolved = `SELECT offer.id,offer.run_id,offer.detail_json FROM events offer WHERE offer.task_id=? AND offer.kind='native_input_offered'
	AND NOT EXISTS(SELECT 1 FROM events result WHERE result.task_id=offer.task_id AND result.run_id=offer.run_id AND result.id>offer.id
	AND result.kind IN ('native_input_ack','native_input_rejected','native_input_reconciled')
	AND json_extract(result.detail_json,'$.input_id')=json_extract(offer.detail_json,'$.input_id')
	AND json_extract(result.detail_json,'$.turn_id')=json_extract(offer.detail_json,'$.turn_id')
	AND json_extract(result.detail_json,'$.thread_id')=json_extract(offer.detail_json,'$.thread_id')
	AND json_extract(result.detail_json,'$.authority.epoch') IS json_extract(offer.detail_json,'$.authority.epoch'))
	ORDER BY offer.id`

func appServer(doc ports.JSONDocument) bool {
	var wire struct {
		Contract struct{ Agent struct{ Transport string } } `json:"worker_contract"`
	}
	return json.Unmarshal(doc, &wire) == nil && wire.Contract.Agent.Transport == "app_server"
}

func (s *Local) GrantLiveInput(ctx context.Context, g ports.LiveInputGrant) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, g.Run.Task.ID)
		if e != nil {
			return e
		}
		if t.Stop || t.active == nil || *t.active != g.Run.RunID || !taskBindingMatches(t.Summary.Task, g.Run.Task) {
			return record.Error(ports.ErrBindingChanged)
		}
		if !appServer(t.Spec.Document) {
			return record.Error(ports.ErrUnsupportedCapability)
		}
		r, e := s.run(ctx, tx, t, g.Run.RunID)
		if e != nil {
			return e
		}
		if r.State != ports.RunRunning {
			return record.Error(ports.ErrStopped)
		}
		rows, e := inputs(ctx, tx, g.Run.Task.ID)
		if e != nil {
			return e
		}
		snapshot, e := s.snapshot(ctx, tx, g.Run, rows, false)
		if e != nil {
			return e
		}
		if len(g.Records) > len(rows) {
			return record.Error(ports.ErrBindingChanged)
		}
		for j, in := range g.Records {
			if in.ID != rows[j].input.ID || in.Digest != rows[j].input.Digest || in.Revision != rows[j].input.Revision {
				return record.Error(ports.ErrBindingChanged)
			}
		}
		if ports.Revision(len(g.Records)) <= snapshot.Revision {
			return nil
		}
		var epoch ports.Epoch
		authority := map[string]any{"epoch": epoch, "revision": len(g.Records), "expires_at": record.Now() + 10}
		if g.Node != nil {
			grantEpoch := g.AuthorityEpoch
			if grantEpoch == nil {
				grantEpoch = g.Run.OwnerEpoch
			}
			if grantEpoch == nil || *grantEpoch < 1 || g.Version == nil || *g.Version < 1 || g.Node.Instance == "" ||
				g.Run.Task.Node == nil || *g.Run.Task.Node != *g.Node || r.Binding.Owner == "" || g.Run.Owner != r.Binding.Owner {
				return record.Error(ports.ErrInvalidEvidence)
			}
			authority["epoch"], authority["version"], authority["node_id"], authority["instance_id"] = *grantEpoch, *g.Version, g.Node.Node, g.Node.Instance
			authority["host_owner"] = r.Binding.Owner
		}
		doc, e := record.JSON(authority)
		if e != nil {
			return e
		}
		result, e := tx.ExecContext(ctx, `UPDATE events SET detail_json=?,created_at=? WHERE task_id=? AND run_id=? AND kind='native_input_grant'`,
			doc, record.Now(), g.Run.Task.ID, g.Run.RunID)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil || n > 0 {
			return e
		}
		_, e = s.event(ctx, tx, g.Run.Task.ID, &g.Run.RunID, "native_input_grant", authority)
		return e
	})
}

func (s *Local) RevokeLiveInput(ctx context.Context, b ports.RunBinding) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, b.Task.ID)
		if e != nil {
			return e
		}
		if !taskBindingMatches(t.Summary.Task, b.Task) || t.active == nil || *t.active != b.RunID {
			return record.Error(ports.ErrBindingChanged)
		}
		_, e = tx.ExecContext(ctx, "DELETE FROM events WHERE task_id=? AND run_id=? AND kind='native_input_grant'", b.Task.ID, b.RunID)
		return e
	})
}

type liveRow struct {
	ref ports.EventRef
	doc record.Object
}

func (s *Local) pendingLive(ctx context.Context, tx *sql.Tx, id ports.TaskID) ([]liveRow, error) {
	return readRows(ctx, tx, func(row scanner) (liveRow, error) {
		r := liveRow{ref: ports.EventRef{TaskID: id, SourceInstance: s.instance}}
		var doc string
		e := row.Scan(&r.ref.ID, &r.ref.RunID, &doc)
		if e != nil {
			return r, e
		}
		r.doc, e = record.Decode[record.Object](doc)
		return r, e
	}, liveUnresolved, id)
}

func (s *Local) UnresolvedLiveInput(ctx context.Context, id ports.TaskID) (out []ports.LiveInputReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, id)
		if e != nil {
			return e
		}
		rows, e := s.pendingLive(ctx, tx, id)
		if e != nil {
			return e
		}
		materials, e := inputs(ctx, tx, id)
		if e != nil {
			return e
		}
		for _, row := range rows {
			r := ports.LiveInputReceipt{Ref: &row.ref, State: ports.EffectUnknown}
			rev := record.Get[ports.Revision](row.doc, "revision")
			if rev < 1 || int(rev) > len(materials) || row.ref.RunID == nil || materials[rev-1].input.ID != record.Get[string](row.doc, "input_id") {
				return record.Error(ports.ErrStateCorrupt)
			}
			epoch := record.Get[ports.Epoch](record.Get[record.Object](row.doc, "authority"), "epoch")
			r.Offer.Run = ports.RunBinding{Task: t.Summary.Task, RunID: *row.ref.RunID, Attempt: record.Get[ports.Attempt](row.doc, "attempt"), OwnerEpoch: &epoch}
			r.Offer.Native = ports.NativeTurn{ThreadID: record.Get[string](row.doc, "thread_id"), TurnID: record.Get[string](row.doc, "turn_id")}
			r.Offer.Through = rev
			r.Offer.Records = []ports.InputRecord{materials[rev-1].input}
			out = append(out, r)
		}
		return nil
	})
	return
}

func (s *Local) AppendProviderEvent(ctx context.Context, event ports.ProviderEvent) (out ports.EventRef, err error) {
	switch event.Kind {
	case "native_input_offered", "native_input_ack", "native_input_rejected":
	default:
		return out, record.Error(ports.ErrUnsupportedCapability)
	}
	b := event.Run
	doc, e := record.Decode[record.Object](string(event.Detail))
	if e != nil || doc == nil {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	delete(doc, capabilityDetail)
	if e = doc.Set("attempt", b.Attempt); e != nil {
		return out, e
	}
	if b.Task.Generation != nil {
		if e = doc.Set("generation", b.Task.Generation); e != nil {
			return out, e
		}
	}
	if b.Task.ControlEpoch != nil {
		if e = doc.Set("control_epoch", b.Task.ControlEpoch); e != nil {
			return out, e
		}
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, run, e := s.owned(ctx, tx, b, event.Kind != "native_input_offered")
		if e != nil {
			return e
		}
		if !record.Equal(run.Binding.OwnerEpoch, b.OwnerEpoch) {
			return record.Error(ports.ErrBindingChanged)
		}
		if !appServer(t.Spec.Document) {
			return record.Error(ports.ErrUnsupportedCapability)
		}
		if s.codec == nil {
			return record.Error(ports.ErrInvalidJSON)
		}
		pending, e := s.pendingLive(ctx, tx, b.Task.ID)
		if e != nil {
			return e
		}
		if event.Native == nil || event.Native.TurnID == "" || event.Native.ThreadID == "" || b.Attempt < 1 ||
			record.Get[string](doc, "thread_id") != event.Native.ThreadID || record.Get[string](doc, "turn_id") != event.Native.TurnID {
			return record.Error(ports.ErrBindingChanged)
		}
		if event.Kind == "native_input_offered" {
			var kind, turn string
			e = tx.QueryRowContext(ctx, `SELECT kind,detail_json FROM events WHERE task_id=? AND run_id=?
				AND kind IN ('native_turn_started','native_turn_terminal') AND json_extract(detail_json,'$.attempt')=?
				ORDER BY id DESC LIMIT 1`, b.Task.ID, b.RunID, b.Attempt).Scan(&kind, &turn)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if kind != "native_turn_started" {
				return record.Error(ports.ErrBindingChanged)
			}
			witness, e := record.Decode[record.Object](turn)
			if e != nil {
				return e
			}
			digest, e := contract.Digest([]string{event.Native.ThreadID, event.Native.TurnID})
			if e != nil {
				return e
			}
			saved := record.Get[ports.SHA256](witness, "native_binding_sha256")
			if saved != "" {
				if saved != digest || !record.Equal(record.Get[*ports.Generation](witness, "generation"), b.Task.Generation) ||
					!record.Equal(record.Get[*ports.Epoch](witness, "control_epoch"), b.Task.ControlEpoch) {
					return record.Error(ports.ErrBindingChanged)
				}
			} else if record.Get[string](witness, "thread_id") != event.Native.ThreadID ||
				record.Get[string](witness, "turn_id") != event.Native.TurnID || b.Task.Generation != nil || b.Task.ControlEpoch != nil {
				return record.Error(ports.ErrBindingChanged)
			}
			if len(pending) > 0 {
				return record.Error(ports.ErrInputDeliveryUnknown)
			}
			input := record.Get[string](doc, "input_id")
			rev := record.Get[ports.Revision](doc, "revision")
			rows, e := inputs(ctx, tx, b.Task.ID)
			if e != nil {
				return e
			}
			base, e := s.snapshot(ctx, tx, b, rows, false)
			if e != nil {
				return e
			}
			var duplicate bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND kind='native_input_offered'
				AND json_extract(detail_json,'$.input_id')=?)`, b.Task.ID, input).Scan(&duplicate); e != nil {
				return e
			}
			for _, row := range rows {
				if row.input.Withdraws == input || row.input.Supersedes == input {
					return record.Error(ports.ErrStaleRequest)
				}
			}
			if duplicate || rev <= base.Revision || int(rev) > len(rows) || rows[rev-1].input.ID != input || rows[rev-1].input.Withdraws != "" {
				return record.Error(ports.ErrBindingChanged)
			}
			var grant string
			e = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='native_input_grant' ORDER BY id DESC LIMIT 1`,
				b.Task.ID, b.RunID).Scan(&grant)
			if errors.Is(e, sql.ErrNoRows) {
				return record.Error(ports.ErrStaleRequest)
			}
			if e != nil {
				return e
			}
			g, e := record.Decode[record.Object](grant)
			if e != nil {
				return e
			}
			a, e := s.codec.CanonicalJSON(doc["authority"])
			if e != nil {
				return e
			}
			expected, e := s.codec.CanonicalJSON(record.Document(grant))
			if e != nil {
				return e
			}
			if string(a) != string(expected) || rev > record.Get[ports.Revision](g, "revision") || record.Now() >= record.Get[float64](g, "expires_at") {
				return record.Error(ports.ErrStaleRequest)
			}
		} else {
			encoded, e := record.JSON(doc)
			if e != nil {
				return e
			}
			want, e := s.codec.CanonicalJSON(record.Document(encoded))
			if e != nil {
				return e
			}
			matched := false
			for _, row := range pending {
				if row.ref.RunID == nil || *row.ref.RunID != b.RunID {
					continue
				}
				existing, e := record.JSON(row.doc)
				if e != nil {
					return e
				}
				past, e := s.codec.CanonicalJSON(record.Document(existing))
				if e != nil {
					return e
				}
				if event.Input != nil && (event.Input.Ref == nil || event.Input.Ref.ID != row.ref.ID ||
					event.Input.Ref.SourceInstance != s.instance) {
					continue
				}
				if string(past) == string(want) {
					matched = true
					break
				}
			}
			if !matched {
				return record.Error(ports.ErrStaleRequest)
			}
		}
		if event.Kind == "native_input_rejected" && event.Input != nil {
			switch event.Input.Rejection {
			case "live_unsupported", "turn_not_steerable":
				if e = doc.Set("rejection", event.Input.Rejection); e != nil {
					return e
				}
			}
		}
		if event.Kind == "native_input_ack" {
			authority := record.Get[record.Object](doc, "authority")
			if b.Task.Node != nil && b.OwnerEpoch != nil &&
				record.Get[ports.NodeID](authority, "node_id") == b.Task.Node.Node &&
				record.Get[ports.InstanceID](authority, "instance_id") == b.Task.Node.Instance &&
				record.Equal(record.Get[*ports.Epoch](authority, "epoch"), b.OwnerEpoch) {
				if binding := capabilityBinding(b, t.Spec.Digest, s.instance); binding != nil {
					if e = doc.Set(capabilityDetail, binding); e != nil {
						return e
					}
				}
			}
		}
		out, e = s.event(ctx, tx, b.Task.ID, &b.RunID, event.Kind, doc)
		return e
	})
	return
}

func (s *Local) SaveUsage(ctx context.Context, b ports.RunBinding, samples []ports.UsageSample) error {
	if len(samples) == 0 {
		return nil
	}
	if s.codec == nil {
		return record.Error(ports.ErrInvalidJSON)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, _, e := s.owned(ctx, tx, b, true); e != nil {
			return e
		}
		for _, sample := range samples {
			if sample.Run.RunID != b.RunID || sample.Run.Task.ID != b.Task.ID || sample.Run.Attempt != b.Attempt {
				return record.Error(ports.ErrBindingChanged)
			}
			fields, e := record.Decode[record.Object](string(sample.Detail))
			if e != nil || fields == nil {
				return record.Error(ports.ErrInvalidEvidence)
			}
			scope := record.Get[string](fields, "scope")
			event := fields["event"]
			mode := record.Get[string](fields, "mode")
			thread := record.Get[*ports.SHA256](fields, "thread_sha256")
			if scope == "" || len(event) == 0 || (mode != "cumulative" && mode != "delta") {
				return record.Error(ports.ErrInvalidEvidence)
			}
			for k, v := range map[string]any{"source": sample.Source, "attempt": b.Attempt, "provider": sample.Provider, "input_tokens": sample.Input,
				"cache_read_tokens": sample.CachedInput, "output_tokens": sample.Output, "reasoning_tokens": sample.Reasoning, "total_tokens": sample.Total} {
				if e = fields.Set(k, v); e != nil {
					return e
				}
			}
			identity, e := record.JSON([]any{b.RunID, b.Attempt, sample.Provider, sample.Source, thread, scope, event})
			if e != nil {
				return e
			}
			raw, e := s.codec.CanonicalJSON(record.Document(identity))
			if e != nil {
				return e
			}
			digest := record.Digest(raw)
			var exists bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='worker_usage'
				AND json_extract(detail_json,'$.sample_id')=?)`, b.Task.ID, b.RunID, digest).Scan(&exists); e != nil {
				return e
			}
			if exists {
				continue
			}
			if mode == "cumulative" {
				var prior string
				e = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='worker_usage'
					AND json_extract(detail_json,'$.mode')='cumulative' AND json_extract(detail_json,'$.attempt')=?
					AND json_extract(detail_json,'$.provider')=? AND json_extract(detail_json,'$.source')=?
					AND json_extract(detail_json,'$.scope')=? AND json_extract(detail_json,'$.thread_sha256') IS ?
					ORDER BY id DESC LIMIT 1`, b.Task.ID, b.RunID, b.Attempt, sample.Provider, sample.Source, scope, thread).Scan(&prior)
				if e != nil && !errors.Is(e, sql.ErrNoRows) {
					return e
				}
				if e == nil {
					old, e := record.Decode[record.Object](prior)
					if e != nil {
						return e
					}
					if usageRegresses(old, fields) {
						continue
					}
				}
			}
			if e = fields.Set("sample_id", digest); e != nil {
				return e
			}
			if _, e = s.event(ctx, tx, b.Task.ID, &b.RunID, "worker_usage", fields); e != nil {
				return e
			}
		}
		return nil
	})
}

func usageRegresses(old, current record.Object) bool {
	for _, key := range []string{"input_tokens", "cache_read_tokens", "cache_write_tokens", "output_tokens"} {
		before, after := record.Get[*int64](old, key), record.Get[*int64](current, key)
		if before != nil && after != nil && *after < *before {
			return true
		}
	}
	before, after := record.Get[*float64](old, "native_cost"), record.Get[*float64](current, "native_cost")
	return before != nil && after != nil && *after < *before
}
