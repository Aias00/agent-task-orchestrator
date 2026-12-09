package sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestTimelineEventKindFilter(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	if err := f.EnsureTimelineKeys(); err != nil {
		t.Fatal(err)
	}
	binding := f.task.Summary.Task
	caller := ports.Caller{Principal: "fixture", Authority: ports.LocalAuthority}
	add := func(kind string) ports.EventID {
		t.Helper()
		var id ports.EventID
		if err := f.write(f.ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(f.ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
				VALUES(?,?,?,'{}',1) RETURNING id`, binding.ID, r2Run, kind).Scan(&id)
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := add("fixture_started")
	add("fixture_ignored")
	second := add("fixture_finished")
	high := add("fixture_ignored")
	read := func(q ports.TimelineQuery, size int) ports.TimelinePage {
		t.Helper()
		page, err := f.RunTimeline(f.ctx, caller, binding, binding.ID, &q, nil, &size)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	kinds := []string{"fixture_started", "fixture_finished", "fixture_started"}
	page := read(ports.TimelineQuery{EventKinds: kinds}, 1)
	if !page.HasMore || page.NextCursor == nil || page.CheckpointCursor != nil || page.HighWatermark != high ||
		len(page.Events) != 1 || page.Events[0].ID != first {
		t.Fatalf("first page = %+v", page)
	}
	later := add("fixture_finished")
	for _, filter := range [][]string{nil, {"fixture_started"}, {"fixture_finished", "fixture_started", "fixture_ignored"}} {
		_, err := f.RunTimeline(f.ctx, caller, binding, binding.ID, &ports.TimelineQuery{PageCursor: page.NextCursor, EventKinds: filter}, nil, nil)
		if !record.Is(err, ports.ErrForbidden) {
			t.Fatalf("cursor replay under %v = %v", filter, err)
		}
	}
	canonical := []string{"fixture_finished", "fixture_started"}
	continued := read(ports.TimelineQuery{PageCursor: page.NextCursor, EventKinds: canonical}, 1)
	if continued.HasMore || continued.NextCursor != nil || continued.CheckpointCursor == nil || continued.HighWatermark != high ||
		continued.ObservedAt != page.ObservedAt || len(continued.Events) != 1 || continued.Events[0].ID != second {
		t.Fatalf("continued page = %+v", continued)
	}
	resumed := read(ports.TimelineQuery{PageCursor: continued.CheckpointCursor, EventKinds: canonical}, 1)
	if resumed.HighWatermark != later || len(resumed.Events) != 1 || resumed.Events[0].ID != later || resumed.CheckpointCursor == nil {
		t.Fatalf("checkpoint page = %+v", resumed)
	}
	if empty := read(ports.TimelineQuery{PageCursor: resumed.CheckpointCursor, EventKinds: canonical}, 1); len(empty.Events) != 0 || empty.CheckpointCursor == nil {
		t.Fatalf("empty checkpoint page = %+v", empty)
	}

	key, err := f.timelineCursorKey(false, false)
	if err != nil {
		t.Fatal(err)
	}
	codec, err := timelineCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := decodeTimelineCursor(codec, *page.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	observed := time.Unix(int64(page.ObservedAt), 0)
	if cursor.Expires != observed.Add(24*time.Hour).Unix() && cursor.Expires != observed.Add(24*time.Hour+time.Second).Unix() {
		t.Fatalf("cursor did not get a 24-hour lifetime: %+v", cursor)
	}
	cursor.Expires = time.Now().Unix()
	expired, err := cursor.seal(codec)
	if err != nil {
		t.Fatal(err)
	}
	stale := read(ports.TimelineQuery{PageCursor: &expired, EventKinds: canonical}, 1)
	if !stale.ResyncRequired || stale.Gap == nil || stale.Gap.Reason != "cursor_expired" || stale.NextCursor != nil || stale.CheckpointCursor != nil {
		t.Fatalf("expired page = %+v", stale)
	}

	legacy := read(ports.TimelineQuery{}, 1)
	if legacy.NextCursor == nil {
		t.Fatalf("legacy page = %+v", legacy)
	}
	legacyCursor, err := decodeTimelineCursor(codec, *legacy.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	rawScope, err := json.Marshal([]any{caller.Principal, caller.Authority, binding.ID, binding.Kind, binding.ParentID,
		binding.ChildName, binding.Generation, binding.Repository, binding.ID, legacyCursor.Run})
	if err != nil {
		t.Fatal(err)
	}
	if legacyCursor.EventKinds != "" || legacyCursor.Scope != contract.SHA256(rawScope) {
		t.Fatalf("legacy cursor scope changed: %+v", legacyCursor)
	}
	_, err = f.RunTimeline(f.ctx, caller, binding, binding.ID,
		&ports.TimelineQuery{PageCursor: legacy.NextCursor, EventKinds: canonical}, nil, nil)
	if !record.Is(err, ports.ErrForbidden) {
		t.Fatalf("legacy cursor replay with a filter = %v", err)
	}
	nilFilter := read(ports.TimelineQuery{PageCursor: legacy.NextCursor}, 20)
	emptyFilter := read(ports.TimelineQuery{PageCursor: legacy.NextCursor, EventKinds: []string{}}, 20)
	if len(nilFilter.Events) == 0 || !slices.EqualFunc(nilFilter.Events, emptyFilter.Events, func(a, b ports.TimelineEvent) bool { return a.ID == b.ID }) {
		t.Fatalf("empty and nil filters differ: %+v %+v", emptyFilter, nilFilter)
	}
	maxKinds := append([]string{}, canonical...)
	for len(maxKinds) < 32 {
		maxKinds = append(maxKinds, fmt.Sprintf("%s%02d", strings.Repeat("x", 62), len(maxKinds)))
	}
	maxPage := read(ports.TimelineQuery{EventKinds: maxKinds}, 1)
	if maxPage.NextCursor == nil || len(*maxPage.NextCursor) > ports.TimelineCursorMax {
		t.Fatalf("maximum whitelist exceeded cursor size: %+v", maxPage)
	}
	// Even an event outside the whitelist can anchor the complete ledger window.
	if err := f.write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, `UPDATE events SET created_at=2 WHERE id=?`, high)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	changed := read(ports.TimelineQuery{PageCursor: page.NextCursor, EventKinds: canonical}, 1)
	if !changed.ResyncRequired || changed.Gap == nil || changed.Gap.Reason != "history_changed" || len(changed.Events) != 0 {
		t.Fatalf("changed watermark page = %+v", changed)
	}
}
