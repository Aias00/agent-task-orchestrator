package ports

import (
	"encoding/json"
	"regexp"
	"time"
)

const (
	WorkerProtocolActivityEvent = "worker_protocol_activity"
	WorkerProtocolActivityLimit = 128
)

// WorkerProtocolActivity contains only adapter enums and opaque, invocation-local identifiers.
// The enclosing event supplies the authorized task, run, source and durable cursor.
type WorkerProtocolActivity struct {
	Attempt   Attempt         `json:"attempt"`
	Dispatch  EventID         `json:"dispatch_id"`
	Sequence  int             `json:"sequence"`
	Transport WorkerTransport `json:"transport"`
	Stream    string          `json:"stream"`
	Phase     string          `json:"phase"`
	Tool      string          `json:"tool,omitempty"`
	Call      string          `json:"call,omitempty"`
	Children  []string        `json:"native_children,omitempty"`
}

// Tokens are keyed by ephemeral adapter entropy before they enter the ledger.
var workerActivityToken = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (a WorkerProtocolActivity) Valid() bool {
	if a.Attempt < 1 || a.Dispatch < 1 || a.Sequence < 1 || a.Sequence > WorkerProtocolActivityLimit ||
		(a.Transport != WorkerAppServer && a.Transport != WorkerBatch) || !workerActivityToken.MatchString(a.Stream) {
		return false
	}
	switch a.Phase {
	case "stream_started", "stream_ended", "gap":
		return a.Call == "" && a.Tool == "" && len(a.Children) == 0 &&
			(a.Phase == "stream_started") == (a.Sequence == 1)
	case "started", "waiting", "completed", "failed", "unknown":
		if a.Sequence == 1 || !workerActivityToken.MatchString(a.Call) {
			return false
		}
	default:
		return false
	}
	switch a.Tool {
	case "command", "mcp", "dynamic", "file_change", "web_search", "native_agent":
	default:
		return false
	}
	if len(a.Children) > 8 || (len(a.Children) != 0 && a.Tool != "native_agent") {
		return false
	}
	for i, child := range a.Children {
		if !workerActivityToken.MatchString(child) || (i > 0 && child <= a.Children[i-1]) {
			return false
		}
	}
	return true
}

func DecodeWorkerProtocolActivity(doc JSONDocument) *WorkerProtocolActivity {
	var a WorkerProtocolActivity
	if len(doc) > 1024 || json.Unmarshal(doc, &a) != nil || !a.Valid() {
		return nil
	}
	return &a
}

type WorkerActivityEvidence struct {
	Event EventID                `json:"event_id"`
	At    time.Time              `json:"at"`
	Fact  WorkerProtocolActivity `json:"fact"`
}

type WorkerActivitySummary struct {
	WaitFor  string                  `json:"waiting_for,omitempty"`
	Coverage string                  `json:"coverage"`
	Pending  *int                    `json:"pending_tools,omitempty"`
	Run      RunID                   `json:"run_id"`
	Attempt  Attempt                 `json:"attempt,omitempty"`
	State    string                  `json:"state"`
	Basis    string                  `json:"basis"`
	Recent   *WorkerActivityEvidence `json:"recent,omitempty"`
	Waiting  *WorkerActivityEvidence `json:"waiting,omitempty"`
	Reason   string                  `json:"reason,omitempty"`
	Next     string                  `json:"next_step"`
}

const WorkerActivityTTL = 90 * time.Second

// WorkerActivity is a bounded host observation transported by the DAG report.
type WorkerActivity struct {
	Task             TaskID      `json:"task_id"`
	Run              RunID       `json:"run_id"`
	Generation       *Generation `json:"generation"`
	At               time.Time   `json:"sampled_at"`
	WorktreeChangeAt *time.Time  `json:"worktree_change_at,omitempty"`
	FullRace         *int        `json:"full_race_commands,omitempty"`
}

func (a WorkerActivity) Binds(task TaskID, run RunID, generation Generation, now time.Time) bool {
	return a.Task != "" && a.Task == task && a.Run != "" && a.Run == run &&
		a.Generation != nil && *a.Generation == generation && !a.At.IsZero() &&
		!a.At.After(now) && now.Sub(a.At) <= WorkerActivityTTL &&
		(a.WorktreeChangeAt == nil || !a.WorktreeChangeAt.After(a.At)) &&
		(a.FullRace == nil || *a.FullRace >= 0 && *a.FullRace <= 256)
}
