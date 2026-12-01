package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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
	if err != nil {
		t.Fatal(err)
	}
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
	if err := InitializeRequests(ctx, path); err != nil {
		t.Fatal(err)
	}
	s, err := OpenRequests(ctx, path, fixtureCodec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := range 60 {
		a := ports.IngressAttempt{ID: fmt.Sprintf("anonymous-%d", i), Operation: ports.OpSubmit, Transport: "rest"}
		if err := s.StartIngress(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.StartIngress(ctx, ports.IngressAttempt{ID: "over-limit"}); err == nil {
		t.Fatal("unauthenticated quota did not apply")
	}
	for _, principal := range []ports.PrincipalID{"first", "second"} {
		a := ports.IngressAttempt{ID: string(principal), Principal: principal, Authority: ports.LocalAuthority, Operation: ports.OpSubmit, Transport: "rest"}
		if err := s.StartIngress(ctx, a); err != nil {
			t.Fatal(err)
		}
		a.TaskID, a.Outcome = fixtureTask, "accepted"
		if err := s.FinishIngress(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.TaskIngress(ctx, []ports.TaskID{fixtureTask}, "first", ports.LocalAuthority, 0, 1)
	if err != nil || len(got) != 1 || got[0].Principal != "first" {
		t.Fatalf("principal page = %+v, %v", got, err)
	}
}
