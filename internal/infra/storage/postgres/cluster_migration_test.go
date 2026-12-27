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
