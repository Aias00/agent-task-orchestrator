package github

import (
	"encoding/json"
	"strings"
	"time"
)

// EvidenceSummary is a sampled observation, independent of branch protection.
type EvidenceSummary struct {
	SampleScope      string `json:"sample_scope"`
	HeadSHA          string `json:"head_sha"`
	ReviewDecision   string `json:"review_decision"`
	RollupState      string `json:"rollup_state"`
	Complete         bool   `json:"evidence_complete"`
	Reason           string `json:"evidence_incomplete_reason"`
	SyncedAt         string `json:"evidence_synced_at"`
	Version          int64  `json:"evidence_version"`
	HistoryComplete  bool   `json:"history_complete"`
	HistoryReason    string `json:"history_incomplete_reason"`
	ReviewStatus     string `json:"review_status"`
	CheckStatus      string `json:"check_status"`
	Stale            bool   `json:"stale_pending_rereview"`
	ChangesRequested bool   `json:"changes_requested"`
}

type PREvidence struct {
	EvidenceSummary
	RepoFullName    string   `json:"repo_full_name"`
	Number          int      `json:"number"`
	Reviews         []Review `json:"reviews"`
	PreviousReviews []Review `json:"previous_reviews"`
	Checks          []Check  `json:"checks"`
	History         []Check  `json:"history"`
}

type Review struct {
	ConflictingState string `json:"conflicting_state,omitempty"`
	SampleHead       string `json:"sample_head_sha"`
	ID               string `json:"review_id"`
	AuthorID         string `json:"author_id"`
	Author           string `json:"author"`
	State            string `json:"state"`
	CommitSHA        string `json:"commit_sha"`
	SubmittedAt      string `json:"submitted_at"`
	Dismissed        bool   `json:"is_dismissed"`
	BodyExcerpt      string `json:"body_excerpt"`
	Effective        bool   `json:"effective"`
	Stale            bool   `json:"stale"`
}

type Check struct {
	ConflictingState       string `json:"conflicting_state,omitempty"`
	databaseID, externalID string
	ambiguousJob           bool
	ID                     string `json:"check_id"`
	CommitSHA              string `json:"commit_sha"`
	SourceID               string `json:"source_id"`
	WorkflowID             string `json:"workflow_id"`
	RunID                  string `json:"run_id"`
	LogicalKey             string `json:"logical_check_key"`
	Name                   string `json:"name"`
	Kind                   string `json:"kind"`
	Status                 string `json:"status"`
	Conclusion             string `json:"conclusion"`
	StartedAt              string `json:"started_at"`
	CompletedAt            string `json:"completed_at"`
	Attempt                *int   `json:"run_attempt"`
	Latest                 *bool  `json:"is_latest"`
	Execution              string `json:"execution_evidence"`
	EvidenceRef            string `json:"evidence_ref"`
	DetailsURL             string `json:"details_url"`
	Result                 string `json:"result"`
}

// A changed connection may return a second observation of the same ID.
// Keep the blocker and expose the conflicting state under that ID. Collapse
// before evaluation so SQLite and the in-memory snapshot see the same rows.
func (e *PREvidence) mergeObservations() {
	reviews := map[string]int{}
	uniqueReviews := e.Reviews[:0]
	for _, r := range e.Reviews {
		if i, ok := reviews[r.ID]; ok && r.ID != "" {
			e.incomplete("reviews_identity_unknown")
			prev := &uniqueReviews[i]
			if r.State != prev.State {
				if r.State == "CHANGES_REQUESTED" {
					r, *prev = *prev, r
				}
				prev.ConflictingState = r.State
			}
			continue
		}
		reviews[r.ID] = len(uniqueReviews)
		uniqueReviews = append(uniqueReviews, r)
	}
	e.Reviews = uniqueReviews

	checks := map[[3]string]int{}
	uniqueChecks := e.Checks[:0]
	for _, c := range e.Checks {
		key := [3]string{c.CommitSHA, c.Kind, c.ID}
		if i, ok := checks[key]; ok && c.ID != "" {
			e.incomplete("checks_identity_unknown")
			prev := &uniqueChecks[i]
			if c.Status != prev.Status || c.Conclusion != prev.Conclusion {
				if c.result() == "failed" || prev.result() == "passed" {
					c, *prev = *prev, c
				}
				prev.ConflictingState = c.Status
				if c.Conclusion != "" {
					prev.ConflictingState = c.Conclusion
				}
			}
			continue
		}
		checks[key] = len(uniqueChecks)
		uniqueChecks = append(uniqueChecks, c)
	}
	e.Checks = uniqueChecks
}

