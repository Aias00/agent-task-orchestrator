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
