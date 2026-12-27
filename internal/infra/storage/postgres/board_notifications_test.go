package postgres

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestBoardNotificationRoutesPostgresLedger(t *testing.T) {
	store, ctx := testAuthority(t)
	taskID := ports.TaskID("task-00000000000000000000000000000042")
	if _, err := store.AdmitCommand(ctx, fixtureAdmission("before-route-migration", taskID)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pool.Exec(ctx, `DROP TABLE ato_cluster.notification_outbox,ato_cluster.notification_routes`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pool.Exec(ctx, `UPDATE ato_cluster.meta SET version=6`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, true); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("expected busy before draining: %v", err)
	}
	if _, err := store.Pool.Exec(ctx, `UPDATE ato_cluster.meta SET draining=true WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	completeMigrationFixtureTask(t, ctx, store, taskID)
	if health, err := store.Migrate(ctx, true); err != nil || health.Schema == nil || *health.Schema != ports.PGSchemaVersion {
		t.Fatalf("upgrade v6 cluster: %+v %v", health, err)
	}
	if before, err := store.ClusterTask(ctx, taskID); err != nil || before.Task.ID != taskID {
		t.Fatalf("lost historical task: %+v %v", before, err)
	}
	ledger := store.BoardNotifications()
	route := ports.NotificationRoute{ID: strings.Repeat("a", 64), Owner: "fixture",
		Root: taskID, Task: taskID, Channel: ports.ChannelFeishu, Target: "tenant_fixture/cli_fixture/oc_fixture",
		Events: []ports.BoardNoticeKind{ports.BoardNoticeCompleted, ports.BoardNoticeStopped}}
	if saved, err := ledger.PutNotificationRoute(ctx, route); err != nil || saved.ID != route.ID {
		t.Fatalf("route persistence: %+v %v", saved, err)
	}
	notice := ports.BoardNotice{ID: strings.Repeat("b", 64), RouteID: route.ID, Kind: ports.BoardNoticeCompleted,
		ExecutionBinding: ports.ExecutionBinding{TaskID: taskID}}
	pending, err := ledger.PutBoardNotice(ctx, notice)
	if err != nil || pending.State != ports.BoardNoticePending {
		t.Fatalf("outbox persistence: %+v %v", pending, err)
	}
	intent := pending
	intent.State, intent.Attempt = ports.BoardNoticeUncertain, "claim-00000000000000000000000000000041"
	if changed, err := ledger.AdvanceBoardNotice(ctx, pending, intent); err != nil || !changed {
		t.Fatalf("intent compare and swap: %v %v", changed, err)
	}
	if changed, err := ledger.AdvanceBoardNotice(ctx, pending, intent); err != nil || changed {
		t.Fatalf("lost compare and swap fence: %v %v", changed, err)
	}
	rows, err := ledger.BoardNoticeReceipts(ctx, route.ID, ports.BoardNoticeUncertain, "", 10)
	if err != nil || len(rows) != 1 || rows[0].Attempt != intent.Attempt {
		t.Fatalf("uncertain receipt: %+v %v", rows, err)
	}
	done := intent
	done.State, done.Receipt = ports.BoardNoticeSent, "om_fixture_receipt"
	if changed, err := ledger.AdvanceBoardNotice(ctx, intent, done); err != nil || !changed {
		t.Fatalf("confirm: %v %v", changed, err)
	}
	if replay, err := ledger.PutBoardNotice(ctx, notice); err != nil || replay.State != ports.BoardNoticeSent || replay.Receipt != done.Receipt {
		t.Fatalf("idempotent producer replaced receipt: %+v %v", replay, err)
	}
}
