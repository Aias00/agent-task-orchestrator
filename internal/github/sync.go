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
	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		rs := RepoSync{Repo: repo.Alias, FullName: repo.FullName}
		items, acts, branch, openPRs, openIssues, err := s.syncRepo(ctx, repo, yearStart)
		if err != nil {
			rs.Status = "error"
			rs.Error = truncateString(err.Error(), 300)
			_ = s.Store.MarkSyncError(ctx, "repo:"+repo.FullName, rs.Error)
			result.Repos = append(result.Repos, rs)
			continue
		}
		if branch == "" {
			branch = repo.DefaultBranch
		}
		if err := s.Store.ReplaceRepoSnapshot(ctx, repo.FullName, branch, items, acts, openPRs, openIssues, syncedAt); err != nil {
			rs.Status = "error"
			rs.Error = truncateString(err.Error(), 300)
			_ = s.Store.MarkSyncError(ctx, "repo:"+repo.FullName, rs.Error)
			result.Repos = append(result.Repos, rs)
			continue
		}
		rs.Status = "success"
		rs.Items = len(items)
		rs.Activities = len(acts)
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
	if err = s.Client.get(ctx, base, nil, &meta); err != nil {
		return nil, nil, "", 0, 0, err
	}
	branch = meta.DefaultBranch
	if branch == "" {
		branch = repo.DefaultBranch
	}

	var pulls []restPull
	if err = s.Client.get(ctx, base+"/pulls", url.Values{
		"state": {"all"}, "sort": {"updated"}, "direction": {"desc"}, "per_page": {"50"},
	}, &pulls); err != nil {
		return nil, nil, "", 0, 0, err
	}
	for _, p := range pulls {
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
		items = append(items, Item{
			ID: "pr:" + strconv.Itoa(p.Number), RepoFullName: repo.FullName, ItemType: "pr",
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

	var issues []restIssue
	if err = s.Client.get(ctx, base+"/issues", url.Values{
		"state": {"all"}, "sort": {"updated"}, "direction": {"desc"}, "per_page": {"50"},
	}, &issues); err != nil {
		return nil, nil, "", 0, 0, err
	}
	for _, iss := range issues {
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

	var commits []restCommit
	commitQuery := url.Values{"since": {yearStart}, "per_page": {"100"}}
	if branch != "" {
		commitQuery.Set("sha", branch)
	}
	if err = s.Client.get(ctx, base+"/commits", commitQuery, &commits); err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != 409 {
			return nil, nil, "", 0, 0, err
		}
		commits = nil
	}
	for _, c := range commits {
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

const projectsV2Query = `query($first: Int!, $cursor: String) {
  viewer {
    projectsV2(first: $first, after: $cursor) {
      pageInfo { hasNextPage endCursor }
      nodes {
        id
        title
        items(first: 100) {
          nodes {
            id
            content {
              __typename
              ... on Issue { number title url updatedAt repository { nameWithOwner } }
              ... on PullRequest { number title url updatedAt repository { nameWithOwner } }
              ... on DraftIssue { title updatedAt }
            }
            fieldValues(first: 20) {
              nodes {
                ... on ProjectV2ItemFieldSingleSelectValue { name field { ... on ProjectV2SingleSelectField { name } } }
                ... on ProjectV2ItemFieldIterationValue { title field { ... on ProjectV2IterationField { name } } }
              }
            }
          }
        }
      }
    }
  }
}`

type gqlFieldValue struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	Field *struct {
		Name string `json:"name"`
	} `json:"field"`
}

type projectsResponse struct {
	Viewer struct {
		ProjectsV2 struct {
			PageInfo struct {
				HasNextPage bool   `json:"hasNextPage"`
				EndCursor   string `json:"endCursor"`
			} `json:"pageInfo"`
			Nodes []struct {
				ID    string `json:"id"`
				Title string `json:"title"`
				Items struct {
					Nodes []struct {
						ID      string `json:"id"`
						Content *struct {
							Typename   string `json:"__typename"`
							Number     int    `json:"number"`
							Title      string `json:"title"`
							URL        string `json:"url"`
							UpdatedAt  string `json:"updatedAt"`
							Repository *struct {
								NameWithOwner string `json:"nameWithOwner"`
							} `json:"repository"`
						} `json:"content"`
						FieldValues struct {
							Nodes []gqlFieldValue `json:"nodes"`
						} `json:"fieldValues"`
					} `json:"nodes"`
				} `json:"items"`
			} `json:"nodes"`
		} `json:"projectsV2"`
	} `json:"viewer"`
}

func (s *Syncer) syncProjects(ctx context.Context) ([]ProjectItem, string) {
	projects := []ProjectItem{}
	cursor := ""
	for page := 0; page < 3; page++ {
		vars := map[string]any{"first": 20}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		var resp projectsResponse
		if err := s.Client.graphql(ctx, projectsV2Query, vars, &resp); err != nil {
			return projects, "Projects v2 sync skipped: " + truncateString(err.Error(), 200)
		}
		for _, p := range resp.Viewer.ProjectsV2.Nodes {
			for _, it := range p.Items.Nodes {
				pi := ProjectItem{ID: it.ID, ProjectID: p.ID, ProjectTitle: truncateString(p.Title, 200)}
				if it.Content != nil {
					pi.ContentType = it.Content.Typename
					pi.ContentNumber = it.Content.Number
					pi.Title = truncateString(it.Content.Title, 300)
					pi.URL = it.Content.URL
					pi.UpdatedAt = it.Content.UpdatedAt
					if it.Content.Repository != nil {
						pi.RepoFullName = it.Content.Repository.NameWithOwner
					}
				}
				for _, fv := range it.FieldValues.Nodes {
					if fv.Field == nil {
						continue
					}
					switch fv.Field.Name {
					case "Status":
						pi.StatusName = fv.Name
					case "Priority":
						pi.Priority = fv.Name
					case "Iteration":
						pi.Iteration = fv.Title
					}
				}
				projects = append(projects, pi)
			}
		}
		pi := resp.Viewer.ProjectsV2.PageInfo
		if !pi.HasNextPage || pi.EndCursor == "" {
			break
		}
		cursor = pi.EndCursor
	}
	return projects, ""
}
