package observer

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type retryObserverRows struct{ TaskReader }

func (retryObserverRows) Events(context.Context, ports.TaskID, *ports.EventID, int) ([]ports.Event, error) {
	return nil, nil
}

func TestRetryWatchdogClassifiesFailureTracks(t *testing.T) {
	id := ports.TaskBinding{ID: "fixture"}
	o := &Observer{d: Dependencies{Rows: retryObserverRows{}, Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil }}}
	for _, tc := range []struct {
		name            string
		state           ports.TaskState
		reason          ports.ErrorCode
		stage, category string
		retry, repeated bool
	}{
		{"healthy review", "running", "", `{"category":"review_rework","execution_failures":2,"steps":[{"stage_id":"review_rework","step_id":"worker","attempts":8,"state":"running"}]}`, "", false, false},
		{"legacy implement", "running", "", `{"steps":[{"stage_id":"implement","step_id":"worker","attempts":3,"state":"running"}]}`, "", true, false},
		{"legacy review", "running", "", `{"steps":[{"stage_id":"review_rework","step_id":"worker","attempts":3,"state":"running"}]}`, "", false, false},
		{"check repair", "running", "", `{"category":"verification_repair","execution_failures":0,"steps":[{"stage_id":"verify","step_id":"check","attempts":5,"state":"running"}]}`, "", false, false},
		{"worker failure", "blocked", "WORKER_FAILED", `{}`, "execution_failure", false, false},
		{"check failure", "blocked", "CHECKS_FAILED", `{}`, "verification_repair", false, false},
		{"review failure", "blocked", "REVIEW_CHANGES_REQUESTED", `{}`, "review_rework", false, false},
		{"explicit block", "blocked", "WORKER_BLOCKED", `{}`, "blocked", false, false},
		{"repeated block", "blocked", "REPEATED_NO_PROGRESS", `{}`, "repeated_no_progress", false, true},
		{"completed", "completed", "", `{"execution_failures":4,"no_progress_streak":1}`, "", false, false},
		{"stopped", "stopped", "", `{"execution_failures":4,"no_progress_streak":1}`, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := ports.TaskRecord{Summary: ports.TaskSummary{Task: id, State: tc.state, Blocker: &tc.reason}}
			run := ports.RunRecord{Binding: ports.RunBinding{Task: id, RunID: "run-fixture"}, State: ports.RunSettled, Stage: []byte(tc.stage)}
			sample, detail, findings, err := o.collect(t.Context(), row, &run, time.Now())
			if err != nil || findings["EXECUTION_FAILURE_RETRY"] != tc.retry || findings["REPEATED_NO_PROGRESS"] != tc.repeated ||
				findings[unhandledFailure] != (tc.category != "") {
				t.Fatalf("findings=%+v err=%v", findings, err)
			}
			for _, a := range reduceAlerts(sample, detail, nil, findings, false) {
				if a.Kind == unhandledFailure {
					var got alertDetail
					if err := json.Unmarshal(a.Detail, &got); err != nil || got.Category != tc.category || got.Reason != string(tc.reason) {
						t.Fatalf("alert detail=%s err=%v", a.Detail, err)
					}
				}
			}
		})
	}
}

type retryObserverHistory struct {
	HistoryReader
	rows []ports.Notification
}

func (h retryObserverHistory) NoticeHistory(context.Context, ports.TaskID) ([]ports.Notification, error) {
	return h.rows, nil
}

type retryObserverOutbox struct {
	ports.Outbox
	enqueued []ports.Notification
}

func (b *retryObserverOutbox) Enqueue(_ context.Context, item ports.Notification) error {
	b.enqueued = append(b.enqueued, item)
	return nil
}

func TestRetryWatchdogDoesNotDuplicateCodexFailureNotices(t *testing.T) {
	task := ports.TaskRecord{Revision: 2, Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: "fixture"}},
		Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: new(session)}}
	at := time.Now()
	box := &retryObserverOutbox{}
	for _, id := range []ports.RunID{"initial", "recheck", "resume"} {
		sample := ports.WatchdogSample{At: at, Run: &ports.RunBinding{RunID: id}, Detail: []byte(`{"observer_revision":2}`)}
		alert := ports.WatchdogAlert{ID: "synthetic", Kind: unhandledFailure, RunID: &id, State: "active", LastSeenAt: at, Detail: []byte(`{"observer_version":1}`)}
		existing := ports.Notification{DedupeKey: "failure:fixture:" + string(id), Kind: ports.NoticeFailure, State: ports.NoticePending, Target: new(session)}
		o := &Observer{d: Dependencies{Watchdog: watchdogFixture{s: sample, a: alert}, History: retryObserverHistory{rows: []ports.Notification{existing}}, Outbox: box}}
		for range 2 {
			if err := o.syncAlerts(t.Context(), task, at); err != nil {
				t.Fatal(err)
			}
		}
		if len(box.enqueued) != 0 {
			t.Fatalf("duplicate failure queued: %+v", box.enqueued)
		}
	}
}
