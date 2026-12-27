package runtime

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const activityLog = "activity.jsonl"

// A row carries the small rollup at this offset. A reader can obtain the
// latest summary from the tail without replaying a long provider session.
type activityRow struct {
	Event  ports.ActivityEvent `json:"event"`
	Action string              `json:"action"`
}

type activityRecorder struct {
	mu  sync.Mutex
	row activityRow
}

func (r *execution) recordActivity(e ports.ActivityEvent) {
	if r.path == "" {
		return
	}
	a := &r.live
	a.mu.Lock()
	defer a.mu.Unlock()
	if e.TS.IsZero() {
		e.TS = time.Now().UTC()
	}
	if e.Kind == "heartbeat" && a.row.Event.Kind == "heartbeat" && a.row.Event.Actor == e.Actor && e.TS.Sub(a.row.Event.TS) < 5*time.Second {
		return
	}
	if e.Kind != "heartbeat" && e.Kind != "output" || a.row.Action == "" || e.Actor == "orchestrator" {
		a.row.Action = e.Summary
	}
	a.row.Event = e
	raw, err := json.Marshal(a.row)
	if err != nil {
		return
	}
	f, err := openPrivateLog(filepath.Join(r.path, activityLog))
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(raw, '\n'))
}

func (r *execution) activityBase(actor string) ports.ActivityEvent {
	step := actor
	if actor == "host_check" {
		step = "checks"
	}
	return ports.ActivityEvent{Actor: actor, Stage: r.stage, Step: step, Attempt: r.binding.Attempt}
}

func (r *execution) providerActivity(actor string) func([]byte) {
	p := activityParser{base: r.activityBase(actor), redact: r.engine.Redact, emit: r.recordActivity}
	return p.feed
}

func (r *execution) reviewActivity(round int, verdict *ports.ReviewVerdict) {
	if verdict == nil {
		return
	}
	e := r.activityBase("reviewer")
	e.Kind = "review_verdict"
	e.Summary = fmt.Sprintf("Review R%d: %s (%d findings)", round, verdict.Verdict, len(verdict.Findings))
	r.recordActivity(e)
}
