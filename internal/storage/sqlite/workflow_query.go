package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

// LegacyMemberInput reads the v1 material projection for the exact active run.
// It leaves text, private paths, native thread IDs and turn IDs in the ledger.
func (s *Local) LegacyMemberInput(ctx context.Context, id ports.TaskID, run ports.RunID) (out map[string]any, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.Origin.Kind != "child_task" || t.active == nil || *t.active != run {
			return record.Error(ports.ErrBindingChanged)
		}
		var latest ports.Revision
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE task_id=? AND kind='task_input_stored'`, id).Scan(&latest); err != nil {
			return err
		}
		var covered *ports.Revision
		if t.Product != nil {
			covered = t.Product.InputRevision
		}
		selected := ports.Revision(0)
		if covered != nil {
			selected = *covered
		}
		native := appServer(t.Spec.Document)
		delivery := "next_run"
		if native {
			delivery = "codex_app_server"
		}
		out = map[string]any{"stored_revision": latest, "run_id": run, "snapshot": nil, "offered": nil,
			"runtime_acknowledged": nil, "consumed": nil, "covered_revision": covered,
			"capability": map[string]any{"delivery": delivery, "live_steer": native, "runtime_acknowledgment": native}}
		for _, item := range []struct{ kind, key string }{{"task_input_snapshot", "snapshot"}, {"task_input_offer", "offered"}} {
			var raw string
			var at float64
			err := tx.QueryRowContext(ctx, `SELECT detail_json,created_at FROM events WHERE task_id=? AND run_id=? AND kind=? ORDER BY id DESC LIMIT 1`,
				id, run, item.kind).Scan(&raw, &at)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			doc, err := record.Decode[record.Object](raw)
			if err != nil {
				return err
			}
			rev := record.Get[*ports.Revision](doc, "revision")
			sha := record.Get[ports.SHA256](doc, "sha256")
			if rev == nil || *rev < 0 || *rev > latest || !contract.ValidSHA(sha) {
				return record.Error(ports.ErrStateCorrupt)
			}
			value := map[string]any{"revision": *rev, "sha256": sha, "at": at}
			if item.key == "snapshot" {
				selected = *rev
				ids := []string{}
				for _, input := range record.Get[[]string](doc, "input_ids") {
					if contract.ValidID(input, "input") {
						ids = append(ids, input)
					}
				}
				value["input_ids"] = ids
			} else {
				role := record.Get[string](doc, "recipient")
				if role == "worker" || role == "reviewer" {
					value["recipient"] = role
				}
				member := record.Get[*string](doc, "member_id")
				if member != nil && !contract.ValidToken(*member) {
					member = nil
				}
				value["member_id"], value["state"] = member, "prepared_for_adapter"
				value["attempt"] = record.Get[*ports.Attempt](doc, "attempt")
				value["format_retry"] = record.Get[*int](doc, "format_retry")
				if sha := record.Get[ports.SHA256](doc, "prompt_sha256"); contract.ValidSHA(sha) {
					value["prompt_sha256"] = sha
				}
			}
			out[item.key] = value
		}
		out["pending_count"] = max(0, latest-selected)
		if native {
			return s.legacyMemberLiveInput(ctx, tx, id, run, latest, selected, out)
		}
		return nil
	})
	return
}

func (s *Local) legacyMemberLiveInput(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID, latest, selected ports.Revision, out map[string]any) error {
	states := map[string]string{"native_input_offered": "offered", "native_input_ack": "runtime_acknowledged",
		"native_input_rejected": "queued_next_run", "native_input_reconciled": "operator_reconciled"}
	items, err := readRows(ctx, tx, func(row scanner) (map[string]any, error) {
		var kind, raw string
		if err := row.Scan(&kind, &raw); err != nil {
			return nil, err
		}
		doc, err := record.Decode[record.Object](raw)
		if err != nil {
			return nil, err
		}
		id := record.Get[string](doc, "input_id")
		rev := record.Get[ports.Revision](doc, "revision")
		if !contract.ValidID(id, "input") || rev < 1 || rev > latest {
			return nil, record.Error(ports.ErrStateCorrupt)
		}
		authority := record.Get[record.Object](doc, "authority")
		return map[string]any{"input_id": id, "revision": rev, "state": states[kind],
			"attempt": record.Get[*ports.Attempt](doc, "attempt"), "epoch": record.Get[*ports.Epoch](authority, "epoch")}, nil
	}, `SELECT kind,detail_json FROM events WHERE task_id=? AND run_id=?
		AND kind IN ('native_input_offered','native_input_ack','native_input_rejected','native_input_reconciled') ORDER BY id`, id, run)
	if err != nil {
		return err
	}
	ordered := make([]map[string]any, 0, len(items))
	index := map[string]int{}
	for _, item := range items {
		key := item["input_id"].(string)
		if i, ok := index[key]; ok {
			ordered[i] = item
		} else {
			index[key] = len(ordered)
			ordered = append(ordered, item)
		}
	}
	var ack ports.Revision
	queued := max(0, latest-selected-ports.Revision(len(ordered)))
	for _, item := range ordered {
		switch item["state"] {
		case "runtime_acknowledged":
			ack = max(ack, item["revision"].(ports.Revision))
		case "queued_next_run":
			queued++
		}
	}
	if ack > 0 {
		out["runtime_acknowledged"] = ack
	}
	pending, err := s.pendingLive(ctx, tx, id)
	if err != nil {
		return err
	}
	out["delivery"], out["queued_count"], out["acknowledgement_unknown"] = ordered, queued, len(pending) != 0
	return nil
}
