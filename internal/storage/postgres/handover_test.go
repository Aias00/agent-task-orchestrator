package postgres

import (
	"testing"
	"time"
)

func TestHistoricalParentClaimWaitsForCurrentV2Heartbeat(t *testing.T) {
	s, ctx := testAuthority(t)
	if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.nodes SET capabilities='{"protocol":1}'::jsonb
		WHERE node_id='node'`); err != nil {
		t.Fatal(err)
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO ato_cluster.workflows
		(id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
		VALUES ('task-python','fixture','python','python-request',
			'{"capabilities":{"node":{"protocol":1}}}', 'python-spec','{"status":"queued"}',1,1),
			('task-typed','fixture','typed','typed-request',
			'{"capabilities":{"node":{"instance_id":"fixture-node"}}}', 'typed-spec','{"status":"queued"}',1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.ClaimParent(ctx, "fixture-controller", nil, time.Minute)
	if err != nil || lease == nil || lease.TaskID != "task-typed" {
		t.Fatalf("typed claim: %+v %v", lease, err)
	}
	var changed bool
	err = s.Pool.QueryRow(ctx, `SELECT lease_owner IS NOT NULL OR lease_until IS NOT NULL OR fence <> 0
		FROM ato_cluster.workflows WHERE id='task-python'`).Scan(&changed)
	if err != nil || changed {
		t.Fatalf("Python parent lease changed: %v %v", changed, err)
	}
	if _, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.nodes SET capabilities='{"protocol":2}'::jsonb,
		heartbeat=clock_timestamp()-interval '2 minutes' WHERE node_id='node'`); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ClaimParent(ctx, "fixture-controller", nil, time.Minute); err != nil || got != nil {
		t.Fatalf("stale v2 heartbeat allowed takeover: %+v %v", got, err)
	}
	if _, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.nodes SET heartbeat=clock_timestamp() WHERE node_id='node'`); err != nil {
		t.Fatal(err)
	}
	lease, err = s.ClaimParent(ctx, "fixture-controller", nil, time.Minute)
	if err != nil || lease == nil || lease.TaskID != "task-python" {
		t.Fatalf("historical parent was not eligible after the v2 heartbeat: %+v %v", lease, err)
	}
	var frozenVersion, frozenDigest string
	err = s.Pool.QueryRow(ctx, `SELECT spec->'capabilities'->'node'->>'protocol',spec_digest
		FROM ato_cluster.workflows WHERE id='task-python'`).Scan(&frozenVersion, &frozenDigest)
	if err != nil || frozenVersion != "1" || frozenDigest != "python-spec" {
		t.Fatalf("historical claim changed frozen evidence: %q %q %v", frozenVersion, frozenDigest, err)
	}
}
