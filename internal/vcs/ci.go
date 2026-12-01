package vcs

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type commitStatus struct {
	Name    string `json:"name"`
	Context string `json:"context"`
	Status  string `json:"status"`
	State   string `json:"state"`
}

func (c *Client) observeCI(ctx context.Context, f *ports.VCSFact) {
	var facts []ports.VCSCheck
	path := c.repoPath() + "/commits/" + string(f.Commit)
	q := url.Values{"per_page": {"100"}}
	switch c.Remote.Provider {
	case "github":
		for page := 1; ; page++ {
			q.Set("page", strconv.Itoa(page))
			var checks struct {
				Total int `json:"total_count"`
				Runs  []struct {
					Name       string `json:"name"`
					Status     string `json:"status"`
					Conclusion string `json:"conclusion"`
				} `json:"check_runs"`
			}
			if err := c.request(ctx, http.MethodGet, path+"/check-runs", q, nil, &checks); err != nil {
				return
			}
			for _, run := range checks.Runs {
				facts = append(facts, ports.VCSCheck{Name: run.Name, State: run.Status, Conclusion: run.Conclusion})
			}
			if len(facts) >= checks.Total {
				break
			}
			if len(checks.Runs) != 100 || page >= 10 {
				return
			}
		}

		path += "/statuses"
	case "gitlab":
		path = c.repoPath() + "/repository/commits/" + string(f.Commit) + "/statuses"
		q.Set("ref", f.Head)
	default:
		path = c.repoPath() + "/statuses/" + string(f.Commit)
		q = url.Values{"limit": {"100"}}
	}
	// GitHub exposes both Checks and classic commit statuses. Keep the
	// newest status for each context since the API returns newest first.
	seen := map[string]bool{}
	for page := 1; page <= 10; page++ {
		q.Set("page", strconv.Itoa(page))
		var rows []commitStatus
		if err := c.request(ctx, http.MethodGet, path, q, nil, &rows); err != nil {
			return
		}
		for _, r := range rows {
			name, state := r.Context, r.State
			if c.Remote.Provider == "gitlab" {
				name, state = r.Name, r.Status
			}
			if name != "" && state != "" && !seen[name] {
				seen[name] = true
				facts = append(facts, ports.VCSCheck{Name: name, State: state})
			}
		}
		if len(rows) == 0 || len(rows) < 100 && (c.Remote.Provider == "github" || c.Remote.Provider == "gitlab") {
			f.CI, f.CIState = facts, "observed"
			return
		}
	}
}
