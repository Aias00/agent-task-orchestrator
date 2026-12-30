package postgres

import (
	"fmt"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestClusterClaimSkipsIdleAndLockedParentsAndReleasesRowLock(t *testing.T) {
	s, ctx := testAuthority(t)
	insert := func(n int, status string, stop bool) ports.TaskID {
		t.Helper()
		id := ports.TaskID(fmt.Sprintf("task-%032x", n))
		_, err := s.Pool.Exec(ctx, `INSERT INTO ato_cluster.workflows(id,owner,request_key,request_digest,spec,spec_digest,state,
			stop_requested,created_at,updated_at) VALUES($1,'fixture',$1,'fixture','{}','fixture',jsonb_build_object('status',$2::text),$3,0,0)`, id, status, stop)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	insert(1, "completed", false)
	insert(2, "stopped", true)
	insert(3, "blocked", false)
	insert(4, "waiting_input", false)
	locked := insert(5, "running", false)
	stopping := insert(6, "blocked", true)
	command := insert(7, "completed", false)
	if _, err := s.Pool.Exec(ctx, `INSERT INTO ato_cluster.workflow_commands(id,workflow_id,operation,principal,arguments,state)
		VALUES('fixture-resume',$1,'resume','fixture','{}','unknown')`, command); err != nil {
		t.Fatal(err)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT 1 FROM ato_cluster.workflows WHERE id=$1 FOR UPDATE", locked); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []ports.TaskID{stopping, command} {
		lease, err := s.ClaimParent(ctx, "controller", nil, time.Minute)
		if err != nil || lease == nil || lease.TaskID != expected || lease.Owner != "controller" || lease.Epoch != 1 {
			t.Fatalf("expected %s, lease = %+v, %v", expected, lease, err)
		}
		// Claim must commit the row lock before the engine performs any local or remote work.
		probe, err := s.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = probe.Exec(ctx, "SELECT 1 FROM ato_cluster.workflows WHERE id=$1 FOR UPDATE NOWAIT", expected)
		_ = probe.Rollback(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}
	if lease, err := s.ClaimParent(ctx, "controller", nil, time.Minute); err != nil || lease != nil {
		t.Fatalf("claimed an idle, locked, or previously leased row: %+v, %v", lease, err)
	}
}

func TestBlockedParentReclaimsDueProductRead(t *testing.T) {
	s, ctx := testAuthority(t)
	// A controller handover can leave the aggregate blocked even though the
	// child scheduled another read of its retained product.
	due := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	for i, tc := range []struct{ status, run, next string }{
		{"blocked", "run-a", due},
		{"blocked", "run-a", future},
		{"blocked", "run-a", ""},  // no retry left
		{"blocked", "run-b", due}, // stale product
		{"completed", "run-a", due},
		{"waiting_input", "run-a", due},
	} {
		id := fmt.Sprintf("task-%032x", i+1)
		_, err := s.Pool.Exec(ctx, `INSERT INTO ato_cluster.workflows(id,owner,request_key,request_digest,spec,spec_digest,state,
			stop_requested,created_at,updated_at) VALUES($1,'fixture',$1,'fixture','{}','fixture',
			jsonb_build_object('status',$2::text,'reason','NODE_TIMEOUT','nodes',jsonb_build_object('child',
				jsonb_build_object('state','blocked','run_id','run-a','error','NODE_TIMEOUT',
					'artifact',jsonb_build_object('run_id',$3::text,'product_id','product-a'),
					'revalidation',jsonb_strip_nulls(jsonb_build_object('failures',1,'next',nullif($4::text,'')))))),
			false,0,0)`, id, tc.status, tc.run, tc.next)
		if err != nil {
			t.Fatal(err)
		}
	}
	want := ports.TaskID(fmt.Sprintf("task-%032x", 1))
	ids, err := s.ActiveParents(ctx, nil, 10)
	if err != nil || len(ids) != 1 || ids[0] != want {
		t.Fatalf("active parents = %v, %v, want only %s", ids, err, want)
	}
	claim, err := s.ClaimParent(ctx, "replacement", nil, time.Minute)
	if err != nil || claim == nil || claim.TaskID != want {
		t.Fatalf("recovery lease = %+v, %v", claim, err)
	}
	if other, err := s.ClaimParent(ctx, "other", nil, time.Minute); err != nil || other != nil {
		t.Fatalf("unexpected second lease = %+v, %v", other, err)
	}
}
