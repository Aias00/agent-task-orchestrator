package presentation

import (
	"encoding/json"
	"math"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Watchdog projects both the historical nested observation and the Go flat record.
func Watchdog(row ports.TaskRecord, run *ports.RunRecord, sample *ports.WatchdogSample, alerts []ports.WatchdogAlert, service ports.ObserverReport, now time.Time) map[string]any {
	state, observed := "not_observed", "observer_unavailable"
	if service.Current {
		observed = "unknown"
	}
	observation := map[string]any{"state": observed, "current": false, "observer_heartbeat": publicTime(service.Heartbeat)}
	out := map[string]any{"state": state, "observation": observation, "alerts": []map[string]any{}}
	if sample == nil {
		return out
	}
	raw := publicObject(sample.Detail)
	legacy := publicObject(raw["observation"])
	last := watchdogObservation(raw, legacy, sample)
	metrics := map[string]any{"efficiency_assessment": "insufficient_baseline"}
	for _, key := range []string{"wall_seconds", "observed_active_seconds", "observed_wait_seconds", "kernel_execution_seconds"} {
		var value *float64
		metrics[key] = nil
		if json.Unmarshal(raw[key], &value) == nil && value != nil && *value >= 0 {
			metrics[key] = *value
		}
	}
	for _, key := range []string{"run_count", "resume_count", "recheck_count", "extra_step_attempts"} {
		var value *int64
		metrics[key] = nil
		if json.Unmarshal(raw[key], &value) == nil && value != nil && *value >= 0 {
			metrics[key] = *value
		}
	}
	observations := make([]map[string]any, 0, len(alerts))
	active := false
	for _, alert := range alerts {
		active = active || alert.State == "active" || alert.NotificationState == "pending"
		observations = append(observations, map[string]any{
			"id": alert.ID, "code": alert.Kind, "state": alert.State, "run_id": alert.RunID,
			"first_seen": publicTime(&alert.FirstSeenAt), "last_seen": publicTime(&alert.LastSeenAt),
			"resolved_at": publicTime(alert.ResolvedAt), "evidence": watchdogAlertEvidence(alert),
			"notification": map[string]any{"state": watchdogNotificationState(alert), "error": notificationError(alert)},
		})
	}
	sampleError := watchdogError(raw["sample_error"], "SAMPLE_UNAVAILABLE", "SAMPLE_START_FAILED", "SAMPLE_FAILED", "MONITOR_RECORD_UNAVAILABLE")
	if sampleError == nil && (boolField(sample.Detail, "sample_unavailable") || sample.State == ports.ObservationUnavailable && raw["diff_error"] == nil) {
		sampleError = "SAMPLE_UNAVAILABLE"
	}
	diffError := watchdogError(raw["diff_error"], "DIFF_UNAVAILABLE")
	state = "observing"
	age := now.Sub(sample.At).Seconds()
	interval, _ := last["interval_seconds"].(float64)
	matches := sample.Task.ID == row.Summary.Task.ID && !boolField(sample.Detail, "revision_unavailable") && sample.Revision == row.Revision &&
		sameGeneration(row.Summary.Task.Generation, sample.Task.Generation) && (sample.Run == nil) == (run == nil)
	if matches && run != nil {
		matches = matchesProgressRun(run, sample.Task.ID, &sample.Run.RunID, sample.Run.Task.Generation) &&
			(run.StartedAt == nil || !sample.At.Before(*run.StartedAt))
	}
	status := stringField(sample.Detail, "status")
	if sample.At.IsZero() {
		state = "unavailable"
	} else if !matches {
		state = "awaiting_sample"
	} else if watchdogTerminal(row.Summary.State) && ports.TaskState(status) == row.Summary.State && !active && sampleError == nil {
		state = "settled"
	} else if age < 0 || age > math.Max(180, 3*interval) || sampleError != nil {
		state = "stale"
	}
	started, _ := last["observer_started_at"].(float64)
	current := state == "observing" && service.Current && service.StartedAt != nil && started > 0 &&
		math.Abs(started-unixTime(*service.StartedAt)) < 0.000001
	if current || state == "settled" {
		if last["state"] != nil {
			observation["state"] = last["state"]
		}
	}
	if matches && run != nil &&
		(current || run.State == ports.RunSettled && sampleError == nil && ports.TaskState(status) == row.Summary.State) {
		if activity := boundWorkerActivity(raw["worker_activity"], run, sample.At); activity != nil {
			observation["worker_activity"] = workerActivityFields(activity)
		}
	}
	observation["current"] = current
	observation["sampled_at"] = publicTime(&sample.At)
	observation["heartbeat_fresh_seconds"] = 15
	observation["last_sample"] = nil
	if len(last) != 0 {
		observation["last_sample"] = last
	}
	out["state"], out["alerts"], out["metrics"] = state, observations, metrics
	out["sampled_at"] = publicTime(&sample.At)
	out["evidence_complete"] = sample.State == ports.ObservationWitnessed
	out["sample_error"], out["diff_error"] = sampleError, diffError
	out["last_progress_at"] = nil
	if at := sample.ActivityAt; matches && at != nil && !at.After(sample.At) &&
		(run == nil || run.StartedAt == nil || !at.Before(*run.StartedAt)) {
		out["last_progress_at"] = publicTime(at)
	}
	return out
}

func watchdogTerminal(state ports.TaskState) bool { return state == "completed" || state == "stopped" }

func sameGeneration(a, b *ports.Generation) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func watchdogObservation(raw, legacy map[string]json.RawMessage, sample *ports.WatchdogSample) map[string]any {
	out := map[string]any{}
	if len(legacy) == 0 && raw["execution"] == nil {
		return out
	}
	for _, key := range []string{"phase", "stage", "step", "responsible", "started_at", "output_or_tool_at", "observer_started_at", "interval_seconds", "execution_verified"} {
		value := legacy[key]
		if value == nil {
			value = raw[key]
		}
		var scalar any
		if json.Unmarshal(value, &scalar) == nil {
			switch scalar.(type) {
			case nil, string, bool, float64:
				out[key] = scalar
			}
		}
	}
	for _, key := range []string{"phase", "stage", "step", "responsible", "started_at", "output_or_tool_at", "observer_started_at", "native_turn"} {
		if _, ok := out[key]; !ok {
			out[key] = nil
		}
	}
	for key, flat := range map[string]string{"owner": "owner_disposition", "child": "child_disposition", "acpx_bridge": "bridge_disposition", "acpx_peer": ""} {
		witness := publicObject(legacy[key])
		disposition := coalesce(stringValue(witness["disposition"]), stringValue(raw[flat]))
		out[key] = nil
		switch disposition {
		case "live", "absent", "reused", "exited", "unknown", "other":
			out[key] = map[string]string{"disposition": disposition}
		}
	}
	turn := publicObject(legacy["native_turn"])
	turnState := stringValue(turn["state"])
	if turnState == "started" || turnState == "terminal" {
		var at *float64
		_ = json.Unmarshal(turn["at"], &at)
		out["native_turn"] = map[string]any{"state": turnState, "at": at}
	} else {
		switch stringValue(raw["native_turn"]) {
		case "native_turn_started":
			out["native_turn"] = map[string]any{"state": "started", "at": nil}
		case "native_turn_terminal":
			out["native_turn"] = map[string]any{"state": "terminal", "at": nil}
		}
	}
	out["run_id"] = nil
	if sample.Run != nil {
		out["run_id"] = sample.Run.RunID
	}
	state := legacy["state"]
	if state == nil {
		state = raw["execution"]
	}
	switch stringValue(state) {
	case "active", "progressing", "quiet", "exited":
		out["state"] = stringValue(state)
	case "settled": // Older Go snapshots.
		out["state"] = "exited"
	default:
		out["state"] = "unknown"
	}
	if _, ok := out["execution_verified"]; !ok {
		out["execution_verified"] = out["state"] != "unknown" && !boolField(sample.Detail, "execution_unverified")
	}
	return out
}

func watchdogAlertEvidence(alert ports.WatchdogAlert) map[string]any {
	raw := publicObject(alert.Detail)
	out := map[string]any{}
	// Evidence from older versions can contain process witnesses or diagnostic
	// text. Only public scalar facts and stage identifiers are copied.
	for _, key := range []string{"reason", "category", "next_action", "state", "phase", "status", "stage", "complete", "streak", "execution_failures"} {
		var value any
		if json.Unmarshal(raw[key], &value) == nil {
			switch value.(type) {
			case nil, string, bool, float64:
				out[key] = value
			}
		}
	}
	var remaining []string
	if json.Unmarshal(raw["remaining_stage_ids"], &remaining) == nil {
		out["remaining_stage_ids"] = remaining
	}
	return out
}

func watchdogNotificationState(alert ports.WatchdogAlert) string {
	if alert.NoticeID == nil && (alert.NotificationState == "" || alert.NotificationState == "pending") {
		if boolField(alert.Detail, "baseline_only") {
			return "baseline_only"
		}
		return string(ports.NoticeUnqueued)
	}
	return alert.NotificationState
}

// publicWatchdog rechecks optional worker_activity fields and projects the
// selected intervention delivery receipt in a single JSON round-trip.
func publicWatchdog(raw json.RawMessage, run *ports.RunRecord, notice *ports.InterventionNotice) json.RawMessage {
	view := publicObject(raw)
	if view == nil {
		return raw
	}
	changed := false
	if observation := publicObject(view["observation"]); observation["worker_activity"] != nil {
		activity := observation["worker_activity"]
		delete(observation, "worker_activity")
		var sampled float64
		if run != nil && json.Unmarshal(observation["sampled_at"], &sampled) == nil && sampled > 0 {
			at := record.Time(sampled).Add(time.Microsecond) // The wire timestamp is fractional Unix time.
			if safe := boundWorkerActivity(activity, run, at); safe != nil {
				observation["worker_activity"], _ = json.Marshal(safe)
			}
		}
		view["observation"], _ = json.Marshal(observation)
		changed = true
	}
	if notice != nil && notice.Occurrence != "" && len(notice.Deliveries) > 0 {
		var alerts []map[string]any
		if json.Unmarshal(view["alerts"], &alerts) == nil {
			d := notice.Deliveries[0]
			// An explicitly routed delivery has its own destination. Prefer it in
			// the single-alert summary only when native delivery was unavailable.
			if d.State == ports.NoticeUnsupported || d.State == ports.NoticeCancelled || d.State == ports.NoticeUnqueued {
				for _, delivery := range notice.Deliveries[1:] {
					switch delivery.State {
					case ports.NoticeSent, ports.NoticeUnknown, ports.NoticePending, ports.NoticeMuted, ports.NoticeAvailable:
						d = delivery
					}
					if d.State == ports.NoticeSent {
						break
					}
				}
			}
			for _, alert := range alerts {
				if alert["id"] == notice.Occurrence {
					alert["notification"] = map[string]any{"state": d.State, "error": d.Reason, "destination": d.Destination,
						"updated_at": d.At, "route_id": d.RouteID}
					view["alerts"], _ = json.Marshal(alerts)
					changed = true
					break
				}
			}
		}
	}
	if !changed {
		return raw
	}
	if projected, err := json.Marshal(view); err == nil {
		return projected
	}
	return raw
}

func notificationError(alert ports.WatchdogAlert) any {
	if alert.NotificationError == nil {
		return nil
	}
	switch *alert.NotificationError {
	case ports.TaskFailureMuted, "DELIVERY_UNCONFIRMED", "LEGACY_DELIVERY_UNCONFIRMED", "TASK_NOT_FOUND", "PARENT_TASK_NOT_COMPLETED", "QUESTION_NOT_OPEN":
		return *alert.NotificationError
	}
	if alert.NotificationState == "unknown" {
		return "DELIVERY_UNCONFIRMED"
	}
	return "DELIVERY_FAILED"
}

func watchdogError(raw json.RawMessage, fallback string, allowed ...string) any {
	value := stringValue(raw)
	switch value {
	case "":
		return nil
	case fallback:
		return value
	}
	for _, code := range allowed {
		if value == code {
			return code
		}
	}
	return fallback
}

func stringValue(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

func publicObject(raw json.RawMessage) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}

func publicTime(v *time.Time) any {
	if v == nil || v.IsZero() {
		return nil
	}
	return unixTime(*v)
}

func unixTime(v time.Time) float64 {
	return float64(v.Unix()) + float64(v.Nanosecond())/1e9
}
