package observer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
)

func reduceAlerts(v ports.WatchdogSample, d sampleDetail, history []ports.WatchdogAlert, findings map[string]bool, baseline bool) []ports.WatchdogAlert {
	id, run := v.Task.ID, runID(v.Run)
	var facts ports.NoticeEvidence
	if json.Unmarshal(d.NoticeEvidence, &facts) != nil {
		facts = ports.NoticeEvidence{}
	}
	signal := ports.SHA256(digest(notice.BlockerSignal(ports.ErrorCode(d.FailureReason), facts), d.Responsible))
	var updates []ports.WatchdogAlert
	retained := make(map[string]bool)
	for _, a := range history {
		if a.State != "active" {
			continue
		}
		if sameID(a.RunID, run) {
			var previous alertDetail
			_ = json.Unmarshal(a.Detail, &previous)
			newBlock := a.Kind == unhandledFailure && previous.Reason != "" &&
				(previous.Reason != d.FailureReason || previous.Signal != "" && previous.Signal != signal)
			if findings[a.Kind] && !newBlock {
				retained[a.Kind] = true
				a.LastSeenAt = v.At
				if a.Kind == unhandledFailure && previous.Version == 1 && previous.Signal == "" && signal != "" {
					previous.Signal = signal
					a.Detail, _ = json.Marshal(previous)
				}
				updates = append(updates, a)
				continue
			}
			if a.Kind == scopeChanged && v.State != ports.ObservationWitnessed ||
				a.Kind == executionUnverified && d.Unverified || a.Kind == ports.WatchdogStalled && !d.StallRecovered {
				continue
			}
			switch a.Kind {
			case executionUnverified, scopeChanged, unhandledFailure, ports.WatchdogStalled, "EXECUTION_FAILURE_RETRY", "REPEATED_NO_PROGRESS", "STAGES_INCOMPLETE":
			default:
				continue
			}
		}
		a.State = "resolved"
		a.LastSeenAt = v.At
		updates = append(updates, a)
	}
	var codes []string
	for code, present := range findings {
		if present && !retained[code] {
			codes = append(codes, code)
		}
	}
	slices.Sort(codes)
	for _, code := range codes {
		metadata := alertDetail{Version: 1, Baseline: baseline, Status: d.Status, Phase: d.Phase, Stage: d.Stage, Owner: d.Owner}
		if code == unhandledFailure {
			metadata.Reason, metadata.Category, metadata.Action = d.FailureReason, d.FailureCategory, "inspect_status"
			metadata.Signal = signal
		}
		if code == ports.WatchdogStalled {
			metadata.Action = "inspect_status"
		}
		detail, _ := json.Marshal(metadata)
		updates = append(updates, ports.WatchdogAlert{ID: "alert-" + digest(id, run, code, v.At.UnixNano())[:32],
			TaskID: id, RunID: run, Kind: code, State: "active", LastSeenAt: v.At, Detail: detail})
	}
	return updates
}

