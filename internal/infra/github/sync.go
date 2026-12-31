package github

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Syncer refreshes cached GitHub dashboard data through the fixed API client.
type Syncer struct {
	Client *Client
	Store  *Store
	Now    func() time.Time
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Sync refreshes items, activities and Projects v2 cards for repos.
// Per-repository failures are reported on the result and kept in the cache as
// the previous snapshot.
func (s *Syncer) Sync(ctx context.Context, repos []Repo) (SyncResult, error) {
	now := s.now().UTC()
	syncedAt := now.Format(time.RFC3339)
	yearStart := fmt.Sprintf("%d-01-01T00:00:00Z", now.Year())
	result := SyncResult{Repos: []RepoSync{}}
	budget := evidenceBudget{client: s.Client}
	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		rs := RepoSync{Repo: repo.Alias, FullName: repo.FullName}
		base, err := s.Store.baseline(ctx, repo.FullName, 0)
		if err != nil {
			return result, err
		}
		if base.alias != repo.Alias {
			return result, ErrNotFound
		}
		items, acts, branch, openPRs, openIssues, err := s.syncRepo(ctx, repo, yearStart)
		if branch == "" {
			branch = repo.DefaultBranch
		}
		if err == nil {
			heads := map[int]string{}
			for _, item := range items {
				if item.State == "OPEN" && item.Evidence != nil {
					heads[item.Number] = item.Evidence.HeadSHA
				}
			}
			// The request cap is per repository. A low token balance stops
			// evidence requests across the entire synchronization.
			budget.calls = 0
			samples := s.fetchEvidence(ctx, repo.FullName, heads, &budget, false)
			err = s.Store.replaceSnapshot(ctx, repo.FullName, branch, items, acts, openPRs, openIssues, syncedAt, base, samples, &rs)
		}
		if err != nil {
			rs.Status = "error"
			rs.Error = truncateString(err.Error(), 300)
			if failure := s.Store.failSnapshot(ctx, repo.FullName, base, rs.Error); failure != nil && !errors.Is(failure, errSuperseded) {
				return result, failure
			}
			result.Repos = append(result.Repos, rs)
			continue
		}
		rs.Status = "success"
		result.Repos = append(result.Repos, rs)
	}
	projects, warning := s.syncProjects(ctx)
	if warning != "" {
		result.Warnings = append(result.Warnings, warning)
		_ = s.Store.MarkSyncError(ctx, "projects", warning)
	} else if err := s.Store.ReplaceProjectItems(ctx, projects, syncedAt); err != nil {
		result.Warnings = append(result.Warnings, "Projects v2 write failed: "+truncateString(err.Error(), 200))
	} else {
		result.Projects = len(projects)
	}
	return result, nil
}

