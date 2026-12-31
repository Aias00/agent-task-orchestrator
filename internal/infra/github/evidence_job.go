package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

type actionJob struct {
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	StartedAt   string `json:"started_at"`
	CompletedAt string `json:"completed_at"`
	HTMLURL     string `json:"html_url"`
	ID          int64  `json:"id"`
	RunID       int64  `json:"run_id"`
	HeadSHA     string `json:"head_sha"`
	Attempt     int    `json:"run_attempt"`
	CheckURL    string `json:"check_run_url"`
	Name        string `json:"name"`
	Steps       []struct {
		Number             int
		Status, Conclusion string
	} `json:"steps"`
}

type annotation struct{ Message string }

// The hosted-runner diagnostic must be explicit. Timestamps, runner labels,
// and the mere absence of steps do not establish execution.
func execution(job actionJob, notes []annotation) (string, string) {
	var step, unassigned bool
	for _, v := range job.Steps {
		if v.Number > 0 && (v.Status == "in_progress" || v.Status == "completed" && (v.Conclusion == "success" || v.Conclusion == "failure")) {
			step = true
		}
	}
	for _, a := range notes {
		switch strings.TrimSuffix(strings.TrimSpace(a.Message), ".") {
		case "The job was not acquired by Runner of type hosted even after multiple attempts",
			"The job was not acquired by a hosted runner even after multiple attempts":
			unassigned = true
		}
	}
	switch {
	case step && !unassigned:
		return "executed", "steps"
	case unassigned && !step:
		return "not_run", "annotations"
	case step && unassigned:
		return "unknown", "conflicting"
	default:
		return "unknown", ""
	}
}

func positiveID(id string) bool {
	v, err := strconv.ParseInt(id, 10, 64)
	return err == nil && v > 0 && strconv.FormatInt(v, 10) == id
}

// A single display name can identify several matrix cells in one
// attempt. Such a collision invalidates the candidate, even when the
// provider reuses an external ID across attempts.
func (c Check) ambiguousJobs(jobs []actionJob) bool {
	seen := map[int]bool{}
	for _, job := range jobs {
		if job.Name != c.Name || job.HeadSHA != c.CommitSHA || strconv.FormatInt(job.RunID, 10) != c.RunID {
			continue
		}
		if seen[job.Attempt] {
			return true
		}
		seen[job.Attempt] = true
	}
	return false
}

func (c Check) jobKey() string {
	if c.externalID == "" || c.Name == "" {
		return ""
	}
	key, _ := json.Marshal([]string{c.externalID, c.Name})
	return string(key)
}

// The jobs endpoint can include attempts missing from the rollup. A job
// link identifies the individual check, but does not establish replacement
// of a particular matrix cell. Preserve it as an unordered observation.
func (e *PREvidence) observeJobs(base string, run Check, jobs []actionJob) {
	known := map[string]bool{}
	for _, c := range e.Checks {
		if c.RunID == run.RunID {
			known[c.databaseID] = true
		}
	}
	for _, job := range jobs {
		link, err := url.Parse(job.CheckURL)
		if err != nil || job.ID <= 0 || job.HeadSHA != e.HeadSHA || strconv.FormatInt(job.RunID, 10) != run.RunID {
			continue
		}
		id, ok := strings.CutPrefix(link.Path, base+"/check-runs/")
		if !ok || !positiveID(id) || known[id] {
			continue
		}
		known[id] = true
		c := Check{databaseID: id, ID: "actions:check-run:" + id, CommitSHA: job.HeadSHA, Kind: "check_run", SourceID: run.SourceID,
			WorkflowID: run.WorkflowID, RunID: run.RunID, Name: job.Name, Status: strings.ToUpper(job.Status), Conclusion: strings.ToUpper(job.Conclusion),
			StartedAt: job.StartedAt, CompletedAt: job.CompletedAt, DetailsURL: job.HTMLURL, Execution: "unknown",
			EvidenceRef: fmt.Sprintf("job:%d/check:%s", job.ID, id)}
		if job.Attempt > 0 {
			c.Attempt = &job.Attempt
		}
		if c.Conclusion == "CANCELLED" {
			if state, ref := execution(job, nil); ref != "" {
				c.Execution = state
				c.EvidenceRef += "/" + ref
			}
		}
		e.History = append(e.History, c)
	}
}

// Optional drill-down is bounded and keyed by the check run, never by name.
// All requests use the configured API origin. Links are evidence, not targets.
func (s *Syncer) jobEvidence(ctx context.Context, e *PREvidence, budget *evidenceBudget) {
	base := "/repos/" + e.RepoFullName
	jobs := map[string][]actionJob{}
	for i := range e.Checks {
		c := &e.Checks[i]
		if !positiveID(c.databaseID) || !positiveID(c.RunID) || c.WorkflowID == "" {
			continue
		}
		list, seen := jobs[c.RunID]
		if !seen {
			if budget.calls >= maxEvidenceRequests {
				e.HistoryReason = "detail_cost_limit"
				return
			}
			budget.calls++
			var data struct {
				Jobs       []actionJob
				TotalCount int `json:"total_count"`
			}
			headers, err := s.Client.do(ctx, "GET", base+"/actions/runs/"+c.RunID+"/jobs?filter=all&per_page=100", nil, &data)
			if err != nil {
				e.HistoryReason = "jobs_unavailable"
				return
			}
			if len(headers.Values("Link")) > 0 || data.TotalCount > len(data.Jobs) {
				e.HistoryReason = "jobs_truncated"
			}
			list = data.Jobs
			e.observeJobs(base, *c, list)
			jobs[c.RunID] = list
		}
		checkPath := base + "/check-runs/" + c.databaseID
		for _, job := range list {
			link, err := url.Parse(job.CheckURL)
			if err != nil || link.Path != checkPath || job.ID <= 0 || job.HeadSHA != c.CommitSHA ||
				strconv.FormatInt(job.RunID, 10) != c.RunID || job.Name != c.Name {
				continue
			}
			if job.Attempt > 0 {
				c.Attempt = &job.Attempt
			}
			if c.ambiguousJobs(list) {
				c.ambiguousJob = true
				e.incomplete("job_identity_unknown")
			} else {
				c.LogicalKey = c.jobKey()
			}
			if c.Conclusion == "CANCELLED" {
				var notes []annotation
				if budget.calls >= maxEvidenceRequests {
					e.HistoryReason = "detail_cost_limit"
				} else {
					budget.calls++
					headers, err := s.Client.do(ctx, "GET", checkPath+"/annotations?per_page=100", nil, &notes)
					if err != nil {
						notes = nil
					}
					if err != nil || len(headers.Values("Link")) > 0 {
						e.HistoryReason = "annotations_unavailable"
					}
				}
				execution, ref := execution(job, notes)
				c.Execution = execution
				if ref != "" {
					c.EvidenceRef = fmt.Sprintf("job:%d/check:%s/%s", job.ID, c.databaseID, ref)
				}
			}
			break
		}
	}
}
