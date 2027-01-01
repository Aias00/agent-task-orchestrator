package presentation

import (
	"encoding/json"
	"regexp"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var statusHistoryCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,79}$`)

// The execution journal knows neither the private destination nor the
// controller receipt. Use only the authorized delivery for the matching run.
func applyControllerIntervention(doc map[string]any, notice *ports.InterventionNotice) {
	if notice == nil || notice.RunID == nil {
		return
	}
	for _, delivery := range notice.Deliveries {
		if delivery.Destination != "origin_codex" || delivery.RouteID != contract.SubmissionRouteID(notice.TaskID) {
			continue
		}
		delete(doc, "delivery")
		delete(doc, "completion_notification")
		delivery.RouteID = ""
		history, _ := doc["run_history"].([]map[string]any)
		for _, run := range history {
			if run["run_id"] == *notice.RunID {
				run["failure_notices"] = []ports.InterventionDelivery{delivery}
			}
		}
		return
	}
}

// The PG snapshot may have been written by Python. Project fixed fields
// again at the public boundary instead of trusting arbitrary event detail.
func mergeHistoryDocument(dst map[string]any, extra map[string]json.RawMessage) {
	if raw, ok := extra["run_history"]; ok {
		var rows []struct {
			Run            ports.RunID                  `json:"run_id"`
			Kind           string                       `json:"kind"`
			Phase          string                       `json:"phase"`
			Outcome        *string                      `json:"outcome"`
			Code           *string                      `json:"error_code"`
			Created        *float64                     `json:"created_at"`
			Owner          *float64                     `json:"owner_at"`
			Worker         *float64                     `json:"first_worker_at"`
			Settled        *float64                     `json:"settled_at"`
			Timeout        *int64                       `json:"timeout_seconds"`
			Source         *string                      `json:"timeout_source"`
			WorkerTimedOut bool                         `json:"worker_timed_out"`
			FailureCause   ports.FailureCause           `json:"failure_cause"`
			FailureNotices []ports.InterventionDelivery `json:"failure_notices"`
			Input          *struct {
				Revision *ports.Revision `json:"revision"`
				Digest   ports.SHA256    `json:"sha256"`
				At       *float64        `json:"at"`
			} `json:"input_snapshot"`
		}
		if json.Unmarshal(raw, &rows) == nil {
			history := make([]map[string]any, 0, len(rows))
			var previousBlocked *float64
			for _, r := range rows {
				previous := previousBlocked
				previousBlocked = nil
				if !contract.ValidID(string(r.Run), "run") {
					continue
				}
				var snapshot any
				if r.Input != nil && r.Input.Revision != nil && *r.Input.Revision >= 0 && contract.ValidSHA(r.Input.Digest) {
					snapshot = map[string]any{"revision": r.Input.Revision, "sha256": r.Input.Digest, "at": r.Input.At}
				}
				row := map[string]any{"run_id": r.Run, "kind": historyToken(&r.Kind, "initial", "resume", "recheck", "host_finalize"),
					"phase": historyToken(&r.Phase, "launching", "running", "settled"), "outcome": historyToken(r.Outcome, "completed", "blocked", "failed", "waiting_input", "stopped", "awaiting_acceptance"),
					"error_code": historyCode(r.Code), "created_at": r.Created, "settled_at": r.Settled, "timeout_seconds": r.Timeout,
					"timeout_source": historyTimeoutSource(r.Source), "worker_timed_out": r.WorkerTimedOut, "input_snapshot": snapshot}
				// A blocked interval can include approval, scheduling or manual
				// intervention. Do not attribute it to a worker or a person.
				if r.Created != nil && *r.Created > 0 && (r.Settled == nil || *r.Settled >= *r.Created) {
					if previous != nil && *previous <= *r.Created {
						row["since_blocked_seconds"] = *r.Created - *previous
					}
					if r.Phase == "settled" && r.Settled != nil {
						row["run_elapsed_seconds"] = *r.Settled - *r.Created
						if r.Outcome != nil && *r.Outcome == "blocked" {
							previousBlocked = r.Settled
						}
					}
					valid := func(at *float64) bool {
						return at != nil && *at >= *r.Created && (r.Settled == nil || *at <= *r.Settled)
					}
					if valid(r.Owner) {
						row["owner_at"] = *r.Owner
						row["time_to_owner_seconds"] = *r.Owner - *r.Created
					}
					if valid(r.Worker) && (r.Owner == nil || valid(r.Owner) && *r.Worker >= *r.Owner) {
						row["first_worker_at"] = *r.Worker
						row["time_to_first_worker_seconds"] = *r.Worker - *r.Created
					}
				}
				if r.FailureCause.Known() {
					row["failure_cause"] = r.FailureCause
				}
				var notices []ports.InterventionDelivery
				for _, n := range r.FailureNotices {
					if n.Destination != "workbench" && n.Destination != "origin_codex" {
						continue
					}
					switch n.State {
					case ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown, ports.NoticeMuted, ports.NoticeCancelled, ports.NoticeUnsupported:
						n.RouteID = ""
						if historyCode(new(string(n.Reason))) == nil {
							n.Reason = ""
						}
						notices = append(notices, n)
					}
				}
				if len(notices) != 0 {
					row["failure_notices"] = notices
				}
				history = append(history, row)
			}
			dst["run_history"] = history
		}
	}
	if raw, ok := extra["execution_uncertainty"]; ok {
		var u *struct {
			Event       *ports.EventID `json:"event_id"`
			Run         *ports.RunID   `json:"run_id"`
			Code        *string        `json:"code"`
			Source      *string        `json:"source"`
			Kind        *string        `json:"dispatch_kind"`
			Execution   *string        `json:"execution"`
			SideEffects *string        `json:"side_effects"`
		}
		if json.Unmarshal(raw, &u) == nil {
			dst["execution_uncertainty"] = nil
			if u != nil {
				if u.Run != nil && !contract.ValidID(string(*u.Run), "run") {
					u.Run = nil
				}
				public := map[string]any{"run_id": u.Run}
				if u.Event != nil && *u.Event > 0 {
					public["event_id"] = u.Event
				}
				for key, value := range map[string]any{
					"code":          historyCode(u.Code),
					"execution":     historyToken(u.Execution, "none", "unknown"),
					"side_effects":  historyToken(u.SideEffects, "none", "unknown"),
					"dispatch_kind": historyToken(u.Kind, "worker_dispatch_open", "verification_dispatch_open", "worker_failure_evidence"),
					"source":        historyToken(u.Source, "legacy_worker_start", "stderr", "stdout_diagnostic", "terminal_error", "adapter", "worker", "verify", "review", "reviewer", "recheck", "host_checks"),
				} {
					if value != nil {
						public[key] = value
					}
				}
				dst["execution_uncertainty"] = public
			}
		}
	}
	if raw, ok := extra["repeated_worker_timeout"]; ok {
		var r *struct {
			Count   int         `json:"count"`
			Timeout *int64      `json:"timeout_seconds"`
			Source  *string     `json:"timeout_source"`
			Sources []*string   `json:"timeout_sources"`
			First   ports.RunID `json:"first_run_id"`
			Last    ports.RunID `json:"last_run_id"`
		}
		if json.Unmarshal(raw, &r) == nil {
			dst["repeated_worker_timeout"] = nil
			if r != nil && r.Count >= 2 && r.Timeout != nil && contract.ValidID(string(r.First), "run") && contract.ValidID(string(r.Last), "run") {
				sources := make([]any, 0, len(r.Sources))
				for _, s := range r.Sources {
					sources = append(sources, historyTimeoutSource(s))
				}
				dst["repeated_worker_timeout"] = map[string]any{"count": r.Count, "timeout_seconds": r.Timeout,
					"timeout_source": historyTimeoutSource(r.Source), "timeout_sources": sources, "first_run_id": r.First, "last_run_id": r.Last}
				if id, ok := dst["task_id"].(string); ok && contract.ValidID(id, "task") {
					dst["repeated_worker_timeout"].(map[string]any)["next_step"] = "Inspect the historical timeout evidence before using `ato resume " + id + "`."
				}
			}
		}
	}
}

func historyToken(s *string, allowed ...string) any {
	if s != nil && slices.Contains(allowed, *s) {
		return *s
	}
	return nil
}

func historyCode(s *string) any {
	if s != nil && statusHistoryCode.MatchString(*s) {
		return *s
	}
	return nil
}

func historyTimeoutSource(s *string) any {
	return historyToken(s, "spec", "default", "resume_override", "legacy", "not_applicable")
}
