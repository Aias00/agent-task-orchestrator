package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestBoardObservationBatchCarriesCurrentQuestionReference(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	run := ports.RunID("run-00000000000000000000000000000001")
	old := ports.RunID("run-00000000000000000000000000000002")
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','running',?)",
			run, fixtureTask, record.Now()); err != nil {
			return err
		}
		for i := range ports.BoardQuestionLimit + 1 {
			id := fmt.Sprintf("request-%032x", i)
			if _, err := tx.ExecContext(ctx, `INSERT INTO questions(id,task_id,kind,question,reason,state,created_at)
				VALUES(?,?,'question','old question','fixture','open',1)`, id, fixtureTask); err != nil {
				return err
			}
			if _, err := s.event(ctx, tx, fixtureTask, &old, "question_opened", map[string]string{"request_id": id}); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET origin_kind='cluster',active_run_id=?,
			stage_json='{"stage_id":"host_finalization"}' WHERE id=?`, run, fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	q, err := s.OpenQuestion(ctx, ports.Question{ID: "request-ffffffffffffffffffffffffffffffff", TaskID: fixtureTask,
		Kind: "question", Text: "SYNTHETIC_PRIVATE_QUESTION", Reason: "fixture"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	samples, err := s.BoardObservations(ctx, "")
	if err != nil || len(samples) != 1 || len(samples[0].Questions) != 1 ||
		samples[0].Cursor == 0 || !record.Equal(samples[0].RunID, &run) || samples[0].Stage != "host_finalization" ||
		samples[0].QuestionsPartial ||
		samples[0].Questions[0].OpenedAt == nil || samples[0].Questions[0].Occurrence == nil ||
		samples[0].Questions[0].Occurrence.ID != q.Occurrence.ID {
		t.Fatalf("unexpected board references: %+v, %v", samples, err)
	}
	wire, err := json.Marshal(samples)
	if err != nil || strings.Contains(string(wire), q.Text) {
		t.Fatalf("unexpected board observation content: %s, %v", wire, err)
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE questions SET state='answered' WHERE id=?", q.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after, err := s.BoardObservations(context.Background(), "")
	if err != nil || len(after) != 1 || len(after[0].Questions) != 0 {
		t.Fatalf("answered question survived next sample: %+v, %v", after, err)
	}
}