func (o *Observer) syncAlerts(ctx context.Context, row ports.TaskRecord, at time.Time) error {
	id := row.Summary.Task.ID
	sample, alerts, err := o.d.Watchdog.ReadWatchdog(ctx, id)
	if err != nil || sample == nil || !sameSampleTime(sample.At, at) {
		return err
	}
	d := readSampleDetail(sample)
	if row.Stop || d.SampleError || d.Revision != row.Revision {
		return nil
	}
	history, err := o.d.History.NoticeHistory(ctx, id)
	if err != nil {
		return err
	}
	keys := make(map[string]bool, len(history))
	prefix := "failure:" + string(id) + ":"
	legacyFailure := false
	for _, n := range history {
		if n.Kind == ports.NoticeFailure && (!coversFailure(n) || row.Origin.Kind != "codex" || !sameID(n.Target, row.Origin.SessionID)) {
			continue
		}
		keys[n.DedupeKey] = true
		legacyFailure = legacyFailure || n.Kind == ports.NoticeFailure && strings.HasPrefix(n.DedupeKey, prefix) &&
			len(strings.TrimPrefix(n.DedupeKey, prefix)) == 64
	}
	run := runID(sample.Run)
	var currentBlock *ports.InterventionNotice
	var boundBlock bool
	if reader, ok := o.d.Watchdog.(interface {
		Intervention(context.Context, ports.TaskRecord, *ports.RunID) (*ports.InterventionNotice, error)
	}); ok && row.Summary.State == "blocked" {
		currentBlock, err = reader.Intervention(ctx, row, run)
		if err != nil {
			return err
		}
		boundBlock = true
	}
	failure := d.Failure
	checkedFailure := false
	var failureErr error
	for _, a := range alerts {
		key := "watchdog:" + a.ID
		var metadata alertDetail
		if a.State != "active" || !sameID(a.RunID, run) || !sameSampleTime(a.LastSeenAt, sample.At) || a.NoticeID != nil || keys[key] ||
			(a.NotificationState != "" && a.NotificationState != "pending") ||
			json.Unmarshal(a.Detail, &metadata) != nil || metadata.Version != 1 || metadata.Baseline {
			continue
		}
		if row.Summary.State == "blocked" && separateBlockDiagnostic(a.Kind) {
			continue
		}
		if a.Kind == ports.WatchdogStalled && (run == nil || !d.StallReady) {
			continue
		}
		if a.Kind == unhandledFailure && boundBlock {
			if currentBlock == nil || currentBlock.Occurrence != a.ID {
				continue
			}
			if d := currentBlock.Deliveries[0]; d.Destination == "origin_codex" {
				if d.State == ports.NoticeCancelled && d.Reason == ports.NoticeFailureCoalesced {
					continue
				}
				switch d.State {
				case ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown, ports.NoticeMuted:
					continue
				case ports.NoticeUnsupported:
					if d.Reason != "AWAITING_OBSERVER" {
						continue
					}
				}
			}
		} else if a.Kind == unhandledFailure && run != nil {
			if keys[prefix+string(*run)] {
				continue
			}
			if legacyFailure && failure == "" && !checkedFailure {
				failure, failureErr = o.failureFingerprint(ctx, id, *run)
				checkedFailure = true
			}
			if failureErr != nil || failure != "" && keys[prefix+failure] {
				continue
			}
		}
		n := ports.Notification{TaskID: id, Kind: ports.NoticeWatchdog, DedupeKey: key, Repository: row.Summary.Task.Repository,
			Origin: row.Origin, Target: row.Origin.SessionID, State: ports.NoticePending,
			Body: fmt.Sprintf("ATO 任务 %s 监控提示 %s。请用 ato status %s 核对证据与最新状态。", id, a.Kind, id)}
		if a.Kind == ports.WatchdogStalled {
			n.Body = fmt.Sprintf("ATO 任务 %s 的运行 %s 仍存活，长时间无可见进展。请用 ato status %s 核对。", id, *run, id)
		}
		if a.Kind == ports.WatchdogStalled && d.Convergence != nil && d.Convergence.Action == "takeover_requested" {
			n.Body = fmt.Sprintf("ATO 任务 %s 的 Worker 仍存活，候选产物已 %d 分钟没有可确认的进展。已请求收尾，尚未收到交付回执。请检查任务并决定是否接管。", id, d.Convergence.Unchanged/60)
		}
		if a.Kind == unhandledFailure && row.Summary.State == "blocked" && row.Summary.Blocker != nil {
			var facts ports.NoticeEvidence
			if json.Unmarshal(d.NoticeEvidence, &facts) == nil && facts.Reason == *row.Summary.Blocker {
				facts = notice.Normalize(facts)
				// Watchdog samples do not establish an open decision.
				facts.ReviewBudget = false
			} else {
				facts = ports.NoticeEvidence{}
			}
			n.Body = "ATO " + notice.Summary(*row.Summary.Blocker, facts)
			if facts.Worker == "" && d.WorkerActivity != nil && d.WorkerActivity.State == "blocked" &&
				run != nil && d.WorkerActivity.Run == *run {
				n.Body += task.WorkerBlockNotice(d.WorkerActivity.Reason, d.WorkerActivity.Next)
			}
			n.Body += fmt.Sprintf("\n任务 %s · 监控补报。请用 ato status 查看本轮回执。", id)
		}
		if row.Origin.Kind != "codex" || n.Target == nil || !uuid.MatchString(*n.Target) {
			n.Target, n.State = nil, ports.NoticeUnsupported
			n.Reason = new(ports.ErrorCode("NO_ORIGIN_DESTINATION"))
		}
		if e := o.d.Outbox.Enqueue(ctx, n); e != nil {
			err = errUnavailable
		}
	}
	if err == nil && failureErr == nil && o.d.Policy != nil && row.Summary.State == "running" && row.Origin.Kind == "codex" &&
		!retryInProgress(d.Recovery) &&
		row.Summary.Task.ParentID == nil && row.Origin.SessionID != nil && uuid.MatchString(*row.Origin.SessionID) &&
		run != nil && d.Phase == ports.RunRunning && d.StartedAt != nil {
		err = o.sampleProgress(ctx, row, *run, at, d, history)
	}
	if failureErr != nil {
		return failureErr
	}
	if err == nil && o.d.Role == LocalAuthority && row.Summary.Task.Kind == ports.StandaloneTask &&
		row.Origin.Kind == "codex" && o.d.Policy != nil {
		if source, ok := o.d.Outbox.(interface {
			SampleNoticeFollowThrough(context.Context, ports.TaskRecord, time.Time, ports.NotificationPolicy) error
		}); ok {
			p, err := o.d.Policy(ctx, &row.Summary.Task.Repository.Key)
			if err != nil {
				return err
			}
			if p.Enabled && !slices.Contains(p.Muted, row.Summary.Task.Repository.Key) {
				return source.SampleNoticeFollowThrough(ctx, row, at, p)
			}
		}
	}
	return err
}

