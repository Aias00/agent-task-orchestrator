package ports

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProgressWindowFollowsRunAcrossObserverRestarts(t *testing.T) {
	start := time.Unix(1234567, 987654321)
	interval := 10 * time.Minute
	if ProgressKey("run-a", start, start.Add(interval-time.Second), interval) != "" ||
		ProgressKey("run-a", start, start.Add(time.Hour), 0) != "" {
		t.Fatal("progress scheduled before due or while disabled")
	}
	due := start.Add(interval)
	key := ProgressKey("run-a", start, due, interval)
	if subject, got := ProgressSubject(key, due); subject != "run-a" || got != interval {
		t.Fatalf("unexpected subject or interval %q %v", subject, got)
	}
	if key != ProgressKey("run-a", start, due.Add(7*time.Minute), interval) {
		t.Fatal("second sample in the same window would enqueue again")
	}
	later := start.Add(5 * interval)
	if subject, _ := ProgressSubject(key, later); subject != "" {
		t.Fatal("expired window still deliverable")
	}
	if next := ProgressKey("run-a", start, later, interval); next == "" || next == key || next == ProgressKey("run-b", start, later, interval) {
		t.Fatal("next window must be due and bound to this run")
	}
}

func TestProgressLateReceiptDoesNotReplaceNewerCheckpoint(t *testing.T) {
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	interval := time.Minute
	target := "session-fixture"
	older, newer := SHA256(strings.Repeat("a", 64)), SHA256(strings.Repeat("b", 64))
	history := []Notification{
		{Kind: NoticeProgress, State: NoticeUnknown, Target: &target, CreatedAt: start.Add(2 * interval),
			DedupeKey: ProgressKey("run", start, start.Add(2*interval), interval) + ":" + string(newer)},
		{Kind: NoticeProgress, State: NoticeSent, Target: &target, CreatedAt: start.Add(interval), UpdatedAt: start.Add(3 * interval),
			DedupeKey: ProgressKey("run", start, start.Add(interval), interval) + ":" + string(older)},
	}
	window := ProgressKey("run", start, start.Add(3*interval), interval)
	if key := NextProgressKey(window, newer, slices.Values(history), &target); key != "" {
		t.Fatalf("late receipt reopened latest checkpoint: %s", key)
	}
	if key := NextProgressKey(window, newer, slices.Values(history), new("new-session")); key == "" {
		t.Fatal("another destination consumed the latest checkpoint")
	}
}
