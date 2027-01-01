package task

import (
	"cmp"
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// WorkerProtocolSummary reduces a bounded ledger window for one run and attempt.
// Callers supply process witnesses for the same run.
func WorkerProtocolSummary(row ports.TaskRecord, run ports.RunRecord, attempt ports.Attempt, events []ports.Event,
	owner, child ports.ProcessDisposition, output *time.Time, now time.Time, interval time.Duration,
) *ports.WorkerActivitySummary {
	if row.Summary.Task.ID != run.Binding.Task.ID || run.Binding.RunID == "" {
		return nil
	}
	s := &ports.WorkerActivitySummary{Run: run.Binding.RunID, Attempt: attempt, Coverage: "unavailable",
		State: "unknown", Basis: "insufficient_evidence", Next: "inspect_trace"}
	activity := reduceWorkerProtocol(run, attempt, events, now)
	if processGone(child) {
		activity.closed = true
	}
	s.Recent, s.Coverage = activity.recent, activity.coverage()
	switch {
	case run.State == ports.RunSettled && row.Summary.State == "waiting_input" && !row.Stop && run.Outcome != nil && *run.Outcome == "waiting_input":
		s.State, s.Basis, s.Next = "waiting_human", "run_settlement", "answer_task_question"
		s.WaitFor = "task_question"
	case run.State == ports.RunSettled && row.Summary.State == "blocked" && !row.Stop && row.Summary.Blocker != nil &&
		run.Reason != nil && *run.Reason == *row.Summary.Blocker:
		s.State, s.Basis, s.Next = "blocked", "run_settlement", "inspect_status"
		s.Reason, s.Next = WorkerBlockGuidance(*run.Reason)
	case run.State == ports.RunSettled || processGone(child) || (activity.closed && activity.open):
		s.State, s.Basis, s.Next = "exited", "process_exit", "inspect_status"
		if run.State == ports.RunSettled {
			s.Basis = "run_settlement"
		} else if !processGone(child) {
			s.Basis = "worker_finished"
		}
	case run.State != ports.RunRunning || owner != ports.ProcessLive || row.Stop:
	case s.Coverage == "partial":
		s.Basis = "activity_gap"
	case child == ports.ProcessLive:
		if activity.open && !activity.ended {
			if activity.waiting != nil && now.Sub(activity.waiting.At) > max(2*interval, 30*time.Second) {
				s.Basis, s.Coverage = "tool_end_unobserved", "partial"
				break
			}
			s.Pending = &activity.pending
			if activity.waiting != nil {
				s.State, s.Basis, s.Next = "waiting_tool", "provider_item", "inspect_trace"
				s.WaitFor, s.Waiting = "provider_tool", activity.waiting
				break
			}
		}
		if s.Recent != nil && now.Sub(s.Recent.At) <= interval {
			s.State, s.Basis, s.Next = "active", "provider_item", "observe"
		} else if output != nil && !output.After(now) && now.Sub(*output) <= interval {
			s.State, s.Basis, s.Next = "active", "worker_output", "observe"
		} else {
			s.State, s.Basis, s.Next = "live_quiet", "worker_process", "observe"
		}
	}
	return s
}

func processGone(p ports.ProcessDisposition) bool {
	return p == ports.ProcessExited || p == ports.ProcessAbsent || p == ports.ProcessOther
}

type protocolWindow struct {
	dispatch      ports.EventID
	source        ports.InstanceID
	stream        string
	prefixMissing bool
	seq           int
	open          bool
	ended         bool
	gap           bool
	closed        bool
	recent        *ports.WorkerActivityEvidence
	waiting       *ports.WorkerActivityEvidence
	pending       int
	calls         map[string]*ports.WorkerActivityEvidence
}

func (w protocolWindow) coverage() string {
	switch {
	case w.prefixMissing || w.gap || (w.ended || w.closed) && w.pending != 0 || w.closed && w.open && !w.ended:
		return "partial"
	case w.ended:
		return "complete"
	case w.open:
		return "open"
	default:
		return "unavailable"
	}
}

func reduceWorkerProtocol(run ports.RunRecord, attempt ports.Attempt, events []ports.Event, now time.Time) protocolWindow {
	window := protocolWindow{}
	if attempt < 1 {
		return window
	}
	events = slices.Clone(events)
	slices.SortStableFunc(events, func(a, b ports.Event) int { return cmp.Compare(a.Ref.ID, b.Ref.ID) })
	var last ports.EventID
	for _, event := range events {
		ref := event.Ref
		if ref.TaskID != run.Binding.Task.ID || ref.RunID == nil || *ref.RunID != run.Binding.RunID ||
			ref.ID <= last || event.OccurredAt.IsZero() || event.OccurredAt.After(now) {
			continue
		}
		last = ref.ID
		switch event.Kind {
		case "worker_started", "worker_finished":
			var boundary struct {
				Attempt  ports.Attempt `json:"attempt"`
				Dispatch ports.EventID `json:"dispatch_id"`
			}
			if json.Unmarshal(event.Detail, &boundary) != nil || boundary.Attempt != attempt ||
				boundary.Dispatch < 1 || boundary.Dispatch >= ref.ID || boundary.Dispatch < window.dispatch {
				continue
			}
			if boundary.Dispatch > window.dispatch {
				window = protocolWindow{dispatch: boundary.Dispatch, source: ref.SourceInstance}
			}
			if window.source == ref.SourceInstance && event.Kind == "worker_finished" {
				window.closed = true
			}
		case ports.WorkerProtocolActivityEvent:
			fact := ports.DecodeWorkerProtocolActivity(event.Detail)
			if fact == nil || fact.Attempt != attempt || fact.Dispatch < window.dispatch || fact.Dispatch >= ref.ID {
				continue
			}
			if fact.Dispatch > window.dispatch {
				window = protocolWindow{dispatch: fact.Dispatch, source: ref.SourceInstance}
			}
			window.apply(event, *fact)
		}
	}
	for _, call := range window.calls {
		if call.Fact.Phase == "started" || call.Fact.Phase == "waiting" {
			window.pending++
			if window.waiting == nil || call.Event > window.waiting.Event {
				window.waiting = call
			}
		}
	}
	// A known run or child exit invalidates any open-ended wait.
	if run.State == ports.RunSettled {
		window.closed = true
	}
	return window
}

func (w *protocolWindow) apply(event ports.Event, fact ports.WorkerProtocolActivity) {
	if event.Ref.SourceInstance != w.source || w.closed {
		return
	}
	// Only a truncated prefix can be repaired by an adapter idle boundary.
	// A hole observed inside this window remains partial.
	if w.seq == 0 && fact.Sequence > 1 && !w.open {
		w.seq, w.prefixMissing = fact.Sequence-1, true
	}
	if w.stream == "" {
		w.stream = fact.Stream
	}
	if fact.Stream != w.stream || fact.Sequence != w.seq+1 {
		w.gap = true
		if fact.Stream != w.stream || fact.Sequence <= w.seq {
			return
		}
	}
	w.seq = fact.Sequence
	if w.prefixMissing && fact.IdleBoundary && !w.ended {
		w.prefixMissing, w.open = false, true
		w.calls = nil
	}
	switch fact.Phase {
	case "stream_started":
		w.open = true
	case "stream_ended":
		w.ended = true
	case "gap":
		w.gap = true
	default:
		if w.ended {
			w.gap = true
			return
		}
		if w.calls == nil {
			w.calls = make(map[string]*ports.WorkerActivityEvidence)
		}
		prior := w.calls[fact.Call]
		if prior != nil {
			switch prior.Fact.Phase {
			case "started", "waiting":
				if fact.Phase == "started" || fact.Phase == "waiting" {
					return
				}
			default:
				// A completion observed before a purported start cannot reopen a call.
				if prior.Fact.Phase != fact.Phase {
					w.gap = true
				}
				return
			}
		}
		if fact.Phase == "unknown" {
			w.gap = true
		}
		w.recent = &ports.WorkerActivityEvidence{Event: event.Ref.ID, At: event.OccurredAt, Fact: fact}
		w.calls[fact.Call] = w.recent
	}
}

// WorkerBlockGuidance translates settled, typed reasons to public values.
func WorkerBlockGuidance(code ports.ErrorCode) (reason, next string) {
	switch code {
	case "WORKER_BLOCKED", ports.ErrLandingRepairBlocked:
		return "worker_reported_blocker", "inspect_worker_blocker"
	case "AUTH_BLOCKED":
		return "provider_auth_required", "inspect_provider_access"
	case ports.ErrProviderQuota:
		return "provider_quota", "inspect_provider_quota"
	case ports.ErrUnsupportedCapability, ports.ErrCodexAppUnsupported:
		return "capability_unavailable", "inspect_worker_environment"
	case ports.ErrExecutionUnknown, ports.ErrInputDeliveryUnknown:
		return "execution_unverified", "inspect_trace"
	default:
		return "task_blocked", "inspect_status"
	}
}

// WorkerBlockNotice is shared by the terminal and watchdog summaries.
func WorkerBlockNotice(reason, next string) string {
	switch {
	case reason == "worker_reported_blocker" && next == "inspect_worker_blocker":
		return " Worker 已报告阻塞。请核对 worker 阻塞回执和缺失条件。"
	case reason == "provider_auth_required" && next == "inspect_provider_access":
		return " Provider 需要认证。请核对执行节点的 provider 访问状态。"
	case reason == "provider_quota" && next == "inspect_provider_quota":
		return " Provider 已报告配额限制。请核对配额状态。"
	case reason == "capability_unavailable" && next == "inspect_worker_environment":
		return " 执行能力不可用。请核对 worker 环境证据。"
	case reason == "execution_unverified" && next == "inspect_trace":
		return " 执行结果尚待核实。请查看 trace 中的派发、工具和输入回执。"
	default:
		return ""
	}
}
