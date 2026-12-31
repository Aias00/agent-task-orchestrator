package sqlite

import (
	"database/sql"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
)

func TestSuccessorBudgetLedger(t *testing.T) {
	first, ctx, _ := fixtureLocal(t)
	second, err := OpenLocal(ctx, first.path, fixtureCodec{}, first.instance, false)
	must(t, err)
	t.Cleanup(func() { second.Close() })
	successor.Exercise(t, ctx, first.SuccessorBudgets(), second.SuccessorBudgets(),
		ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: first.instance})
	successor.ExerciseTransfer(t, ctx, first.SuccessorBudgets(), second.SuccessorBudgets(),
		ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: first.instance})
	successor.ExerciseReplay(t, ctx, first.SuccessorBudgets(), second.SuccessorBudgets(),
		ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: first.instance})
}

func TestSuccessorMemberBudget(t *testing.T) {
	first, ctx, _ := fixtureLocal(t)
	must(t, InitializeParents(ctx, first.path))
	a, err := OpenParents(ctx, first.path, fixtureCodec{}, false)
	must(t, err)
	t.Cleanup(func() { a.Close() })
	b, err := OpenParents(ctx, first.path, fixtureCodec{}, false)
	must(t, err)
	t.Cleanup(func() { b.Close() })
	successor.ExerciseMembers(t, ctx, a.SuccessorBudgets(), b.SuccessorBudgets(),
		ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: first.instance})
	if err := MigrateParents(ctx, first.path, true); !record.Is(err, ports.ErrRuntimeHandoverIncompatible) {
		t.Fatalf("expected the durable usage fence, got %v", err)
	}
}

// A schema change creates empty authority tables. Opening or migrating the
// warehouse cannot infer usage or allocate groups to legacy rows.
func TestSuccessorStandaloneUpgradeDoesNotBackfill(t *testing.T) {
	x, ctx, row := fixtureLocal(t)
	path, instance := x.path, x.instance
	must(t, x.Close())
	must(t, initialize(ctx, path, false, func(tx *sql.Tx, v int) error {
		if v != ports.LocalSchemaVersion {
			t.Fatalf("unexpected current version %d", v)
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE budget_delivery; DROP TABLE budget_issue;`); err != nil {
			return err
		}
		return setVersion(ctx, tx, 8)
	}))
	if _, err := MigrateLocal(ctx, path); err == nil {
		t.Fatal("upgrade without drain")
	}
	must(t, DrainLegacyLocal(ctx, path, "fixture-controller"))
	for range 2 {
		current, err := MigrateLocal(ctx, path)
		must(t, err)
		if current != ports.LocalSchemaVersion {
			t.Fatal(current)
		}
	}
	reopened, err := OpenLocal(ctx, path, fixtureCodec{}, instance, false)
	must(t, err)
	t.Cleanup(func() { reopened.Close() })
	after, err := reopened.Task(ctx, row.Summary.Task.ID)
	must(t, err)
	if after.Spec.Digest != row.Spec.Digest || after.Revision != row.Revision {
		t.Fatal("old contract or revision changed")
	}
	var count int
	must(t, reopened.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM budget_group)+(SELECT count(*) FROM budget_delivery)+(SELECT count(*) FROM budget_issue)`).Scan(&count)
	}))
	if count != 0 {
		t.Fatalf("upgrade seeded %d rows", count)
	}
}

func TestSuccessorRejectsIssueRollback(t *testing.T) {
	for _, damage := range []string{"DELETE FROM budget_issue", "UPDATE budget_issue SET detail=json_set(detail,'$.auto_reworks',0)", "UPDATE budget_dimension SET consumed=0 WHERE dimension='fingerprint'"} {
		t.Run(damage, func(t *testing.T) {
			store, ctx, _ := fixtureLocal(t)
			site := ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: store.instance}
			successor.Exercise(t, ctx, store.SuccessorBudgets(), store.SuccessorBudgets(), site)
			key := successor.Source("check-again", site).Location
			fingerprint := ports.VerificationIssueKey{Criterion: "F", Fingerprint: successor.Digest("same-fingerprint")}
			ledger := store.SuccessorBudgets()
			row, err := ledger.BudgetIssueUsage(ctx, key, fingerprint)
			must(t, err)
			if row.AutoReworks != 1 {
				t.Fatal(row)
			}
			before, err := ledger.ReadBudget(ctx, key)
			must(t, err)
			var request, decision string
			must(t, store.write(ctx, func(tx *sql.Tx) error {
				if err := tx.QueryRowContext(ctx, `SELECT evidence,decision FROM budget_receipt
					WHERE group_id=? AND json_extract(decision,'$.RepairPermit')<>'' ORDER BY version LIMIT 1`, before.Group).Scan(&request, &decision); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "SAVEPOINT intact"); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, damage); err != nil {
					return err
				}
				if _, err := store.localBudget(ctx, tx).IssueHistory(key, fingerprint); !record.Is(err, ports.ErrStateCorrupt) {
					t.Fatalf("contradictory usage: %v", err)
				}
				_, err := tx.ExecContext(ctx, "ROLLBACK TO intact")
				return err
			}))
			original, err := record.Decode[ports.BudgetEvent](request)
			must(t, err)
			saved, err := record.Decode[ports.BudgetDecision](decision)
			must(t, err)
			replay, err := ledger.ApplyBudgetEvent(ctx, original)
			must(t, err)
			usage, err := ledger.BudgetIssueUsage(ctx, key, fingerprint)
			must(t, err)
			after, err := ledger.ReadBudget(ctx, key)
			must(t, err)
			if saved.RepairPermit == "" || replay.RepairPermit != saved.RepairPermit || replay.Version != saved.Version ||
				after.Cursor != before.Cursor || usage.AutoReworks != row.AutoReworks {
				t.Fatalf("restored receipt charged twice: %+v, usage %+v", replay, usage)
			}
		})
	}
}
