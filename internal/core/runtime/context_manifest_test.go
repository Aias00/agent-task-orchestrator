package runtime

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type contextManifestRows struct {
	ports.TaskRows
	events []ports.Event
}

func (r contextManifestRows) Events(_ context.Context, _ ports.TaskID, after *ports.EventID, limit int) ([]ports.Event, error) {
	if after == nil {
		start := len(r.events) - limit
		if start < 0 {
			start = 0
		}
		return append([]ports.Event{}, r.events[start:]...), nil
	}
	page := []ports.Event{}
	for _, event := range r.events {
		if event.Ref.ID > *after {
			page = append(page, event)
			if len(page) == limit {
				break
			}
		}
	}
	return page, nil
}

type contextManifestMaterial struct {
	ports.TaskMaterialTx
	inputs []ports.InputRecord
}

func (m contextManifestMaterial) StoredInputs(context.Context, ports.TaskID) ([]ports.InputRecord, error) {
	return m.inputs, nil
}

func TestReadContextManifestGroupsBytesDiffAndRejections(t *testing.T) {
	taskID := ports.TaskID("task-" + strings.Repeat("1", 32))
	runID := ports.RunID("run-" + strings.Repeat("2", 32))
	gen := ports.Generation(1)
	specSHA := ports.SHA256(strings.Repeat("a", 64))
	inputSHA1 := ports.SHA256(strings.Repeat("b", 64))
	inputSHA2 := ports.SHA256(strings.Repeat("c", 64))
	contractBytes, inputBytes, deltaBytes := 2048, 512, 1024

	encode := func(v any) ports.JSONDocument {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	dispatch1 := encode(map[string]any{
		"attempt":      1,
		"spec_sha256":  specSHA,
		"revision":     1,
		"input_sha256": inputSHA1,
		"assembly": ports.ContextAssembly{
			Version: 1,
			Items: []ports.ContextItem{
				{Kind: "worker_contract", Required: true, Included: true, Digest: &specSHA, Bytes: &contractBytes},
				{Kind: "input_snapshot", Required: true, Included: true, Ref: &ports.EventRef{ID: 7, RunID: &runID}, Digest: &inputSHA1, Bytes: &inputBytes},
				{Kind: "controller_profile", Required: true, Included: true, Digest: &specSHA}, // missing bytes on purpose
				{Kind: "host_check_receipt", Required: true, Included: true, Ref: &ports.EventRef{ID: 8, RunID: &runID}, Bytes: &deltaBytes},
				{Kind: "handoff_delta", Required: false, Included: false, Reason: "context_budget_exceeded"},
			},
		},
	})
	dispatch2 := encode(map[string]any{
		"attempt":      2,
		"spec_sha256":  specSHA,
		"revision":     2,
		"input_sha256": inputSHA2,
		"assembly": ports.ContextAssembly{
			Version: 1,
			Items: []ports.ContextItem{
				{Kind: "worker_contract", Required: true, Included: true, Digest: &specSHA, Bytes: &contractBytes},
				{Kind: "input_snapshot", Required: true, Included: true, Ref: &ports.EventRef{ID: 15, RunID: &runID}, Digest: &inputSHA2, Bytes: &inputBytes},
				{Kind: "handoff_delta", Required: false, Included: true, Bytes: &deltaBytes},
			},
		},
	})
	resolved1 := encode(map[string]any{"dispatch_id": 10, "state": "applied"})
	rejected := encode(map[string]any{"attempt": 3, "reason": "context_budget_exceeded", "bytes": 140000, "limit_bytes": promptLimit})

	rows := contextManifestRows{
		events: []ports.Event{
			{Ref: ports.EventRef{ID: 10, TaskID: taskID, RunID: &runID}, Kind: "worker_dispatch_open", Detail: dispatch1},
			{Ref: ports.EventRef{ID: 11, TaskID: taskID, RunID: &runID}, Kind: "worker_dispatch_resolved", Detail: resolved1},
			{Ref: ports.EventRef{ID: 20, TaskID: taskID, RunID: &runID}, Kind: "worker_dispatch_open", Detail: dispatch2},
			{Ref: ports.EventRef{ID: 30, TaskID: taskID, RunID: &runID}, Kind: "worker_context_rejected", Detail: rejected},
		},
	}
	mat := contextManifestMaterial{
		inputs: []ports.InputRecord{
			{ID: "input-1", Revision: 1},
			{ID: "input-2", Revision: 2},
		},
	}
	taskRecord := ports.TaskRecord{
		Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: taskID, Generation: &gen}},
	}
	runRecord := ports.RunRecord{Binding: ports.RunBinding{RunID: runID}}

	view, err := ReadContextManifest(t.Context(), rows, mat, taskRecord, &runRecord)
	if err != nil {
		t.Fatalf("ReadContextManifest failed: %v", err)
	}
	if view.LimitBytes != promptLimit || len(view.Attempts) != 2 || len(view.Rejections) != 1 {
		t.Fatalf("view = %+v", view)
	}

	// Round 1 reflects targeted rework input_revision=1, partial byte accounting, and omitted optional delta reason.
	a1 := view.Attempts[0]
	if a1.SelectedInputRevision != 1 || a1.DispatchState != "applied" {
		t.Fatalf("attempt 1 = %+v", a1)
	}
	if a1.KnownBytes != contractBytes+inputBytes+deltaBytes {
		t.Fatalf("attempt 1 known_bytes = %d, want %d", a1.KnownBytes, contractBytes+inputBytes+deltaBytes)
	}
	if !slices.Equal(a1.MissingBytesItems, []string{"controller_profile"}) {
		t.Fatalf("missing_bytes_items = %v, want [controller_profile]", a1.MissingBytesItems)
	}
	if len(a1.Groups.ContractAndInputs) != 3 || len(a1.Groups.CurrentStage) != 1 || len(a1.Groups.HistoricalHandoff) != 1 {
		t.Fatalf("attempt 1 groups = %+v", a1.Groups)
	}
	if a1.Groups.HistoricalHandoff[0].Included || a1.Groups.HistoricalHandoff[0].Required || a1.Groups.HistoricalHandoff[0].Reason != "context_budget_exceeded" {
		t.Fatalf("omitted delta = %+v", a1.Groups.HistoricalHandoff[0])
	}

	// Round 2 diff detects replaced input_snapshot, newly included handoff_delta, and removed host_check_receipt/controller_profile.
	a2 := view.Attempts[1]
	if a2.Diff == nil || a2.Diff.ComparedToAttempt != 1 || !slices.Contains(a2.Diff.Added, "handoff_delta") || !slices.Contains(a2.Diff.Removed, "host_check_receipt") {
		t.Fatalf("attempt 2 diff = %+v", a2.Diff)
	}
	if !slices.ContainsFunc(a2.Diff.Changed, func(c ports.ContextManifestChange) bool {
		return c.Kind == "input_snapshot" && c.Change == "replaced" && c.FromDigest == string(inputSHA1) && c.ToDigest == string(inputSHA2)
	}) {
		t.Fatalf("attempt 2 changed = %+v, expected replaced input_snapshot", a2.Diff.Changed)
	}

	// Required material budget rejection exposes WORKER_CONTEXT_TOO_LARGE without raw prompt text.
	rej := view.Rejections[0]
	if rej.Code != ports.ErrorCode("WORKER_CONTEXT_TOO_LARGE") || rej.Attempt != 3 || rej.Bytes != 140000 || rej.LimitBytes != promptLimit {
		t.Fatalf("rejection = %+v", rej)
	}
	if view.DeliveryStages == nil || view.DeliveryStages.Stored != 2 {
		t.Fatalf("delivery_stages = %+v", view.DeliveryStages)
	}
}
