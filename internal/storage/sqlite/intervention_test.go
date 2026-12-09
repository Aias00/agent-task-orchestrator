package sqlite

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestInterventionNoticeLegacyFingerprint(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	id := f.task.Summary.Task.ID
	observerSQL(t, f.Local, f.ctx, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", fixtureSession, id)
	row, err := f.Task(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	reason := ports.ErrorCode("WORKER_FAILED")
	if _, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding,
		ExpectedRevision: row.Revision, State: "blocked", Reason: &reason}); err != nil {
		t.Fatal(err)
	}
	row, err = f.Task(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := strings.Repeat("a", 64)
	key := "failure:" + string(id) + ":" + fingerprint
	event := `{"fingerprint":"` + fingerprint + `"}`
	observerSQL(t, f.Local, f.ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
		VALUES(?,?,'worker_failure_evidence',?,?)`, id, r2Run, event, record.Now())
	observerSQL(t, f.Local, f.ctx, `INSERT INTO notifications(id,dedupe_key,task_id,kind,target_session,body,state,receipt_id,created_at,updated_at,delivery_json)
		VALUES('notice-legacy',?,?,'failure',?,'fixture','sent',?,1,2,'{}')`, key, id, fixtureSession, observerReceipt)
	read := func(want ports.NoticeState) {
		t.Helper()
		receipt, err := f.Intervention(f.ctx, row, new(r2Run))
		if err != nil || receipt == nil || len(receipt.Deliveries) != 1 || receipt.Deliveries[0].State != want {
			t.Fatalf("legacy intervention want %s: %+v %v", want, receipt, err)
		}
	}
	read(ports.NoticeUnqueued)
	observerSQL(t, f.Local, f.ctx, "UPDATE notifications SET created_at=?,updated_at=? WHERE dedupe_key=?", record.Now(), record.Now(), key)
	read(ports.NoticeSent)
	observerSQL(t, f.Local, f.ctx, "UPDATE notifications SET target_session=? WHERE dedupe_key=?", otherObserverReceipt, key)
	read(ports.NoticeUnqueued)
	observerSQL(t, f.Local, f.ctx, "UPDATE notifications SET target_session=?,receipt_id=NULL WHERE dedupe_key=?", fixtureSession, key)
	read(ports.NoticeUnknown)
}
