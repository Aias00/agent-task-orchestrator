package presentation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestControllerWakeStatus(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) *time.Time { return new(start.Add(time.Duration(seconds) * time.Second)) }
	id := ports.TaskID("task-00000000000000000000000000000001")
	f := ports.NoticeFollowThrough{
		ExecutionBinding: ports.ExecutionBinding{TaskID: id, RunID: new(ports.RunID("run-00000000000000000000000000000001"))},
		ID:               strings.Repeat("1", 64), Current: true, Since: at(0),
		State: ports.FollowPending, Responsible: ports.ResponsibleController,
	}
	project := func(f ports.NoticeFollowThrough, stage, delivery string) ControllerWakeView {
		t.Helper()
		v := ports.StatusView{Task: ports.TaskSummary{Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask}},
			FollowThrough: []ports.NoticeFollowThrough{f}}
		doc := New().Status(v)
		raw, err := json.Marshal(doc["notice_follow_through"])
		if err != nil {
			t.Fatal(err)
		}
		var rows []controllerNotice
		if err := json.Unmarshal(raw, &rows); err != nil || len(rows) != 1 {
			t.Fatalf("invalid handling document %s: %v", raw, err)
		}
		row := rows[0]
		if row.ID != f.ID || row.Responsible != f.Responsible || row.State != f.State ||
			row.Wake.Stage != stage || row.Wake.Delivery != delivery || row.Wake.NativeWake != "unknown" ||
			row.Wake.NextStep == "" || row.Wake.Source == "" {
			t.Fatalf("expected %s/%s: %s", stage, delivery, raw)
		}
		return row.Wake
	}
	empty := project(f, "delivery_unknown", "unknown")
	if empty.Timing != (controllerTiming{}) || empty.Read != "unknown" {
		t.Fatalf("missing evidence supplied a receipt or clock: %+v", empty)
	}
	d := &ports.InterventionDelivery{State: ports.NoticePending, Reason: ports.QueueOccupied, At: at(1)}
	f.Delivery = d
	project(f, "queue_occupied_before_send", "queue_occupied")
	d.State = ports.NoticeUnknown
	project(f, "delivery_unknown", "unknown")
	d.State = ports.NoticeSent
	d.Destination = "origin_codex"
	queued := project(f, "queued_read_unconfirmed", "queued")
	if queued.Read != "unknown" || queued.NativeWakeCapability != ports.WakeUnsupported ||
		queued.Timing.SinceToDelivery == nil || *queued.Timing.SinceToDelivery != 1 ||
		queued.Timing.DeliveryToRead != nil {
		t.Fatalf("delivery invented handling evidence: %+v", queued)
	}
	t.Run("stored_epoch_and_missing_evidence", func(t *testing.T) {
		epoch := time.Unix(0, 0).UTC()
		for _, missing := range []*time.Time{nil, new(time.Time), &epoch, new(epoch.Add(-time.Second))} {
			if elapsedEvidence(missing, at(1)) != nil || elapsedEvidence(missing, missing) != nil || elapsedEvidence(at(-1), missing) != nil {
				t.Fatalf("invented duration for missing evidence at %v", missing)
			}
		}
		if equal := elapsedEvidence(at(0), at(0)); equal == nil || *equal != 0 {
			t.Fatal("equal, positive timestamps lost their measured zero interval")
		}
	})
	f.Reminder = &ports.InterventionDelivery{State: ports.NoticePending, Reason: ports.QueueOccupied, At: at(6)}
	f.ReadAt = at(2)
	read := project(f, "read_unclaimed", "queued")
	if read.Reminder != "queue_occupied" || read.Read != "explicit" || read.Timing.DeliveryToRead == nil ||
		*read.Timing.DeliveryToRead != 1 || read.Timing.ReadToClaim != nil {
		t.Fatalf("independent phases were combined: %+v", read)
	}
	f.State, f.ClaimedAt = ports.FollowClaimed, at(4)
	project(f, "claimed_waiting_progress", "queued")
	claimOnly := f
	claimOnly.ReadAt = nil
	w := project(claimOnly, "claimed_waiting_progress", "queued")
	if w.Read != "unknown" || w.Timing.ReadToClaim != nil || w.Timing.DeliveryToRead != nil {
		t.Fatalf("claim implied a read: %+v", w)
	}
	f.State, f.ProgressAt = ports.FollowDiagnosing, at(7)
	diagnosed := project(f, "diagnosing", "queued")
	if diagnosed.Timing.ReadToClaim == nil || *diagnosed.Timing.ReadToClaim != 2 ||
		diagnosed.Timing.ClaimToDiagnose == nil || *diagnosed.Timing.ClaimToDiagnose != 3 {
		t.Fatalf("missing handling intervals: %+v", diagnosed.Timing)
	}
	f.ParentID, f.Generation, f.Epoch = new(ports.TaskID("task-00000000000000000000000000000002")), new(ports.Generation(1)), new(ports.Epoch(2))
	f.Since, f.ReadAt, f.ProgressAt = at(-30), at(5), at(3)
	d.At = nil
	if w := project(f, "diagnosing", "queued"); w.Timing != (controllerTiming{}) {
		t.Fatalf("missing or reversed clocks gave a delay: %+v", w)
	}
	d.At = at(1)
	if w := project(f, "diagnosing", "queued"); w.Timing.SinceToDelivery != nil {
		t.Fatal("controller subtracted a member checkpoint from an outbox clock")
	}
	recovering := f
	recovering.State, recovering.Responsible, recovering.ProgressAt = ports.FollowRecovering, ports.ResponsibleExecutionHost, at(8)
	if w := project(recovering, "recovering", "queued"); w.Timing.ClaimToDiagnose != nil {
		t.Fatal("a remote host lease supplied a diagnosis receipt")
	}
	action := ControllerAction{ActionItem: ports.ActionItem{TaskID: f.TaskID, RunID: f.RunID, Generation: f.Generation,
		Type: ports.ActionNoticeFollowThrough, ParentID: f.ParentID, Source: "west", SourceInstance: "member-a",
		Freshness: "current", ID: f.ID, FollowThrough: &f}}
	gap := ControllerGap{ActionItemGap: ports.ActionItemGap{Source: "west", TaskID: f.TaskID, SourceInstance: action.SourceInstance}}
	items := ControllerItems([]ControllerAction{action}, []ControllerGap{gap}, true, start)
	if len(items) != 1 || items[0].FollowThrough != nil || items[0].Wake == nil ||
		items[0].Wake.Stage != "unknown" || items[0].Wake.Source != "unverified_observation" || items[0].Wake.Timing != (controllerTiming{}) {
		t.Fatalf("missing node exposed a claim or delay: %+v", items)
	}
	conflict := action
	conflict.FollowThrough = new(f)
	conflict.FollowThrough.ReadAt = nil
	items = ControllerItems([]ControllerAction{action, conflict}, nil, true, start)
	if len(items) != 1 || items[0].FollowThrough != nil || items[0].Wake == nil || items[0].Wake.Stage != "unknown" {
		t.Fatalf("conflicting reads on the same occurrence gave a handling phase: %+v", items)
	}
	f.Generation = nil
	if w := project(f, "unknown", "unknown"); w.Timing != (controllerTiming{}) || w.Source != "incomplete_binding" {
		t.Fatal("handling evidence crossed an incomplete member binding")
	}
	f.Generation, f.ReadAt = new(ports.Generation(1)), nil
	f.State, f.Current = ports.FollowResolved, false
	if history := project(f, "resolved", "queued"); history.Read != "unknown" || history.NextStep != "none" {
		t.Fatal("resolution inferred a read or invited another action")
	}
}
