package sqlite

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestPanelsHistoricalReviewUpgrade(t *testing.T) {
	const legacyRun ports.RunID = "run-00000000000000000000000000000001"
	const verdict = `{"verdict":"request_changes","summary":"legacy","findings":[{"id":"legacy-F1"}]}`
	for _, mode := range []string{"cross-review", "acp-key"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "historical.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			ddl := localDDL
			if mode == "acp-key" {
				ddl = strings.Replace(ddl, "  member_id TEXT NOT NULL DEFAULT '',\n  UNIQUE (run_id, round, member_id)", "  UNIQUE (run_id, round)", 1)
				if ddl == localDDL {
					t.Fatal("fixture must reproduce the previous uniqueness constraint")
				}
				start, end := strings.Index(ddl, "CREATE TABLE IF NOT EXISTS review_groups"), strings.Index(ddl, "CREATE TABLE IF NOT EXISTS acpx_reviews")
				ddl = ddl[:start] + ddl[end:]
			}
			exec("PRAGMA journal_mode=WAL")
			exec(ddl)
			exec(maintenanceDDL)
			exec(`PRAGMA user_version=3; INSERT INTO runtime_maintenance(id,draining,changed_at,actor) VALUES(1,1,1,'fixture')`)
			exec(`INSERT INTO tasks(id,repo_root,repo_key,base_commit,branch,spec_json,spec_sha256,status,created_at,updated_at)
				VALUES(?,'/repo','/git','base','branch','{}','sha','blocked',1,1)`, fixtureTask)
			exec(`INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','settled',1)`, legacyRun, fixtureTask)
			if mode == "cross-review" {
				exec(`INSERT INTO review_groups(id,task_id,run_id,round,product_id,product_fingerprint,config_sha256,policy,created_at)
					VALUES(1,?,?,1,'p','f','c','all',1)`, fixtureTask, legacyRun)
				exec(`INSERT INTO review_members(group_id,member_id,position,config_sha256,config_json,state,verdict_json)
					VALUES(1,'old',0,'c','{}','completed',?)`, verdict)
				exec(`INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,created_at)
					VALUES(?,?,1,'codex','request_changes',?,1)`, fixtureTask, legacyRun, verdict)
			}
			exec(`INSERT INTO acpx_reviews(request_id,task_id,run_id,round,bridge_json,dispatch_json,receipt_json,cleanup,bridge_closed)
				VALUES('historical',?,?,1,'{}','{}','{"delivery":"unknown"}','verified_gone',1)`, fixtureTask, legacyRun)
			for range 2 {
				version, err := MigrateLocal(ctx, path, ports.NotificationUpgrade)
				if err != nil || version != ports.LocalSchemaVersion {
					t.Fatalf("upgrade: schema %d, %v", version, err)
				}
				s, err := OpenLocal(ctx, path, fixtureCodec{}, "fixture", false)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "cross-review" {
					gid := int64(1)
					group, err := s.ReadReviewGroup(ctx, fixtureTask, &gid)
					if err != nil || group == nil || group.Config.CrossReview || len(group.Members) != 1 ||
						group.Members[0].Result.Verdict == nil || group.Members[0].Result.Verdict.Findings[0].ID != "legacy-F1" {
						t.Fatalf("old panel member lost: %+v %v", group, err)
					}
					page, err := s.ReadReviews(ctx, fixtureTask, ports.ReviewsRequest{ReviewID: new(int64(1)), Section: new(ports.ReviewFindings)})
					if err != nil || len(page.Items) != 1 || !strings.Contains(string(page.Items[0]), "legacy-F1") {
						t.Fatalf("old review lost: %+v %v", page, err)
					}
				}
				var count int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM review_responses`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("migration invented response receipts: %d %v", count, err)
				}
				var got acpRow
				err = s.read(ctx, func(tx *sql.Tx) error {
					var err error
					got, err = acpByID(ctx, tx, "historical")
					return err
				})
				if err != nil || got.member != "" || got.task != fixtureTask || got.run != legacyRun || got.round != 1 ||
					got.bridge != "{}" || got.launch != nil || got.dispatch == nil || *got.dispatch != "{}" ||
					got.receipt == nil || *got.receipt != `{"delivery":"unknown"}` || got.cleanup != "verified_gone" || !got.closed {
					t.Fatalf("upgrade altered historical ACP fields: %+v %v", got, err)
				}
				err = s.read(ctx, func(tx *sql.Tx) error {
					code, err := blockers(ctx, tx, fixtureTask)
					if code != ports.ErrACPXDeliveryUnknown {
						t.Errorf("lost unsettled ACP fence: %s", code)
					}
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
				if err != nil {
					t.Fatal(err)
				}
				if rows.Next() || rows.Err() != nil {
					t.Error("foreign key check failed after upgrade")
				}
				rows.Close()
			}
			if mode == "acp-key" {
				for _, member := range []string{"one", "two"} {
					exec(`INSERT INTO acpx_reviews(request_id,task_id,run_id,round,bridge_json,member_id)
						VALUES(?,?,?,1,'{}',?)`, member, fixtureTask, legacyRun, member)
				}
				var count int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM acpx_reviews WHERE task_id=? AND run_id=? AND round=1`, fixtureTask, legacyRun).Scan(&count); err != nil || count != 3 {
					t.Fatalf("member-specific rows did not share the original round: %d %v", count, err)
				}
			}
		})
	}
}
