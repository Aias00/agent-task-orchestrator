package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// RunEvalCheckSample describes one run's first-pass check eligibility.
type RunEvalCheckSample struct {
	RunKind        ports.RunKind
	EnteredChecks  bool
	AllPassed      *bool
}

// RunEvalReworkInput captures one verification/review round for adjacent
// rework-progression comparison.
type RunEvalReworkInput struct {
	Round          int
	FailedCriteria []string
	ReceiptIDs     []string
	Findings       []ports.Finding
}

// MergeEvalIntervals computes exact wall-clock elapsed time (union of valid
// intervals) and branch-cumulative time (sum of valid intervals), separating
// per-category cumulative durations and counting intervals with missing bounds.
func MergeEvalIntervals(intervals []ports.RunEvalInterval) ports.RunEvalTiming {
	out := ports.RunEvalTiming{ByCategorySeconds: map[string]float64{}}
	type span struct {
		start time.Time
		end   time.Time
	}
	var valid []span
	for _, iv := range intervals {
		if iv.StartAt == nil || iv.EndAt == nil || iv.EndAt.Before(*iv.StartAt) {
			out.MissingIntervals++
			continue
		}
		dur := iv.EndAt.Sub(*iv.StartAt).Seconds()
		out.BranchCumulativeSeconds += dur
		cat := iv.Category
		if cat == "" {
			cat = "unknown"
		}
		out.ByCategorySeconds[cat] += dur
		valid = append(valid, span{start: *iv.StartAt, end: *iv.EndAt})
	}
	if len(valid) > 0 {
		slices.SortFunc(valid, func(a, b span) int {
			if c := a.start.Compare(b.start); c != 0 {
				return c
			}
			return a.end.Compare(b.end)
		})
		curStart, curEnd := valid[0].start, valid[0].end
		for _, s := range valid[1:] {
			if !s.start.After(curEnd) {
				if s.end.After(curEnd) {
					curEnd = s.end
				}
			} else {
				out.WallClockSeconds += curEnd.Sub(curStart).Seconds()
				curStart, curEnd = s.start, s.end
			}
		}
		out.WallClockSeconds += curEnd.Sub(curStart).Seconds()
	}
	bestDur := 0.0
	for _, cat := range slices.Sorted(func(yield func(string) bool) {
		for k := range out.ByCategorySeconds {
			if !yield(k) {
				return
			}
		}
	}) {
		if d := out.ByCategorySeconds[cat]; d > bestDur {
			bestDur = d
			out.PrimaryWaitCategory = cat
		}
	}
	return out
}

// EvaluateFirstPass calculates first-pass host-check pass rate using only
// initial implementation runs with an explicit host check conclusion.
func EvaluateFirstPass(samples []RunEvalCheckSample) ports.RunEvalFirstPass {
	var out ports.RunEvalFirstPass
	for _, s := range samples {
		if s.RunKind == ports.RunRecheck {
			out.RecheckOnly++
			continue
		}
		if s.RunKind != "" && s.RunKind != ports.RunInitial {
			continue
		}
		if !s.EnteredChecks {
			out.NotEnteredChecks++
			continue
		}
		if s.AllPassed == nil {
			out.UnknownConclusion++
			continue
		}
		out.EvaluatedRuns++
		if *s.AllPassed {
			out.PassedFirstPass++
		}
	}
	if out.EvaluatedRuns > 0 {
		rate := float64(out.PassedFirstPass) / float64(out.EvaluatedRuns)
		out.PassRate = &rate
	}
	return out
}