func (o *Observer) sampleProgress(ctx context.Context, row ports.TaskRecord, run ports.RunID, at time.Time, d sampleDetail, history []ports.Notification) error {
	id, repo := row.Summary.Task.ID, row.Summary.Task.Repository
	policy, err := o.d.Policy(ctx, &repo.Key)
	if err != nil || !policy.ProgressEnabled() || slices.Contains(policy.Muted, repo.Key) {
		return err
	}
	start := time.Unix(0, int64(*d.StartedAt*1e9))
	window := ports.ProgressKey(string(run), start, at, policy.ProgressInterval)
	if window == "" {
		return nil
	}

	var body string
	var milestone, legacy ports.SHA256
	if policy.Mode == ports.NotificationNormal {
		body, milestone, legacy = d.Milestone(id, run, policy.ModeSource == ports.NotificationLegacyDefault)
		if body == "" {
			return nil
		}
	}
	key := ports.NextProgressKey(window, milestone, slices.Values(history), row.Origin.SessionID, legacy)
	if key == "" {
		return nil
	}
	if policy.Mode != ports.NotificationNormal {
		body = progressBody(id, run, start, at, d)
		if reader, ok := o.d.Rows.(ports.HostCheckHandoffTx); ok {
			if h, err := reader.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: id}); err == nil {
				if g := task.HostCheckTaskGuidance(h, row, &run); g != nil && g.Phase != "" {
					task.SetHostContinuationStage(g, d.Stage)
					body += " " + g.Description()
				}
			}
		}
	}
	return o.d.Outbox.Enqueue(ctx, ports.Notification{TaskID: id, Kind: ports.NoticeProgress, DedupeKey: key,
		Target: row.Origin.SessionID, Origin: row.Origin, Repository: repo, Body: body, State: ports.NoticePending})
}

func progressBody(id ports.TaskID, run ports.RunID, start, at time.Time, d sampleDetail) string {
	stage := d.Stage
	if stage == "" {
		stage = "未知"
	}
	attempt := "未知"
	if d.Attempt > 0 {
		attempt = fmt.Sprint(d.Attempt)
	}
	liveness := "未知"
	switch d.Owner {
	case ports.ProcessLive:
		liveness = "存活"
	case ports.ProcessExited, ports.ProcessAbsent, ports.ProcessOther:
		liveness = "已退出"
	}
	body := fmt.Sprintf("ATO 任务 %s 已运行 %d 分钟。运行 %s，第 %s 轮，阶段 %s。活动 %s，执行进程 %s。",
		id, int(at.Sub(start).Minutes()), run, attempt, stage, d.Execution, liveness)
	if d.Stage == "verify" {
		state := "未知"
		if d.Checks != nil && d.Checks.Current != nil && d.Checks.Current.Attempt == ports.Attempt(d.Attempt) {
			state = d.Checks.Current.State
		} else if d.Checks != nil && d.Checks.LastSettled != nil && d.Checks.LastSettled.Attempt == ports.Attempt(d.Attempt) {
			state = "已结算"
		}
		body += "本轮宿主检查 " + state + "。责任方为执行宿主，等待本轮验收回执。"
	}
	if d.Stage == "implement" || d.Stage == "verification_repair" {
		if d.WorkerActivity != nil && d.WorkerActivity.Run == run && d.WorkerActivity.State == "waiting_tool" {
			body += "Worker 有待结束的工具调用。请查看 trace 中的调用事件。"
		} else {
			body += "当前由 worker 处理，等待 worker 提交候选产物。"
		}
	}
	if d.Checks != nil && d.Checks.LastSettled != nil && d.Checks.LastSettled.Result != nil {
		c := d.Checks.LastSettled
		result := "failed"
		if c.Result.Passed {
			result = "passed"
		}
		body += fmt.Sprintf("最近宿主回执为第 %d 轮 %s，事件 %d。", c.Attempt, result, c.Result.Event)
	}
	if d.Owner == ports.ProcessLive {
		body += "当前无需人工操作。"
	} else {
		body += "是否需要人工操作待核实。"
	}
	if d.OutputAt != nil {
		body += fmt.Sprintf("最近一次输出或工具活动在 %s。", time.Unix(0, int64(*d.OutputAt*1e9)).UTC().Format(time.RFC3339))
	}
	return body
}

