package ports

import "time"

type ActivityEvent struct {
	Cursor     string    `json:"cursor"`
	TS         time.Time `json:"ts"`
	Actor      string    `json:"actor"`
	Stage      string    `json:"stage"`
	Step       string    `json:"step"`
	Attempt    Attempt   `json:"attempt"`
	Kind       string    `json:"kind"`
	Summary    string    `json:"summary"`
	Path       string    `json:"path,omitempty"`
	Command    string    `json:"command,omitempty"`
	ExitCode   *int      `json:"exit_code,omitempty"`
	DurationMS *int64    `json:"duration_ms,omitempty"`
}

type ReviewRound struct {
	Round        int    `json:"round"`
	Verdict      string `json:"verdict"`
	FindingCount int    `json:"finding_count"`
}

type LiveActivitySummary struct {
	Status         string        `json:"status"`
	Run            RunID         `json:"run_id,omitempty"`
	Stage          string        `json:"stage,omitempty"`
	Step           string        `json:"step,omitempty"`
	Attempt        Attempt       `json:"attempt,omitempty"`
	ElapsedSeconds int64         `json:"elapsed_seconds"`
	CurrentAction  string        `json:"current_action"`
	LastEventAt    *time.Time    `json:"last_event_at"`
	IdleSeconds    *int64        `json:"idle_seconds"`
	ReviewTrend    []ReviewRound `json:"review_trend"`
	ChecksPassed   int           `json:"checks_passed"`
	ChecksTotal    int           `json:"checks_total"`
}

func (s LiveActivitySummary) Terminal() bool {
	switch s.Status {
	case "completed", "blocked", "stopped", "failed":
		return true
	}
	return false
}

type ActivityQuery struct {
	After string `json:"after_cursor,omitempty"`
	Limit int    `json:"limit"`
}

type ActivityPage struct {
	Summary    LiveActivitySummary `json:"summary"`
	Events     []ActivityEvent     `json:"events"`
	NextCursor string              `json:"next_cursor"`
	HasMore    bool                `json:"has_more"`
}

// ProtectText reapplies the reader's current credential policy to free-form
// command and path text, including records written before credential rotation.
func (p *ActivityPage) ProtectText(reject func(string) bool) {
	protect := func(s string) string {
		if s != "" && reject(s) {
			return "[redacted]"
		}
		return s
	}
	p.Summary.CurrentAction = protect(p.Summary.CurrentAction)
	for i := range p.Events {
		e := &p.Events[i]
		e.Summary, e.Command, e.Path = protect(e.Summary), protect(e.Command), protect(e.Path)
	}
}
