package sqlite

import (
	"database/sql"
	"fmt"
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestRunListBatchesEvidenceAcrossHistoricalRuns(t *testing.T) {
	s, ctx, row := fixtureLocal(t)
	const historical = 256
	const prepared ports.RunID = "fixture-go-prepared"
	const launched ports.RunID = "fixture-go-launched"
	const otherTask ports.TaskID = "task-00000000000000000000000000000002"
	row.Summary.Task.ID = otherTask
	if _, err := s.CreateTask(ctx, ports.TaskCreation{Task: row}); err != nil {
		t.Fatal(err)
	}
	prep := ports.RunPreparationMode{VerificationOnly: true}
	intent := storedLaunch{Token: "fixture-token", Spec: "fixture-spec", Owner: "fixture-launcher"}
	receipt := ports.LaunchReceipt{State: ports.EffectUnknown}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE history(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM history WHERE i<?)
			INSERT INTO runs(id,task_id,kind,phase,created_at) SELECT printf('fixture-legacy-%03d',i),?,'resume','settled',-i FROM history`,
			historical, fixtureTask)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
			SELECT task_id,id,'worker_finished','{}',created_at FROM runs WHERE task_id=?`, fixtureTask)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,created_at)
			VALUES(?,?,'initial','settled',-1000),(?,?,'resume','launching',-2000)`, launched, fixtureTask, prepared, fixtureTask)
		if err != nil {
			return err
		}
		for _, e := range []struct {
			task ports.TaskID
			run  ports.RunID
			kind string
			data any
		}{
			{fixtureTask, launched, "run_prepared", []string{}},
			{fixtureTask, launched, "run_prepared", prep},
			{fixtureTask, launched, "run_launch_reserved", []string{}},
			{fixtureTask, launched, "run_launch_reserved", intent},
			{fixtureTask, launched, "run_launch_settled", []string{}},
			{fixtureTask, launched, "run_launch_settled", receipt},
			{fixtureTask, launched, "runtime_run_owner", nil},
			{fixtureTask, prepared, "run_prepared", prep},
			{fixtureTask, prepared, "run_launch_settled", []string{}},
			{otherTask, launched, "run_prepared", []string{}},
			{fixtureTask, "fixture-removed-run", "run_prepared", []string{}},
		} {
			if _, err := s.event(ctx, tx, e.task, &e.run, e.kind, e.data); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runs, err := s.Runs(ctx, fixtureTask)
	if err != nil || len(runs) != historical+2 {
		t.Fatalf("run count = %d, err = %v", len(runs), err)
	}
	for i, id := range []ports.RunID{prepared, launched} {
		r := runs[i]
		single, err := s.Run(ctx, id)
		if err != nil || r.Binding.RunID != id || !reflect.DeepEqual(r, single) || !record.Equal(r.Preparation, &prep) {
			t.Fatalf("run %s: list = %+v, single = %+v, err = %v", id, r, single, err)
		}
	}
	if r := runs[1].Launch; runs[0].Launch != nil || r == nil || !r.Claimed || r.Intent.Token != intent.Token ||
		r.Intent.Run.Owner != intent.Owner || r.Receipt.State != receipt.State {
		t.Fatalf("unexpected launch evidence: prepared = %+v, launched = %+v", runs[0].Launch, r)
	}
	for i, r := range runs[2:] {
		id := ports.RunID(fmt.Sprintf("fixture-legacy-%03d", historical-i))
		if r.Binding.RunID != id || r.Preparation != nil || r.Launch != nil {
			t.Fatalf("historical run %s = %+v", id, r)
		}
	}
}
