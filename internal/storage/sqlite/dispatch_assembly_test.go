package sqlite

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestDispatchAssemblyReadsPerAttemptAndLegacyRows(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	run := ports.RunID("run-00000000000000000000000000000001")
	otherRun := ports.RunID("run-00000000000000000000000000000002")
	inputSHA := record.Digest([]byte("fixture input"))
	promptSHA := record.Digest([]byte("fixture prompt"))
	ref := ports.EventRef{TaskID: fixtureTask, RunID: &run, SourceInstance: s.instance, ID: 1}
	var current ports.EventID
	if err := s.write(ctx, func(tx *sql.Tx) error {
		newRow, err := s.event(ctx, tx, fixtureTask, &run, "worker_dispatch_open", map[string]any{
			"attempt": 1, "revision": 0, "prompt_sha256": promptSHA, "input_sha256": inputSHA,
			"assembly": ports.ContextAssembly{Version: 1, Items: []ports.ContextItem{{
				Kind: "input_snapshot", Required: true, Included: true, Digest: &inputSHA, Ref: &ref, Bytes: new(210),
			}}},
		})
		if err != nil {
			return err
		}
		current = newRow.ID
		fixtures := []struct {
			run  *ports.RunID
			kind string
			raw  string
		}{
			{&run, "worker_dispatch_open", `{"attempt":2,"assembly":{"Version":1,"Items":[{"Kind":"worker_contract","Included":true}]}}`},
			{&run, "worker_dispatch_open", `{"attempt":3}`},
			{&run, "worker_started", `{"attempt":4}`},
			{&run, "worker_dispatch_open", `{"attempt":"5"}`},
			{&otherRun, "worker_dispatch_open", `{"attempt":1}`},
		}
		for _, row := range fixtures {
			if _, err := s.event(ctx, tx, fixtureTask, row.run, row.kind, json.RawMessage(row.raw)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DispatchAssembly(ctx, fixtureTask, run, nil)
	if err != nil || len(rows) != 3 {
		t.Fatalf("dispatch events: %+v (%v)", rows, err)
	}
	first := rows[0]
	if first.EventID != current || first.RunID != run || first.Attempt != 1 || first.CreatedAt.IsZero() || first.PromptLimitBytes != 131072 ||
		first.InputRevision == nil || *first.InputRevision != 0 || !record.Equal(first.InputSHA256, &inputSHA) || !record.Equal(first.PromptSHA256, &promptSHA) ||
		first.Assembly == nil || len(first.Assembly.Items) != 1 || !record.Equal(first.Assembly.Items[0].Bytes, new(210)) ||
		!sameCheckEvent(first.Assembly.Items[0].Ref, &ref) {
		t.Fatalf("new dispatch: %+v", first)
	}
	if rows[1].Attempt != 2 || rows[1].Assembly == nil || rows[1].Assembly.Items[0].Bytes != nil ||
		rows[2].Attempt != 3 || rows[2].Assembly != nil || rows[2].InputRevision != nil {
		t.Fatalf("legacy dispatch: %+v", rows[1:])
	}
	rows, err = s.DispatchAssembly(ctx, fixtureTask, run, new(ports.Attempt(2)))
	if err != nil || len(rows) != 1 || rows[0].Attempt != 2 {
		t.Fatalf("attempt filter: %+v (%v)", rows, err)
	}
	rows, err = s.DispatchAssembly(ctx, "task-00000000000000000000000000000002", run, nil)
	if err != nil || len(rows) != 0 {
		t.Fatalf("cross-task dispatch: %+v (%v)", rows, err)
	}
}