func (e *PREvidence) incomplete(reason string) {
	e.Complete = false
	if e.Reason == "" || reason == "head_changed" {
		e.Reason = reason
	}
}

func (e *PREvidence) evaluate() {
	if e.HeadSHA == "" {
		e.incomplete("missing_head")
	}
	e.evaluateReviews()
	e.evaluateChecks()
	if !e.Complete {
		e.ReviewStatus = "unknown_incomplete"
		e.CheckStatus = "unknown_incomplete"
		for i := range e.Checks {
			e.Checks[i].Latest = nil
		}
		if e.Reason == "" {
			e.Reason = "not_synced"
		}
	}
}

func (e *PREvidence) evaluateReviews() {
	e.Stale = false
	e.ChangesRequested = false
	latest := map[string]*Review{}
	ambiguous := map[string]bool{}
	for i := range e.Reviews {
		r := &e.Reviews[i]
		r.Effective, r.Stale = false, false
		if r.ID == "" || r.AuthorID == "" {
			e.incomplete("review_identity_unknown")
		}
		if r.SampleHead != "" && r.SampleHead != e.HeadSHA {
			e.incomplete("head_changed")
			continue
		}
		switch r.State {
		case "COMMENTED", "PENDING":
			continue
		case "DISMISSED":
			r.Dismissed = true
		case "APPROVED", "CHANGES_REQUESTED":
		default:
			e.incomplete("review_state_unknown")
			continue
		}
		// A dismissal is a tombstone at the original submission position.
		at, err := time.Parse(time.RFC3339Nano, r.SubmittedAt)
		if err != nil || r.AuthorID == "" {
			e.incomplete("review_order_unknown")
			e.ChangesRequested = e.ChangesRequested || r.State == "CHANGES_REQUESTED"
			continue
		}
		if prev := latest[r.AuthorID]; prev != nil {
			before, _ := time.Parse(time.RFC3339Nano, prev.SubmittedAt)
			if at.Equal(before) {
				ambiguous[r.AuthorID] = true
				if r.State == "CHANGES_REQUESTED" {
					latest[r.AuthorID] = r
				}
			}
			if !at.After(before) {
				continue
			}
		}
		latest[r.AuthorID] = r
		delete(ambiguous, r.AuthorID)
	}
	approved, changes := false, false
	for author, r := range latest {
		if ambiguous[author] {
			e.incomplete("review_order_unknown")
			e.ChangesRequested = e.ChangesRequested || r.State == "CHANGES_REQUESTED"
			continue
		}
		if r.Dismissed {
			continue
		}
		e.ChangesRequested = e.ChangesRequested || r.State == "CHANGES_REQUESTED"
		if r.CommitSHA == "" {
			e.incomplete("review_commit_unknown")
			continue
		}
		r.Effective = true
		r.Stale = r.CommitSHA != e.HeadSHA
		e.Stale = e.Stale || r.Stale
		if !r.Stale {
			approved = approved || r.State == "APPROVED"
			changes = changes || r.State == "CHANGES_REQUESTED"
		}
	}
	switch {
	case changes && approved:
		e.ReviewStatus = "mixed_disagreement"
	case changes:
		e.ReviewStatus = "changes_requested"
	case e.Stale:
		e.ReviewStatus = "stale_pending_rereview"
	case approved:
		e.ReviewStatus = "approved_current"
	default:
		e.ReviewStatus = "pending"
	}
}

