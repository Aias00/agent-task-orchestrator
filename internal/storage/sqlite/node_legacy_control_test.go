package sqlite

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestHistoricalAnsweredQuestionSettlesOnlyExactReservedCommand(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	run := ports.RunID("run-00000000000000000000000000000001")
	request := ports.RequestID("request-00000000000000000000000000000001")
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO questions(id,task_id,kind,question,reason,answer,state,created_at,answered_at)
			VALUES(?,?,'clarification','question','fixture','recorded answer','answered',1,2)`, request, fixtureTask); err != nil {
			return err
		}
		_, err := s.event(ctx, tx, fixtureTask, &run, "question_opened", map[string]any{"request_id": request})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	build := func(answer string) ports.JournalEntry {
		raw, _ := json.Marshal(map[string]any{"question_id": request, "answer": answer})
		return ports.JournalEntry{Command: ports.CommandRecord{Kind: ports.CommandAnswer, Payload: raw}, PreviousRunID: &run}
	}
	got, err := s.LegacyNodeControlReceipt(ctx, task.Summary.Task, build("recorded answer"))
	if err != nil || got == nil || got.RunID == nil || *got.RunID != run || got.State != ports.EffectApplied ||
		strings.Contains(string(got.Detail), "recorded answer") {
		t.Fatalf("historical receipt %+v %v", got, err)
	}
	wrong := build("other")
	if got, err = s.LegacyNodeControlReceipt(ctx, task.Summary.Task, wrong); got != nil || err != nil {
		t.Fatalf("different answer %+v %v", got, err)
	}
	wrong = build("recorded answer")
	wrong.PreviousRunID = nil
	if got, err = s.LegacyNodeControlReceipt(ctx, task.Summary.Task, wrong); got != nil || err != nil {
		t.Fatalf("unbound run %+v %v", got, err)
	}
}
