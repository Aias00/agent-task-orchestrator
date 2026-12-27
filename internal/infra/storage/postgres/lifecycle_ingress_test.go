package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestPostgresIngressQuotaAfterLockWait(t *testing.T) {
	s, ctx := testAuthority(t)
	if err := s.EnsureLifecycle(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO ato_cluster.lifecycle_ingress(id,transport,operation,principal,authority,repo,outcome,started)
		SELECT 'seed-' || n,'rest','submit','alice','cluster','','pending',
		       CASE WHEN n<=298 THEN clock_timestamp() ELSE clock_timestamp()-interval '2 minutes' END
		FROM generate_series(1,300) AS n`); err != nil {
		t.Fatal(err)
	}
	attempt := ports.IngressAttempt{ID: "before-wait", Principal: "alice", Authority: ports.ClusterAuthority}
	if err := s.StartIngress(ctx, attempt); err != nil {
		t.Fatalf("attempt below the minute quota: %v", err)
	}

	holder, err := s.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock($1, 1)`, projectsql.PostgresIngressNamespace); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `INSERT INTO ato_cluster.lifecycle_ingress(id,transport,operation,principal,authority,repo,outcome)
		VALUES('holder','rest','submit','alice','cluster','','pending')`); err != nil {
		t.Fatal(err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	// Anonymous admission must use a separate lock even while this write holds
	// the authenticated bucket.
	if err := s.StartIngress(waitCtx, ports.IngressAttempt{ID: "anonymous", Authority: ports.ClusterAuthority}); err != nil {
		t.Fatalf("anonymous bucket blocked by authenticated lock: %v", err)
	}
	attempt.ID = "after-wait"
	result := make(chan error, 1)
	go func(a ports.IngressAttempt) { result <- s.StartIngress(waitCtx, a) }(attempt)
	// Commit only after the attempt is actually waiting for the database lock.
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var waiting bool
		if err := s.Pool.QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_locks
			WHERE locktype='advisory' AND classid=$1 AND objid=1 AND objsubid=2 AND NOT granted)`, projectsql.PostgresIngressNamespace).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("attempt completed before the bucket lock was released: %v", err)
		case <-waitCtx.Done():
			t.Fatal("attempt did not wait for the bucket lock")
		case <-poll.C:
		}
	}
	if err := holder.Commit(waitCtx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !record.Is(err, ports.ErrBusy) {
		t.Fatalf("attempt ignored the row committed by the previous writer: %v", err)
	}
	if _, err := s.ReadIngress(ctx, attempt.ID); !record.Is(err, ports.ErrNotFound) {
		t.Fatalf("quota rejection persisted a reservation: %v", err)
	}
	attempt.Authority = ports.LocalAuthority
	if err := s.StartIngress(ctx, attempt); err != nil {
		t.Fatalf("quota affected another authority: %v", err)
	}
	attempt.ID, attempt.Principal, attempt.Authority = "other-principal", "bob", ports.ClusterAuthority
	if err := s.StartIngress(ctx, attempt); err != nil {
		t.Fatalf("quota affected another principal: %v", err)
	}
}

func TestPostgresIngressRetention(t *testing.T) {
	s, ctx := testAuthority(t)
	if err := s.EnsureLifecycle(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		principal ports.PrincipalID
		other     ports.PrincipalID
		retained  int
		quota     int
	}{
		{name: "anonymous", other: "alice", retained: 1000, quota: 60},
		{name: "authenticated", principal: "alice", retained: 20000, quota: 300},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := s.Pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`TRUNCATE ato_cluster.lifecycle_ingress`)
			exec(`INSERT INTO ato_cluster.lifecycle_ingress(id,transport,operation,principal,authority,repo,outcome,started,finished)
				VALUES('other-bucket','rest','submit',$1,'cluster','','accepted',clock_timestamp()-interval '2 minutes',clock_timestamp())`, tt.other)
			exec(`INSERT INTO ato_cluster.lifecycle_ingress(id,transport,operation,principal,authority,repo,outcome,started)
				SELECT 'seed-' || n,'rest','submit',$1,'cluster','','pending',clock_timestamp()-interval '2 minutes'
				FROM generate_series(1,$2) AS n ORDER BY n`, tt.principal, tt.retained)
			attempt := ports.IngressAttempt{ID: "new", Principal: tt.principal, Authority: ports.ClusterAuthority}
			if err := s.StartIngress(ctx, attempt); !record.Is(err, ports.ErrBusy) {
				t.Fatalf("full pending bucket admitted a reservation: %v", err)
			}

			// Finish in reverse sequence order to distinguish oldest seq from
			// earliest finish time. The earlier pending row must survive.
			finish := attempt
			finish.Outcome = "accepted"
			for _, id := range []string{"seed-3", "seed-2"} {
				finish.ID = id
				if err := s.FinishIngress(ctx, finish); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE ato_cluster.lifecycle_ingress SET started=clock_timestamp() WHERE seq IN (
				SELECT seq FROM ato_cluster.lifecycle_ingress WHERE principal=$1 ORDER BY seq LIMIT $2
			)`, tt.principal, tt.quota)
			if err := s.StartIngress(ctx, attempt); !record.Is(err, ports.ErrBusy) {
				t.Fatalf("full bucket admission ignored the minute quota: %v", err)
			}
			if row, err := s.ReadIngress(ctx, "seed-2"); err != nil || row.Finished == nil {
				t.Fatalf("quota rejection evicted a row: %+v, %v", row, err)
			}
			exec(`UPDATE ato_cluster.lifecycle_ingress SET started=clock_timestamp()-interval '2 minutes' WHERE principal=$1`, tt.principal)

			duplicate := attempt
			duplicate.ID = "seed-1"
			if err := s.StartIngress(ctx, duplicate); !record.Is(err, ports.ErrRequestConflict) {
				t.Fatalf("duplicate admission: %v", err)
			}
			if row, err := s.ReadIngress(ctx, "seed-2"); err != nil || row.Finished == nil {
				t.Fatalf("failed insertion did not roll back eviction: %+v, %v", row, err)
			}
			if err := s.StartIngress(ctx, attempt); err != nil {
				t.Fatalf("full bucket with a finished row rejected admission: %v", err)
			}
			if _, err := s.ReadIngress(ctx, "seed-2"); !record.Is(err, ports.ErrNotFound) {
				t.Fatalf("oldest finished row survived eviction: %v", err)
			}
			for id, want := range map[string]string{"seed-1": "pending", "new": "pending", "seed-3": "accepted", "other-bucket": "accepted"} {
				if row, err := s.ReadIngress(ctx, id); err != nil || row.Outcome != want {
					t.Fatalf("wrong state for %s: %+v, %v", id, row, err)
				}
			}
		})
	}
}
