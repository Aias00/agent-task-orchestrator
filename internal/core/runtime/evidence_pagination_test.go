package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// sqliteCursorRows mirrors sqlite.Local.Events: nil returns the newest limit
// events ascending; non-nil returns events with ID > cursor ascending.
type sqliteCursorRows struct {
	ports.TaskRows
	events []ports.Event
}

func (r sqliteCursorRows) Events(_ context.Context, _ ports.TaskID, cursor *ports.EventID, limit int) ([]ports.Event, error) {
	if limit < 1 || limit > 200 {
		return nil, fmt.Errorf("invalid limit %d", limit)
	}
	if cursor == nil {
		start := len(r.events) - limit
		if start < 0 {
			start = 0
		}
		return append([]ports.Event{}, r.events[start:]...), nil
	}
	page := make([]ports.Event, 0, limit)
	for _, event := range r.events {
		if event.Ref.ID > *cursor {
			page = append(page, event)
			if len(page) == limit {
				break
			}
		}
	}
	return page, nil
}

func TestReadRunEvalPagesBeyondNewestEventWindow(t *testing.T) {
	taskID := ports.TaskID("task-" + strings.Repeat("7", 32))
	runID := ports.RunID("run-" + strings.Repeat("8", 32))
	generation := ports.Generation(1)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	encode := func(value any) ports.JSONDocument {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	event := func(id ports.EventID, kind string, at time.Time, detail any) ports.Event {
		return ports.Event{
			Ref:        ports.EventRef{ID: id, TaskID: taskID, RunID: &runID},
			Kind:       kind,
			OccurredAt: at,
			Detail:     encode(detail),
		}
	}
	events := []ports.Event{
		event(1, "worker_dispatch_open", base, map[string]any{"attempt": 1}),
		event(2, "worker_usage", base.Add(time.Minute), map[string]any{
			"attempt": 1, "provider": "codex", "source": "cli", "scope": "turn",
			"mode": "cumulative", "total_tokens": 500,
		}),
		event(3, "worker_dispatch_resolved", base.Add(5*time.Minute), map[string]any{"dispatch_id": 1, "state": "completed"}),
		event(4, "checks_finished", base.Add(6*time.Minute), map[string]any{"attempt": 1, "passed": true}),
	}
	for id := ports.EventID(5); id <= 250; id++ {
		events = append(events, event(id, "padding_event", base.Add(time.Duration(id)*time.Minute), map[string]any{}))
	}

	taskRecord := ports.TaskRecord{Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: taskID, Generation: &generation}}}
	runRecord := ports.RunRecord{Binding: ports.RunBinding{RunID: runID}, Kind: ports.RunInitial}
	report, err := ReadRunEval(t.Context(), sqliteCursorRows{events: events}, nil, taskRecord, &runRecord, nil, nil)
	if err != nil {
		t.Fatalf("ReadRunEval failed: %v", err)
	}
	if report.FirstPass.EvaluatedRuns != 1 || report.FirstPass.PassedFirstPass != 1 || report.FirstPass.PassRate == nil || *report.FirstPass.PassRate != 1 {
		t.Fatalf("first pass evidence missing: %+v", report.FirstPass)
	}
	if got := report.Timing.ByCategorySeconds["execution"]; got != 300 {
		t.Fatalf("execution seconds = %v, want 300", got)
	}
	if report.Usage.ProviderTotalTokens == nil || *report.Usage.ProviderTotalTokens != 500 {
		t.Fatalf("provider tokens = %v, want 500", report.Usage.ProviderTotalTokens)
	}
}

func TestReadContextManifestPagesBeyondNewestEventWindow(t *testing.T) {
	taskID := ports.TaskID("task-" + strings.Repeat("9", 32))
	runID := ports.RunID("run-" + strings.Repeat("a", 32))
	generation := ports.Generation(1)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	validSHA := ports.SHA256(strings.Repeat("a", 64))
	encode := func(value any) ports.JSONDocument {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	event := func(id ports.EventID, kind string, detail any) ports.Event {
		return ports.Event{
			Ref:        ports.EventRef{ID: id, TaskID: taskID, RunID: &runID},
			Kind:       kind,
			OccurredAt: base.Add(time.Duration(id) * time.Second),
			Detail:     encode(detail),
		}
	}
	events := []ports.Event{
		event(1, "worker_dispatch_open", map[string]any{
			"attempt": 1, "spec_sha256": validSHA, "revision": 1, "input_sha256": validSHA,
			"assembly": ports.ContextAssembly{Version: 1, Items: []ports.ContextItem{{
				Kind: "worker_contract", Required: true, Included: true,
			}}},
		}),
		event(2, "worker_context_rejected", map[string]any{
			"attempt": 2, "reason": "context_budget_exceeded", "bytes": 140000, "limit_bytes": promptLimit,
		}),
	}
	for id := ports.EventID(3); id <= 250; id++ {
		events = append(events, event(id, "padding_event", map[string]any{}))
	}

	taskRecord := ports.TaskRecord{Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: taskID, Generation: &generation}}}
	runRecord := ports.RunRecord{Binding: ports.RunBinding{RunID: runID}}
	view, err := ReadContextManifest(t.Context(), sqliteCursorRows{events: events}, nil, taskRecord, &runRecord)
	if err != nil {
		t.Fatalf("ReadContextManifest failed: %v", err)
	}
	if len(view.Attempts) != 1 || view.Attempts[0].Attempt != 1 {
		t.Fatalf("attempts = %+v, want attempt 1", view.Attempts)
	}
	if len(view.Rejections) != 1 || view.Rejections[0].EventID != 2 || view.Rejections[0].Code != ports.ErrorCode("WORKER_CONTEXT_TOO_LARGE") {
		t.Fatalf("rejections = %+v, want early event 2", view.Rejections)
	}
}