type restPull struct {
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Number   int     `json:"number"`
	Title    string  `json:"title"`
	State    string  `json:"state"`
	Draft    bool    `json:"draft"`
	HTMLURL  string  `json:"html_url"`
	Created  string  `json:"created_at"`
	Updated  string  `json:"updated_at"`
	MergedAt *string `json:"merged_at"`
	User     *struct {
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

type restIssue struct {
	Number      int          `json:"number"`
	Title       string       `json:"title"`
	State       string       `json:"state"`
	HTMLURL     string       `json:"html_url"`
	Created     string       `json:"created_at"`
	Updated     string       `json:"updated_at"`
	PullRequest *jsonPresent `json:"pull_request"`
	User        *struct {
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// jsonPresent marks the presence of any JSON value.
type jsonPresent struct{}

func (j *jsonPresent) UnmarshalJSON([]byte) error { return nil }

type restCommit struct {
	SHA     string `json:"sha"`
	HTMLURL string `json:"html_url"`
	Commit  struct {
		Author struct {
			Name string `json:"name"`
			Date string `json:"date"`
		} `json:"author"`
		Committer struct {
			Date string `json:"date"`
		} `json:"committer"`
		Message string `json:"message"`
	} `json:"commit"`
}

func (s *Syncer) syncRepo(ctx context.Context, repo Repo, yearStart string) (items []Item, acts []Activity,
	branch string, openPRs, openIssues int, err error) {
	owner, name, ok := splitFullName(repo.FullName)
	if !ok {
		return nil, nil, "", 0, 0, ErrUsage
	}
	base := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err = s.Client.do(ctx, "GET", base, nil, &meta); err != nil {
		return nil, nil, "", 0, 0, err
	}
	branch = meta.DefaultBranch
	if branch == "" {
		branch = repo.DefaultBranch
	}

	for p, err := range restPages[restPull](ctx, s.Client, base+"/pulls", url.Values{
		"state": {"all"}, "sort": {"updated"}, "direction": {"desc"}, "per_page": {"100"},
	}) {
		if err != nil {
			return nil, nil, "", 0, 0, err
		}
		state := strings.ToUpper(p.State)
		if p.MergedAt != nil && *p.MergedAt != "" {
			state = "MERGED"
		}
		author := ""
		if p.User != nil {
			author = p.User.Login
		}
		labels := make([]string, 0, len(p.Labels))
		for _, l := range p.Labels {
			labels = append(labels, l.Name)
		}
		evidence := &EvidenceSummary{HeadSHA: p.Head.SHA, Reason: "not_synced", HistoryReason: "not_synced"}
		items = append(items, Item{
			Evidence: evidence,
			ID:       "pr:" + strconv.Itoa(p.Number), RepoFullName: repo.FullName, ItemType: "pr",
			Number: p.Number, Title: truncateString(p.Title, 300), State: state, IsDraft: p.Draft,
			Author: author, Labels: labels, URL: p.HTMLURL, CreatedAt: p.Created, UpdatedAt: p.Updated,
		})
		if state == "OPEN" {
			openPRs++
		}
		if date := activityDate(p.Created); date != "" {
			acts = append(acts, Activity{
				ID: repo.FullName + ":pr-open-" + strconv.Itoa(p.Number), RepoFullName: repo.FullName, Type: "pr",
				OccurredAt: p.Created, Date: date, Title: truncateString(p.Title, 300),
				Summary: "opened by " + author, RefID: strconv.Itoa(p.Number), URL: p.HTMLURL,
			})
		}
		if p.MergedAt != nil && *p.MergedAt != "" {
			if date := activityDate(*p.MergedAt); date != "" {
				acts = append(acts, Activity{
					ID: repo.FullName + ":pr-merge-" + strconv.Itoa(p.Number), RepoFullName: repo.FullName, Type: "pr",
					OccurredAt: *p.MergedAt, Date: date, Title: truncateString(p.Title, 300),
					Summary: "merged", RefID: strconv.Itoa(p.Number), URL: p.HTMLURL,
				})
			}
		}
	}

	for iss, err := range restPages[restIssue](ctx, s.Client, base+"/issues", url.Values{
		"state": {"all"}, "sort": {"updated"}, "direction": {"desc"}, "per_page": {"100"},
	}) {
		if err != nil {
			return nil, nil, "", 0, 0, err
		}
		if iss.PullRequest != nil {
			continue
		}
		author := ""
		if iss.User != nil {
			author = iss.User.Login
		}
		labels := make([]string, 0, len(iss.Labels))
		for _, l := range iss.Labels {
			labels = append(labels, l.Name)
		}
		items = append(items, Item{
			ID: "issue:" + strconv.Itoa(iss.Number), RepoFullName: repo.FullName, ItemType: "issue",
			Number: iss.Number, Title: truncateString(iss.Title, 300), State: strings.ToUpper(iss.State),
			Author: author, Labels: labels, URL: iss.HTMLURL, CreatedAt: iss.Created, UpdatedAt: iss.Updated,
		})
		if strings.EqualFold(iss.State, "open") {
			openIssues++
		}
		if date := activityDate(iss.Created); date != "" {
			acts = append(acts, Activity{
				ID: repo.FullName + ":issue-open-" + strconv.Itoa(iss.Number), RepoFullName: repo.FullName, Type: "issue",
				OccurredAt: iss.Created, Date: date, Title: truncateString(iss.Title, 300),
				Summary: "opened by " + author, RefID: strconv.Itoa(iss.Number), URL: iss.HTMLURL,
			})
		}
	}

	commitQuery := url.Values{"since": {yearStart}, "per_page": {"100"}}
	if branch != "" {
		commitQuery.Set("sha", branch)
	}
	for c, err := range restPages[restCommit](ctx, s.Client, base+"/commits", commitQuery) {
		if err != nil {
			return nil, nil, "", 0, 0, err
		}
		occurred := c.Commit.Author.Date
		if occurred == "" {
			occurred = c.Commit.Committer.Date
		}
		title, summary := splitCommitMessage(c.Commit.Message)
		date := activityDate(occurred)
		if date == "" {
			continue
		}
		acts = append(acts, Activity{
			ID: repo.FullName + ":commit-" + c.SHA, RepoFullName: repo.FullName, Type: "commit",
			OccurredAt: occurred, Date: date, Title: title, Summary: summary, RefID: c.SHA, URL: c.HTMLURL,
		})
	}
	return items, acts, branch, openPRs, openIssues, nil
}

func splitCommitMessage(message string) (title, summary string) {
	lines := strings.SplitN(strings.TrimSpace(message), "\n", 2)
	title = truncateString(strings.TrimSpace(lines[0]), 200)
	if len(lines) == 2 {
		summary = truncateString(strings.TrimSpace(lines[1]), 400)
	}
	return title, summary
}

func activityDate(ts string) string {
	if ts == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.UTC().Format("2006-01-02")
	}
	if len(ts) >= 10 && ts[4] == '-' && ts[7] == '-' {
		return ts[:10]
	}
	return ""
}
