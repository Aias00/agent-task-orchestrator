package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestLifecycleDataProjectionAndPaging(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	err := s.write(ctx, func(tx *sql.Tx) error {
		for _, data := range []struct{ kind, detail string }{
			{"worker_started", `{"attempt":1,"prompt":"private-prompt"}`},
			{"native_turn_started", `{"attempt":1,"thread_id":"private-native"}`},
			{"arbitrary_provider_payload", `{"state":"private-secret","token":"private-token"}`},
			{"notification_sent", `{"state":"sent","queue_receipt":true,"target":"private-recipient"}`},
		} {
			if _, err := s.event(ctx, tx, fixtureTask, nil, data.kind, json.RawMessage(data.detail)); err != nil {
				return err
			}
		}
		return nil
	})
	must(t, err)
	first, err := s.LifecycleEvents(ctx, fixtureTask, nil, 0, 2)
	if err != nil || first.Next == nil || len(first.Entries) != 2 {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	next, err := s.LifecycleEvents(ctx, fixtureTask, nil, *first.Next, 2)
	if err != nil || next.Next != nil || len(next.Entries) != 2 || next.Entries[0].Kind != "unclassified_event" {
		t.Fatalf("second page = %+v, %v", next, err)
	}
	b, err := json.Marshal([]ports.LifecyclePage{first, next})
	if err != nil || strings.Contains(string(b), "private-") || !strings.Contains(string(b), `"queue_receipt":true`) {
		t.Fatalf("invalid projection: %s, %v", b, err)
	}
}

func TestLifecycleIngressQuotaAndPrincipalPaging(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	path := RequestPath(filepath.Join(root, "tasks.db"))
	must(t, InitializeRequests(ctx, path))
	s, err := OpenRequests(ctx, path, fixtureCodec{}, false)
	must(t, err)
	defer s.Close()
	for i := range 60 {
		a := ports.IngressAttempt{ID: fmt.Sprintf("anonymous-%d", i), Operation: ports.OpSubmit, Transport: "rest"}
		must(t, s.StartIngress(ctx, a))
	}
	if err := s.StartIngress(ctx, ports.IngressAttempt{ID: "over-limit"}); err == nil {
		t.Fatal("unauthenticated quota did not apply")
	}
	for _, principal := range []ports.PrincipalID{"first", "second"} {
		a := ports.IngressAttempt{ID: string(principal), Principal: principal, Authority: ports.LocalAuthority, Operation: ports.OpSubmit, Transport: "rest"}
		must(t, s.StartIngress(ctx, a))
		a.TaskID, a.Outcome = fixtureTask, "accepted"
		must(t, s.FinishIngress(ctx, a))
	}
	rejected := ports.IngressAttempt{ID: "rejected", Principal: "first", Authority: ports.LocalAuthority, Operation: ports.OpSubmit, Transport: "rest"}
	must(t, s.StartIngress(ctx, rejected))
	rejected.TaskID, rejected.Outcome = fixtureTask, "rejected"
	must(t, s.FinishIngress(ctx, rejected))
	got, err := s.TaskIngress(ctx, []ports.TaskID{fixtureTask}, "first", ports.LocalAuthority, 0, 1)
	if err != nil || len(got) != 1 || got[0].Principal != "first" {
		t.Fatalf("principal page = %+v, %v", got, err)
	}
	got, err = s.TaskIngress(ctx, []ports.TaskID{fixtureTask}, "", ports.LocalAuthority, 0, 10)
	if err != nil || len(got) != 2 || got[0].ID != "first" || got[1].ID != "second" {
		t.Fatalf("local authority page = %+v, %v", got, err)
	}
}

func TestIngressRetentionPreservesPendingReservations(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	t.Setenv("ATO_HOME", dir)
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	path := RequestPath(filepath.Join(dir, "tasks.db"))
	must(t, InitializeRequests(ctx, path))
	store, err := OpenRequests(ctx, path, fixtureCodec{}, false)
	must(t, err)
	defer store.Close()
	// Fill the unattributed bucket with unresolved reservations older than the rate window.
	err = store.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1000)
			INSERT INTO lifecycle_ingress(id,transport,operation,principal,authority,repo,outcome,started)
			SELECT 'pending-'||i,'rest','submit','','','','pending',0 FROM n`)
		return err
	})
	must(t, err)
	next := ports.IngressAttempt{ID: "next"}
	if err := store.StartIngress(ctx, next); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("full pending bucket: %v", err)
	}
	must(t, store.FinishIngress(ctx, ports.IngressAttempt{ID: "pending-2", Outcome: "rejected"}))
	must(t, store.StartIngress(ctx, next))
	if row, err := store.ReadIngress(ctx, "pending-1"); err != nil || row.Outcome != "pending" {
		t.Fatalf("lost oldest pending reservation: %+v, %v", row, err)
	}
	if _, err := store.ReadIngress(ctx, "pending-2"); !record.Is(err, ports.ErrNotFound) {
		t.Fatalf("retained evictable row: %v", err)
	}
}
