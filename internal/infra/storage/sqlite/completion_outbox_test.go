package sqlite

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestExpireCompletionsRollsBackOnSummaryFailure(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	target := *task.Origin.SessionID
	repo := task.Summary.Task.Repository
	n := ports.Notification{TaskID: task.Summary.Task.ID, Kind: ports.NoticeCompletion,
		DedupeKey: "fixture-completion", Target: &target}
	must(t, s.Enqueue(ctx, n))
	s.execFixture(t, ctx, `CREATE TRIGGER fail_summary BEFORE INSERT ON notifications WHEN NEW.kind='completion_summary'
		BEGIN SELECT RAISE(ABORT, 'fixture summary fault'); END`)
	cutoff := time.Now().Add(time.Hour)
	if batch, err := s.ExpireCompletions(ctx, repo, target, cutoff, "", nil, true, 0); err == nil || len(batch.Expired) != 0 {
		t.Fatalf("expiry with injected failure = %+v, %v", batch, err)
	}
	pending, err := s.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].DedupeKey != n.DedupeKey {
		t.Fatalf("failed transaction changed original: %+v, %v", pending, err)
	}
	s.execFixture(t, ctx, "DROP TRIGGER fail_summary")
	claim, err := s.Claim(ctx, pending[0])
	if err != nil || claim == nil {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if batch, err := s.ExpireCompletions(ctx, repo, target, cutoff, "", nil, true, 0); err != nil ||
		len(batch.Expired) != 1 || batch.Expired[0] != pending[0].ID {
		t.Fatalf("retry expiry of a pre-intent claim = %+v, %v", batch, err)
	}
	if attempt, err := s.Begin(ctx, *claim, nil); err != nil || attempt != nil {
		t.Fatalf("expired claim began sending: %+v, %v", attempt, err)
	}
	if batch, err := s.ExpireCompletions(ctx, repo, target, cutoff, "", nil, true, 0); err != nil || len(batch.Expired) != 0 {
		t.Fatalf("repeated expiry = %+v, %v", batch, err)
	}
	pending, err = s.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].Kind != ports.NoticeCompletionSummary {
		t.Fatalf("retry did not produce exactly one summary: %+v, %v", pending, err)
	}
}

func TestExpireCompletionsResumesPastPreservedBatch(t *testing.T) {
	s, ctx, manual := fixtureLocal(t)
	ordinary := manual
	ordinary.Summary.Task.ID = "task-00000000000000000000000000000002"
	if _, err := s.CreateTask(ctx, ports.TaskCreation{Task: ordinary}); err != nil {
		t.Fatal(err)
	}
	must(t, s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET status='awaiting_acceptance' WHERE id=?", manual.Summary.Task.ID); err != nil {
			return err
		}
		for i := range completionBatchSize + 1 {
			id := manual.Summary.Task.ID
			if i == completionBatchSize {
				id = ordinary.Summary.Task.ID
			}
			if err := insertNotice(ctx, tx, ports.Notification{TaskID: id, Kind: ports.NoticeCompletion,
				DedupeKey: fmt.Sprintf("fixture-completion:%d", i), Target: manual.Origin.SessionID}); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, "UPDATE notifications SET created_at=1")
		return err
	}))
	repo, target := manual.Summary.Task.Repository, *manual.Origin.SessionID
	cutoff := time.Now()
	first, err := s.ExpireCompletions(ctx, repo, target, cutoff, "", nil, true, 0)
	if err != nil || len(first.Preserved) != completionBatchSize || len(first.Expired) != 0 || first.Next == "" {
		t.Fatalf("first batch = %+v, %v", first, err)
	}
	second, err := s.ExpireCompletions(ctx, repo, target, cutoff, first.Next, nil, true, 0)
	if err != nil || len(second.Preserved) != 0 || len(second.Expired) != 1 || second.Next != "" {
		t.Fatalf("resumed batch = %+v, %v", second, err)
	}
}