// EvaluateReworkProgression compares adjacent rounds by failed criteria and
// normalized blocker fingerprints (flagging repeats without auto-closing).
func EvaluateReworkProgression(rounds []RunEvalReworkInput) []ports.RunEvalReworkProgress {
	if len(rounds) == 0 {
		return nil
	}
	sorted := slices.Clone(rounds)
	slices.SortFunc(sorted, func(a, b RunEvalReworkInput) int {
		return cmp.Compare(a.Round, b.Round)
	})
	out := make([]ports.RunEvalReworkProgress, 0, len(sorted))
	var prevCriteria map[string]bool
	var prevBlockers map[string]string
	prevRound := 0
	for _, r := range sorted {
		currCriteria := map[string]bool{}
		failed := slices.Clone(r.FailedCriteria)
		slices.Sort(failed)
		failed = slices.Compact(failed)
		for _, id := range failed {
			currCriteria[id] = true
		}

		blocking, advisory := contract.PartitionFindings(r.Findings)
		currBlockers := map[string]string{}
		for _, f := range blocking {
			fp := normalizeBlockerKey(f)
			currBlockers[fp] = f.Title
		}

		entry := ports.RunEvalReworkProgress{
			Round:            r.Round,
			PreviousRound:    prevRound,
			FailedCriteria:   failed,
			BlockingFindings: len(blocking),
			AdvisoryFindings: len(advisory),
			ReceiptIDs:       slices.Clone(r.ReceiptIDs),
		}
		if prevRound > 0 {
			for id := range prevCriteria {
				if !currCriteria[id] {
					entry.ResolvedCriteria = append(entry.ResolvedCriteria, id)
				}
			}
			for id := range currCriteria {
				if !prevCriteria[id] {
					entry.NewCriteria = append(entry.NewCriteria, id)
				}
			}
			slices.Sort(entry.ResolvedCriteria)
			slices.Sort(entry.NewCriteria)

			for fp := range prevBlockers {
				if _, still := currBlockers[fp]; !still {
					entry.ResolvedBlockers++
				}
			}
			for fp, title := range currBlockers {
				if _, existed := prevBlockers[fp]; existed {
					entry.PossibleRepeatBlockers = append(entry.PossibleRepeatBlockers, title)
				} else {
					entry.NewBlockers = append(entry.NewBlockers, title)
				}
			}
			slices.Sort(entry.PossibleRepeatBlockers)
			slices.Sort(entry.NewBlockers)
		}
		out = append(out, entry)
		prevCriteria, prevBlockers, prevRound = currCriteria, currBlockers, r.Round
	}
	return out
}

func normalizeBlockerKey(f ports.Finding) string {
	return strings.TrimSpace(f.File) + "|" + strings.TrimSpace(f.Category) + "|" + strings.ToLower(strings.Join(strings.Fields(f.Title), " "))
}

// DeduplicateToolCalls counts unique tool invocations across protocol activity
// events so paired started + completed/failed events count once.
func DeduplicateToolCalls(events []ports.Event) int {
	type callKey struct {
		run      ports.RunID
		attempt  ports.Attempt
		dispatch ports.EventID
		stream   string
		call     string
	}
	seen := map[callKey]bool{}
	for _, e := range events {
		if e.Kind != "worker_protocol_activity" {
			continue
		}
		var d struct {
			Attempt  ports.Attempt `json:"attempt"`
			Dispatch ports.EventID `json:"dispatch_id"`
			Stream   string        `json:"stream"`
			Phase    string        `json:"phase"`
			Call     string        `json:"call"`
		}
		if json.Unmarshal(e.Detail, &d) != nil || d.Call == "" {
			continue
		}
		switch d.Phase {
		case "started", "waiting", "completed", "failed":
			var run ports.RunID
			if e.Ref.RunID != nil {
				run = *e.Ref.RunID
			}
			seen[callKey{run: run, attempt: d.Attempt, dispatch: d.Dispatch, stream: d.Stream, call: d.Call}] = true
		}
	}
	return len(seen)
}

// EvaluateInterventionSamples computes missed-alert and false-wakeup rates on
// human-labeled samples without marking unlabeled events as correct or counting
// necessary alerts to distinct destinations as duplicates.
func EvaluateInterventionSamples(samples []ports.RunEvalInterventionLabel) ports.RunEvalInterventionQuality {
	var out ports.RunEvalInterventionQuality
	type destKey struct {
		occurrence  string
		destination string
	}
	seenDeliveries := map[destKey]int{}
	for _, s := range samples {
		if s.Selected && s.DeliveryFailed {
			out.SelectedButDeliveryFailed++
		}
		if s.WrongReply {
			out.WrongReplyContent++
		}
		if s.Delivered && s.OccurrenceID != "" && s.Destination != "" {
			k := destKey{occurrence: s.OccurrenceID, destination: s.Destination}
			attempts := max(1, s.DeliveryAttempts)
			seenDeliveries[k] += attempts
		}
		switch s.Expected {
		case "alert":
			out.ShouldAlertTotal++
			if !s.Selected {
				out.MissedAlerts++
			}
		case "quiet":
			out.ShouldQuietTotal++
			if s.Selected {
				out.FalseWakeups++
			}
		default:
			out.UnlabeledCount++
		}
	}
	for _, count := range seenDeliveries {
		if count > 1 {
			out.DuplicateDeliveries += count - 1
		}
	}
	if out.ShouldAlertTotal > 0 {
		rate := float64(out.MissedAlerts) / float64(out.ShouldAlertTotal)
		out.MissedAlertRate = &rate
	}
	if out.ShouldQuietTotal > 0 {
		rate := float64(out.FalseWakeups) / float64(out.ShouldQuietTotal)
		out.FalseWakeupRate = &rate
	}
	return out
}