// Only a routable outbox item or an attempt that may have reached the target
// can suppress another failure delivery path.
func coversFailure(n ports.Notification) bool {
	switch n.State {
	case ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown, ports.NoticeMuted:
		return n.Target != nil && uuid.MatchString(*n.Target)
	default:
		return false
	}
}

// R2 exposes bounded event pages. Search older history only when the legacy
// fingerprint is needed for an otherwise new UNHANDLED_FAILURE notice.
func (o *Observer) failureFingerprint(ctx context.Context, task ports.TaskID, run ports.RunID) (string, error) {
	var cursor ports.EventID
	fingerprint := ""
	for {
		page, err := o.d.Rows.Events(ctx, task, &cursor, 200)
		if err != nil {
			return "", errUnavailable
		}
		for _, e := range page {
			if e.Ref.ID <= cursor {
				return "", errChanged
			}
			cursor = e.Ref.ID
			if e.Ref.RunID != nil && *e.Ref.RunID == run && (e.Kind == "worker_failure_evidence" || e.Kind == "runtime_incident") {
				_, fingerprint = eventFacts([]ports.Event{e}, run, 0)
			}
		}
		if len(page) < 200 {
			return fingerprint, nil
		}
	}
}

func (o *Observer) watchdogNoticeState(ctx context.Context, n ports.Notification, policy ports.NotificationPolicy) (ports.NoticeState, error) {
	if !strings.HasPrefix(n.DedupeKey, "watchdog:") || n.DedupeKey == "watchdog:" {
		return ports.NoticeCancelled, nil
	}
	t, err := o.d.Rows.Task(ctx, n.TaskID)
	if err != nil {
		return ports.NoticePending, err
	}
	if t.Stop {
		return ports.NoticeCancelled, nil
	}
	sample, alerts, err := o.d.Watchdog.ReadWatchdog(ctx, n.TaskID)
	if err != nil || sample == nil {
		return ports.NoticePending, err
	}
	for _, a := range alerts {
		if n.DedupeKey == "watchdog:"+a.ID &&
			(a.State == "resolved" || t.Summary.State == "blocked" && separateBlockDiagnostic(a.Kind)) {
			return ports.NoticeCancelled, nil
		}
	}
	d := readSampleDetail(sample)
	age := time.Since(sample.At)
	if d.SampleError || d.Progress == "" || d.Revision != t.Revision || age < 0 || age > o.freshFor() {
		return ports.NoticePending, nil
	}
	for _, a := range alerts {
		if n.DedupeKey == "watchdog:"+a.ID && a.State == "active" && sameID(a.RunID, runID(sample.Run)) {
			if !sameSampleTime(a.LastSeenAt, sample.At) {
				return ports.NoticePending, nil
			}
			if policy.Mode == ports.NotificationQuiet && a.Kind != unhandledFailure ||
				policy.ModeSource == ports.NotificationLegacyDefault && (a.Kind == ports.WatchdogStalled || a.Kind == "EXECUTION_FAILURE_RETRY" ||
					a.Kind == "REPEATED_NO_PROGRESS" && t.Summary.State == "running") {
				return ports.NoticeMuted, nil
			}
			if a.Kind == ports.WatchdogStalled {
				started := o.Status().StartedAt
				if !d.StallReady || started == nil || d.ObserverStarted != unixSeconds(*started) || age > 2*o.s.Sample {
					return ports.NoticePending, nil
				}
			}
			return ports.NoticeClaimed, nil
		}
	}
	return ports.NoticeCancelled, nil
}

func separateBlockDiagnostic(kind string) bool {
	switch kind {
	case "REPEATED_NO_PROGRESS", "EXECUTION_FAILURE_RETRY", "STAGES_INCOMPLETE":
		return true
	}
	return false
}
