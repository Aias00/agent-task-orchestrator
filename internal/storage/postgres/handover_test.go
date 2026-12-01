package postgres

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestPythonRollbackPreflightPreservesPGState(t *testing.T) {
	s, ctx := testAuthority(t)
	check := func(schema int, confirm bool, code ports.ErrorCode) {
		t.Helper()
		got, err := s.CheckPythonRollback(ctx, schema, confirm)
		if code == "" {
			if err != nil || got.Status != "pg_preflight_passed" {
				t.Fatalf("preflight: %+v %v", got, err)
			}
		} else if !record.Is(err, code) {
			t.Fatalf("preflight: got %v, want %s", err, code)
		}
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	check(5, false, ports.ErrUsage)
	check(4, true, ports.ErrUnsupportedVersion)
	check(5, true, ports.ErrRuntimeDraining)
	exec("UPDATE ato_cluster.meta SET draining=true WHERE singleton")
	check(5, true, "")
	registered := *s
	policy, err := record.JSON(map[string]any{"nodes": s.Nodes, "principals": map[string]any{
		"fixture": map[string]any{"dsh_session_id": "session-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	registered.Policy = record.Document(policy)
	canonical, err := s.Codec.CanonicalJSON(registered.Policy)
	if err != nil {
		t.Fatal(err)
	}
	registered.PolicySHA = record.Digest(canonical)
	if _, err := registered.Configure(ctx, s.PolicySHA, true); err != nil {
		t.Fatal(err)
	}
	if _, err := registered.CheckPythonRollback(ctx, 5, true); !record.Is(err, ports.ErrRuntimeHandoverIncompatible) {
		t.Fatalf("registered DSH policy allowed Python rollback: %v", err)
	}
	if _, err := s.Configure(ctx, registered.PolicySHA, true); err != nil {
		t.Fatal(err)
	}
	check(5, true, "")
	exec(`INSERT INTO ato_cluster.workflows (id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
		VALUES ('task-fixture','fixture','parent-key','parent-request','{}','parent-spec','{"status":"completed"}',1,1)`)
	exec("INSERT INTO ato_cluster.workflow_slots (workflow_id,name,node_id) VALUES ('task-fixture','child','node')")
	check(5, true, ports.ErrBusy)
	exec("DELETE FROM ato_cluster.workflow_slots WHERE workflow_id='task-fixture'")
	check(5, true, ports.ErrRuntimeHandoverIncompatible)
	var draining bool
	var version int
	var history string
	err = s.Pool.QueryRow(ctx, `SELECT draining,version,
		(SELECT spec_digest FROM ato_cluster.workflows WHERE id='task-fixture') FROM ato_cluster.meta WHERE singleton`).
		Scan(&draining, &version, &history)
	if err != nil || !draining || version != 5 || history != "parent-spec" {
		t.Fatalf("preflight mutated state: %v %d %q %v", draining, version, history, err)
	}
}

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
