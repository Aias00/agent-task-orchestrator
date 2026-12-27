package record_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func TestNotificationLedgerIndexAndLimits(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "tasks.db")
	if err := sqlite.InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_index_info('board_delivery_route_state_id') ORDER BY seqno`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil || !slices.Equal(columns, []string{"route_id", "state", "id"}) {
		t.Fatalf("delivery keyset index = %v, %v", columns, err)
	}

	// A nil Run also verifies that invalid limits are rejected before querying.
	ledger := record.NotificationLedger{}
	for _, limit := range []int{-1, 0} {
		if _, err := ledger.NotificationRoutes(ctx, "owner", ports.ChannelCodex, "", limit); !record.Is(err, ports.ErrUsage) {
			t.Errorf("routes limit %d: %v", limit, err)
		}
		if _, err := ledger.BoardNoticeReceipts(ctx, "route", ports.BoardNoticeSent, "", limit); !record.Is(err, ports.ErrUsage) {
			t.Errorf("receipts limit %d: %v", limit, err)
		}
	}
}

func TestNotificationLedgerCapsPositiveLimits(t *testing.T) {
	for _, limit := range []struct{ requested, query int }{{1, 1}, {100, 100}, {101, 100}} {
		var queryLimits []any
		ledger := record.NotificationLedger{Run: func(_ context.Context, _ bool, run func(record.NotificationQuery) error) error {
			return run(record.NotificationQuery{
				Rows: func(_ string, args []any, _ func(record.NotificationRows) error) error {
					queryLimits = append(queryLimits, args[len(args)-1])
					return nil
				},
			})
		}}
		if _, err := ledger.NotificationRoutes(t.Context(), "owner", ports.ChannelCodex, "", limit.requested); err != nil {
			t.Fatalf("routes limit %d: %v", limit.requested, err)
		}
		if _, err := ledger.BoardNoticeReceipts(t.Context(), "route", ports.BoardNoticeSent, "", limit.requested); err != nil {
			t.Fatalf("receipts limit %d: %v", limit.requested, err)
		}
		if want := []any{limit.query, limit.query}; !slices.Equal(queryLimits, want) {
			t.Fatalf("requested limit %d reached queries as %v, want %v", limit.requested, queryLimits, want)
		}
	}
}

func TestNotificationLedgerActiveRouteSelection(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "tasks.db")
	if err := sqlite.InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.OpenLocal(ctx, path, nil, "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ledger := store.BoardNotifications().(record.NotificationLedger)
	owner, channel := ports.PrincipalID("alice"), ports.ChannelCodex
	for _, route := range []ports.NotificationRoute{
		{ID: "first", Owner: owner, Channel: channel},
		{ID: "lookahead", Owner: owner, Channel: channel},
		{ID: "other-owner", Owner: "bob", Channel: channel},
		{ID: "other-channel", Owner: owner, Channel: ports.ChannelFeishu},
	} {
		route.Target = route.ID
		if _, err := ledger.PutNotificationRoute(ctx, route); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool, ids ...string) {
		t.Helper()
		if got, err := ledger.NotificationRoutesActive(ctx, owner, channel, ids); err != nil || got != want {
			t.Fatalf("active selection %v = %t, %v, want %t", ids, got, err, want)
		}
	}
	check(true, "first", "lookahead")
	check(false, "first", "missing")
	check(false, "first", "other-owner")
	check(false, "first", "other-channel")
	if ok, err := ledger.RevokeNotificationRoute(ctx, owner, "lookahead"); !ok || err != nil {
		t.Fatalf("revoke lookahead = %t, %v", ok, err)
	}
	check(true, "first")
	check(false, "first", "lookahead")
}

func TestNotificationLedgerRouteCollision(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "tasks.db")
	if err := sqlite.InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.OpenLocal(ctx, path, nil, "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ledger := store.BoardNotifications()
	route := ports.NotificationRoute{ID: "route", Owner: "alice", Root: "task", Task: "task", Channel: ports.ChannelCodex, Target: "fixture"}
	put := func(r ports.NotificationRoute) ports.NotificationRoute {
		t.Helper()
		got, err := ledger.PutNotificationRoute(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := put(route); got.ID != route.ID {
		t.Fatalf("initial enrollment = %+v", got)
	}
	if got := put(route); got.ID != route.ID || got.Owner != route.Owner {
		t.Fatalf("retry = %+v", got)
	}
	duplicate := route
	duplicate.ID = "same-destination"
	if got := put(duplicate); got.ID != route.ID || got.Owner != route.Owner {
		t.Fatalf("destination collision = %+v", got)
	}
	other := route
	other.Owner = "bob"
	if got, err := ledger.PutNotificationRoute(ctx, other); !record.Is(err, ports.ErrForbidden) || got.ID != "" || got.Owner != "" {
		t.Fatalf("cross-owner collision = %+v, %v", got, err)
	}
	if ok, err := ledger.RevokeNotificationRoute(ctx, route.Owner, route.ID); !ok || err != nil {
		t.Fatalf("revoke = %t, %v", ok, err)
	}
	if got := put(duplicate); got.ID != duplicate.ID || got.Revoked {
		t.Fatalf("replacement enrollment = %+v", got)
	}
	if got, err := ledger.PutNotificationRoute(ctx, route); !record.Is(err, ports.ErrRequestConflict) || got.ID != "" || got.Owner != "" {
		t.Fatalf("revoked ID collision = %+v, %v", got, err)
	}
}