// ReadRunEval projects a strictly read-only execution review summary for one
// task/run directly from stored events, questions, checks, and context facts.
func ReadRunEval(
	ctx context.Context,
	rows ports.TaskRows,
	material ports.TaskMaterialTx,
	task ports.TaskRecord,
	run *ports.RunRecord,
	questions []ports.Question,
	checks []ports.CheckReceipt,
) (ports.RunEvalReport, error) {
	out := ports.RunEvalReport{
		TaskID:     task.Summary.Task.ID,
		Generation: task.Summary.Task.Generation,
	}
	if run == nil {
		out.Timing = MergeEvalIntervals(nil)
		return out, nil
	}
	runID := run.Binding.RunID
	out.RunID = &runID

	var events []ports.Event
	seenEvents := map[ports.EventID]bool{}
	var after *ports.EventID
	for {
		call, cancel := short(ctx)
		page, err := rows.Events(call, task.Summary.Task.ID, after, 200)
		cancel()
		if err != nil {
			return out, err
		}
		for _, e := range page {
			if e.Ref.ID != 0 {
				if seenEvents[e.Ref.ID] {
					continue
				}
				seenEvents[e.Ref.ID] = true
			}
			events = append(events, e)
		}
		if len(page) < 200 {
			break
		}
		last := page[len(page)-1].Ref.ID
		after = &last
	}

	var intervals []ports.RunEvalInterval
	workerOpen := map[ports.EventID]time.Time{}
	checkOpen := map[ports.EventID]time.Time{}
	notices := map[string]*ports.RunEvalNotificationTimeline{}
	var noticeOrder []string
	ensureNotice := func(id string) *ports.RunEvalNotificationTimeline {
		if n, ok := notices[id]; ok {
			return n
		}
		n := &ports.RunEvalNotificationTimeline{NoticeID: id}
		notices[id] = n
		noticeOrder = append(noticeOrder, id)
		return n
	}

	var enteredChecks bool
	var checksPassed *bool
	checkRounds := map[int]*RunEvalReworkInput{}
	usageSeen := map[string]struct {
		id     ports.EventID
		tokens int64
		mode   string
	}{}
	usageDeltaSum := int64(0)
	hasTokens := false

	for _, e := range events {
		at := e.OccurredAt
		switch e.Kind {
		case "notification_enqueued", "notification_dispatch_intent", "notification_sent", "notification_disposed":
			var d struct {
				NoticeID  string     `json:"notice_id"`
				EventTime *time.Time `json:"event_time"`
				State     string     `json:"state"`
				Reason    string     `json:"reason"`
			}
			if json.Unmarshal(e.Detail, &d) == nil && d.NoticeID != "" {
				n := ensureNotice(d.NoticeID)
				if d.EventTime != nil && n.EventTime == nil {
					t := *d.EventTime
					n.EventTime = &t
				}
				if d.State != "" {
					n.State = d.State
				}
				switch e.Kind {
				case "notification_enqueued":
					t := at
					n.DecisionTime = &t
				case "notification_dispatch_intent":
					t := at
					n.SendIntentTime = &t
				case "notification_sent":
					t := at
					n.ChannelAckTime = &t
				case "notification_disposed":
					n.DisposedReason = d.Reason
				}
			}
		}

		if e.Ref.RunID == nil || *e.Ref.RunID != runID {
			continue
		}
		switch e.Kind {
		case "worker_dispatch_open":
			workerOpen[e.Ref.ID] = at
		case "worker_dispatch_resolved":
			var d struct {
				DispatchID ports.EventID `json:"dispatch_id"`
			}
			if json.Unmarshal(e.Detail, &d) == nil {
				if start, ok := workerOpen[d.DispatchID]; ok {
					s, end := start, at
					intervals = append(intervals, ports.RunEvalInterval{Branch: string(runID), Category: "execution", StartAt: &s, EndAt: &end})
					delete(workerOpen, d.DispatchID)
				}
			}
		case "verification_dispatch_open":
			checkOpen[e.Ref.ID] = at
		case "checks_finished":
			enteredChecks = true
			var d struct {
				Attempt        int           `json:"attempt"`
				Passed         bool          `json:"passed"`
				FailedCriteria []string      `json:"failed_criteria"`
				DispatchID     ports.EventID `json:"dispatch_id"`
			}
			if json.Unmarshal(e.Detail, &d) == nil {
				if checksPassed == nil {
					p := d.Passed
					checksPassed = &p
				}
				round := max(1, d.Attempt)
				cr := checkRounds[round]
				if cr == nil {
					cr = &RunEvalReworkInput{Round: round}
					checkRounds[round] = cr
				}
				cr.FailedCriteria = append(cr.FailedCriteria, d.FailedCriteria...)
				if start, ok := checkOpen[d.DispatchID]; ok {
					s, end := start, at
					intervals = append(intervals, ports.RunEvalInterval{Branch: string(runID), Category: "host_check", StartAt: &s, EndAt: &end})
					delete(checkOpen, d.DispatchID)
				}
			}
		case "worker_usage":
			var d struct {
				Attempt     ports.Attempt `json:"attempt"`
				Provider    string        `json:"provider"`
				Source      string        `json:"source"`
				Scope       string        `json:"scope"`
				Mode        string        `json:"mode"`
				TotalTokens *int64        `json:"total_tokens"`
			}
			if json.Unmarshal(e.Detail, &d) == nil {
				if d.TotalTokens == nil {
					out.Usage.MissingUsageSamples++
					continue
				}
				hasTokens = true
				if d.Mode == "cumulative" {
					key := string(runID) + "|" + d.Provider + "|" + d.Source + "|" + d.Scope
					if prev, ok := usageSeen[key]; !ok || e.Ref.ID > prev.id {
						usageSeen[key] = struct {
							id     ports.EventID
							tokens int64
							mode   string
						}{id: e.Ref.ID, tokens: *d.TotalTokens, mode: "cumulative"}
					}
				} else {
					usageDeltaSum += *d.TotalTokens
				}
			}
		}
	}
	for _, start := range workerOpen {
		s := start
		intervals = append(intervals, ports.RunEvalInterval{Branch: string(runID), Category: "execution", StartAt: &s})
	}
	for _, start := range checkOpen {
		s := start
		intervals = append(intervals, ports.RunEvalInterval{Branch: string(runID), Category: "host_check", StartAt: &s})
	}
	for _, q := range questions {
		if q.RunID == nil || *q.RunID != runID {
			continue
		}
		start := q.OpenedAt
		iv := ports.RunEvalInterval{Branch: string(runID), Category: "human_wait", StartAt: &start}
		if q.ResolvedAt != nil {
			end := *q.ResolvedAt
			iv.EndAt = &end
		}
		intervals = append(intervals, iv)
	}

	out.Timing = MergeEvalIntervals(intervals)
	out.FirstPass = EvaluateFirstPass([]RunEvalCheckSample{{
		RunKind:       run.Kind,
		EnteredChecks: enteredChecks,
		AllPassed:     checksPassed,
	}})

	for _, c := range checks {
		if c.Proof.Binding.RunID == nil || *c.Proof.Binding.RunID != runID {
			continue
		}
		round := 1
		if c.Proof.Binding.Attempt != nil {
			round = max(1, int(*c.Proof.Binding.Attempt))
		}
		cr := checkRounds[round]
		if cr == nil {
			cr = &RunEvalReworkInput{Round: round}
			checkRounds[round] = cr
		}
		if c.Proof.ReceiptID != "" && !slices.Contains(cr.ReceiptIDs, c.Proof.ReceiptID) {
			cr.ReceiptIDs = append(cr.ReceiptIDs, c.Proof.ReceiptID)
		}
	}
	reworkInputs := make([]RunEvalReworkInput, 0, len(checkRounds))
	for _, cr := range checkRounds {
		reworkInputs = append(reworkInputs, *cr)
	}
	out.Rework = EvaluateReworkProgression(reworkInputs)

	out.Usage.DedupedToolCalls = DeduplicateToolCalls(events)
	if hasTokens {
		total := usageDeltaSum
		for _, v := range usageSeen {
			total += v.tokens
		}
		out.Usage.ProviderTotalTokens = &total
	}
	if manifest, err := ReadContextManifest(ctx, rows, material, task, run); err == nil && len(manifest.Attempts) > 0 {
		sumBytes := 0
		for _, a := range manifest.Attempts {
			sumBytes += a.KnownBytes
		}
		out.Usage.ContextKnownBytes = &sumBytes
	}
	for _, id := range noticeOrder {
		out.Notifications = append(out.Notifications, *notices[id])
	}
	return out, nil
}
