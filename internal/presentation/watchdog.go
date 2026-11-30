package presentation

import (
	"encoding/json"
	"math"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// Watchdog exposes duration and alert observations without process identities,
// diff signatures, native session details, or notice delivery payloads.
func Watchdog(row ports.TaskRecord, run *ports.RunRecord, sample *ports.WatchdogSample, alerts []ports.WatchdogAlert, service ports.ObserverReport, now time.Time) map[string]any {
	state, observed := "not_observed", "observer_unavailable"
	var heartbeat any
	if service.Heartbeat != nil {
		heartbeat = unixTime(*service.Heartbeat)
	}
	if service.Current {
		observed = "unknown"
	}
	observation := map[string]any{"state": observed, "current": false, "observer_heartbeat": heartbeat}
	out := map[string]any{"state": state, "observation": observation, "alerts": []map[string]any{}}
	if sample == nil {
		return out
	}
	var detail struct {
		ObserverStarted float64 `json:"observer_started_at"`
		Execution       string  `json:"execution"`
		Interval        float64 `json:"interval_seconds"`
		Unavailable     bool    `json:"sample_unavailable"`
	}
	_ = json.Unmarshal(sample.Detail, &detail)
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(sample.Detail, &raw)
	metrics := map[string]any{"efficiency_assessment": "insufficient_baseline"}
	for _, key := range []string{"wall_seconds", "observed_active_seconds", "observed_wait_seconds", "kernel_execution_seconds", "run_count", "resume_count", "recheck_count", "extra_step_attempts"} {
		var value *float64
		if v, ok := raw[key]; ok && json.Unmarshal(v, &value) == nil {
			metrics[key] = value
		}
	}
	observations := make([]map[string]any, 0, len(alerts))
	active := false
	for _, alert := range alerts {
		active = active || alert.State == "active" || alert.NotificationState == "pending"
		a := map[string]any{"id": alert.ID, "code": alert.Kind, "state": alert.State, "run_id": alert.RunID,
			"first_seen": unixTime(alert.FirstSeenAt), "last_seen": unixTime(alert.LastSeenAt),
			"notification": map[string]any{"state": alert.NotificationState}}
		if alert.ResolvedAt != nil {
			a["resolved_at"] = unixTime(*alert.ResolvedAt)
		}
		observations = append(observations, a)
	}
	state = "observing"
	age := now.Sub(sample.At)
	if sample.At.IsZero() {
		state = "unavailable"
	} else if sample.Revision != row.Revision || (sample.Run == nil) != (run == nil) || run != nil && sample.Run != nil && run.Binding.RunID != sample.Run.RunID {
		state = "awaiting_sample"
	} else if (row.Summary.State == "completed" || row.Summary.State == "stopped") && !active && !detail.Unavailable {
		state = "settled"
	} else if age < 0 || age > max(15*time.Second, 3*time.Duration(detail.Interval*float64(time.Second))) || detail.Unavailable {
		state = "stale"
	}
	sameObserver := service.StartedAt != nil && detail.ObserverStarted != 0 &&
		math.Abs(detail.ObserverStarted-unixTime(*service.StartedAt)) < 0.000001
	current := state == "observing" && service.Current && sameObserver
	if (current || state == "settled") && detail.Execution != "" {
		observation["state"] = detail.Execution
	}
	observation["current"] = current
	observation["sampled_at"] = unixTime(sample.At)
	out["state"], out["alerts"], out["metrics"] = state, observations, metrics
	out["sampled_at"] = unixTime(sample.At)
	out["evidence_complete"] = sample.State == ports.ObservationWitnessed
	if sample.ActivityAt != nil {
		out["last_progress_at"] = unixTime(*sample.ActivityAt)
	}
	return out
}

func unixTime(v time.Time) float64 {
	if v.IsZero() {
		return 0
	}
	return float64(v.UnixNano()) / 1e9
}