func (c Check) result() string {
	if c.Kind == "status_context" {
		if c.Conclusion != "" {
			return "unknown"
		}
		switch c.Status {
		case "SUCCESS":
			return "passed"
		case "FAILURE", "ERROR":
			return "failed"
		case "PENDING":
			return "pending"
		}
		return "unknown"
	}
	if c.Kind != "check_run" {
		return "unknown"
	}
	if c.Status != "COMPLETED" {
		if c.Conclusion != "" {
			return "unknown"
		}
		switch c.Status {
		case "IN_PROGRESS", "QUEUED", "WAITING", "REQUESTED", "PENDING":
			return "running"
		}
		return "unknown"
	}
	switch c.Conclusion {
	case "SUCCESS":
		return "passed"
	case "FAILURE", "TIMED_OUT":
		return "failed"
	case "CANCELLED":
		if c.EvidenceRef != "" {
			switch c.Execution {
			case "not_run", "executed":
				return "cancelled_" + c.Execution
			}
		}
		return "cancelled_unknown"
	case "SKIPPED", "NEUTRAL", "ACTION_REQUIRED", "STALE":
		return strings.ToLower(c.Conclusion)
	}
	return "unknown"
}

// A verified job key includes matrix dimensions. Names, completion times and
// different run IDs never establish replacement.
func (c Check) group() string {
	if c.LogicalKey == "" || c.SourceID == "" || c.WorkflowID == "" || c.RunID == "" || c.Kind != "check_run" {
		return ""
	}
	b, _ := json.Marshal([]string{c.CommitSHA, c.Kind, c.SourceID, c.WorkflowID, c.RunID, c.LogicalKey})
	return string(b)
}

func (e *PREvidence) evaluateChecks() {
	groups := map[string][]*Check{}
	identities := map[[2]string]bool{}
	for i := range e.Checks {
		c := &e.Checks[i]
		c.Result = c.result()
		c.Latest = nil
		identity := [2]string{c.Kind, c.ID}
		if c.ID == "" || c.SourceID == "" || c.CommitSHA != e.HeadSHA || identities[identity] {
			e.incomplete("check_identity_unknown")
		}
		identities[identity] = true
		if key := c.group(); key != "" {
			groups[key] = append(groups[key], c)
		}
	}
	for _, group := range groups {
		seen := map[int]bool{}
		maxAttempt := 0
		for _, c := range group {
			if c.Attempt == nil || *c.Attempt <= 0 || seen[*c.Attempt] {
				maxAttempt = 0
				break
			}
			seen[*c.Attempt] = true
			maxAttempt = max(maxAttempt, *c.Attempt)
		}
		if maxAttempt == 0 {
			if len(group) > 1 {
				e.incomplete("attempt_order_unknown")
			}
			continue
		}
		for _, c := range group {
			latest := *c.Attempt == maxAttempt
			c.Latest = &latest
		}
	}
	e.CheckStatus = "no_checks"
	for _, c := range e.Checks {
		if c.Latest != nil && !*c.Latest {
			continue
		}
		if c.Result == "unknown" {
			e.incomplete("check_state_unknown")
		}
		if e.CheckStatus == "no_checks" || e.CheckStatus == "passed" {
			e.CheckStatus = c.Result
		} else if e.CheckStatus != c.Result && c.Result != "passed" {
			e.CheckStatus = "not_passed"
		}
	}
	if e.CheckStatus == "passed" && e.RollupState != "" && e.RollupState != "SUCCESS" {
		e.incomplete("rollup_conflict")
	}
}

// Observations outside the current rollup stay separate. A strictly greater,
// verified attempt of the very same job can disprove an older latest flag.
func (e *PREvidence) compareHistory() {
	current := map[string]int{}
	for _, c := range e.Checks {
		if c.Latest != nil && *c.Latest && c.Attempt != nil {
			current[c.group()] = *c.Attempt
		}
	}
	for i := range e.History {
		c := &e.History[i]
		if c.Attempt != nil && *c.Attempt > 0 && current[c.group()] > *c.Attempt {
			latest := false
			c.Latest = &latest
		}
	}
}
