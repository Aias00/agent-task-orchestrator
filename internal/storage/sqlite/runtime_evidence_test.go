package sqlite

import (
	"database/sql"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestRuntimeUsagePreservesLargeIntegerCounters(t *testing.T) {
	store, ctx, _ := fixtureLocal(t)
	const high int64 = 9007199254740993
	sample := func(tokens int64) record.Object {
		fields := record.Object{}
		for key, value := range map[string]any{"mode": "cumulative", "attempt": 1, "input_tokens": tokens} {
			if err := fields.Set(key, value); err != nil {
				t.Fatal(err)
			}
		}
		return fields
	}
	before, after := sample(high), sample(high-1)
	if !usageRegresses(before, after) || usageRegresses(after, before) {
		t.Fatal("cumulative counters must compare as integers")
	}
	if err := store.write(ctx, func(tx *sql.Tx) error {
		if _, err := store.event(ctx, tx, fixtureTask, nil, "worker_dispatch_open", record.Object{}); err != nil {
			return err
		}
		_, err := store.event(ctx, tx, fixtureTask, nil, "worker_usage", before)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := store.RuntimeEvidence(ctx, fixtureTask, ports.EvidenceRuntime, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := record.Decode[record.Object](string(raw))
	if err != nil {
		t.Fatal(err)
	}
	usage := record.Get[record.Object](doc, "usage")
	if actual := record.Get[int64](usage, "input_tokens"); actual != high {
		t.Fatalf("input tokens = %d, want %d", actual, high)
	}
}

func TestRuntimeUsageKeepsCurrencyAndCoverageWithEffectiveSamples(t *testing.T) {
	store, ctx, _ := fixtureLocal(t)
	run := ports.RunID("run-00000000000000000000000000000001")
	appendUsage := func(attempt int, currency string) {
		t.Helper()
		if err := store.write(ctx, func(tx *sql.Tx) error {
			if _, err := store.event(ctx, tx, fixtureTask, &run, "worker_dispatch_open", map[string]int{"attempt": attempt}); err != nil {
				return err
			}
			_, err := store.event(ctx, tx, fixtureTask, &run, "worker_usage", map[string]any{
				"mode": "cumulative", "attempt": attempt, "input_tokens": 0,
				"native_cost": 0, "currency": currency, "estimated_cost": 0.25, "estimated_currency": "GBP",
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (record.Object, record.Object) {
		t.Helper()
		raw, err := store.RuntimeEvidence(ctx, fixtureTask, ports.EvidenceUsage, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		page, err := record.Decode[record.Object](string(raw))
		if err != nil {
			t.Fatal(err)
		}
		return page, record.Get[record.Object](page, "usage")
	}
	appendUsage(1, "EUR")
	_, single := read()
	if amount := record.Get[*float64](single, "native_cost"); amount == nil || *amount != 0 ||
		record.Get[string](single, "currency") != "EUR" || record.Get[string](single, "estimated_currency") != "GBP" {
		t.Fatalf("single-currency zero cost or estimated currency lost: %s", single)
	}
	appendUsage(2, "USD")
	page, mixed := read()
	if record.Get[*float64](mixed, "native_cost") != nil || record.Get[*string](mixed, "currency") != nil ||
		record.Get[float64](mixed, "estimated_cost") != 0.5 || record.Get[int](mixed, "observed_attempts") != 2 ||
		record.Get[*int64](page, "next_cursor") == nil {
		t.Fatalf("mixed currencies or task-wide totals on a sample page incorrect: %s", mixed)
	}
}

func TestAuthenticationEvidenceRequiresLatestWitnessForRequestedRun(t *testing.T) {
	store, ctx, _ := fixtureLocal(t)
	run := ports.RunID("run-00000000000000000000000000000001")
	other := ports.RunID("run-00000000000000000000000000000002")
	appendEvent := func(run ports.RunID, kind string, fields map[string]string) {
		t.Helper()
		if err := store.write(ctx, func(tx *sql.Tx) error {
			_, err := store.event(ctx, tx, fixtureTask, &run, kind, fields)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent(run, "review_failed", map[string]string{"code": "AUTH_BLOCKED", "auth_witness": "stderr", "detail": "private"})
	appendEvent(other, "worker_finished", map[string]string{"code": "AUTH_BLOCKED", "auth_witness": "terminal_error"})
	evidence, err := store.AuthenticationEvidence(ctx, fixtureTask, run)
	if err != nil || evidence["witness"] != "stderr" || evidence["source"] != "review_failed" || len(evidence) != 4 {
		t.Fatalf("historical authentication evidence: %v %v", evidence, err)
	}
	appendEvent(run, "worker_finished", map[string]string{"code": "AUTH_BLOCKED", "auth_witness": "untrusted"})
	if evidence, err = store.AuthenticationEvidence(ctx, fixtureTask, run); err != nil || evidence != nil {
		t.Fatalf("stale or unrecognized witness leaked: %v %v", evidence, err)
	}
}
