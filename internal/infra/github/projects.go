package github

import (
	"context"
	"errors"
)

// Fetch the displayed fields by name so their order in a project does not matter.
const projectItemFields = `
  pageInfo { hasNextPage endCursor }
  nodes {
    id
    content {
      __typename
      ... on Issue { number title url updatedAt repository { nameWithOwner } }
      ... on PullRequest { number title url updatedAt repository { nameWithOwner } }
      ... on DraftIssue { title updatedAt }
    }
    status: fieldValueByName(name: "Status") { ... on ProjectV2ItemFieldSingleSelectValue { name } }
    priority: fieldValueByName(name: "Priority") { ... on ProjectV2ItemFieldSingleSelectValue { name } }
    iteration: fieldValueByName(name: "Iteration") { ... on ProjectV2ItemFieldIterationValue { title } }
  }`

const projectsV2Query = `query($cursor: String) {
  viewer {
    projectsV2(first: 20, after: $cursor) {
      pageInfo { hasNextPage endCursor }
      nodes { id title items(first: 100) { ` + projectItemFields + ` } }
    }
  }
}`

const projectItemsQuery = `query($id: ID!, $cursor: String!) {
  node(id: $id) {
    ... on ProjectV2 { items(first: 100, after: $cursor) { ` + projectItemFields + ` } }
  }
}`

type pageInfo struct {
	HasNextPage bool
	EndCursor   string
}

func (p pageInfo) next(seen map[string]bool) (string, error) {
	if !p.HasNextPage {
		return "", nil
	}
	if p.EndCursor == "" || seen[p.EndCursor] {
		return "", errors.New("invalid GitHub project cursor")
	}
	seen[p.EndCursor] = true
	return p.EndCursor, nil
}

type projectPage struct {
	PageInfo pageInfo
	Nodes    []struct {
		ID, Title string
		Items     *itemPage
	}
}

type itemPage struct {
	PageInfo pageInfo
	Nodes    []struct {
		ID      string
		Content *struct {
			Typename              string `json:"__typename"`
			Number                int
			Title, URL, UpdatedAt string
			Repository            *struct{ NameWithOwner string }
		}
		Status, Priority struct{ Name string }
		Iteration        struct{ Title string }
	}
}

func (s *Syncer) syncProjects(ctx context.Context) ([]ProjectItem, string) {
	var out []ProjectItem
	seen := map[string]bool{}
	var cursor string
	for {
		var resp struct {
			Viewer struct{ ProjectsV2 *projectPage }
		}
		vars := map[string]any{}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		if err := s.Client.graphql(ctx, projectsV2Query, vars, &resp); err != nil {
			return nil, projectWarning(err)
		}
		page := resp.Viewer.ProjectsV2
		if page == nil {
			return nil, projectWarning(errors.New("missing projects page"))
		}
		for _, p := range page.Nodes {
			items, err := s.projectItems(ctx, p.ID, p.Title, p.Items)
			if err != nil {
				return nil, projectWarning(err)
			}
			out = append(out, items...)
		}
		next, err := page.PageInfo.next(seen)
		if err != nil {
			return nil, projectWarning(err)
		}
		if next == "" {
			return out, ""
		}
		cursor = next
	}
}

func projectWarning(err error) string {
	return "Projects v2 sync skipped: " + truncateString(err.Error(), 200)
}

func (s *Syncer) projectItems(ctx context.Context, id, title string, page *itemPage) ([]ProjectItem, error) {
	var items []ProjectItem
	seen := map[string]bool{}
	for page != nil {
		for _, it := range page.Nodes {
			pi := ProjectItem{ID: it.ID, ProjectID: id, ProjectTitle: truncateString(title, 200),
				StatusName: it.Status.Name, Priority: it.Priority.Name, Iteration: it.Iteration.Title}
			if c := it.Content; c != nil {
				pi.ContentType, pi.ContentNumber = c.Typename, c.Number
				pi.Title, pi.URL, pi.UpdatedAt = truncateString(c.Title, 300), c.URL, c.UpdatedAt
				if c.Repository != nil {
					pi.RepoFullName = c.Repository.NameWithOwner
				}
			}
			items = append(items, pi)
		}
		next, err := page.PageInfo.next(seen)
		if err != nil {
			return nil, err
		}
		if next == "" {
			return items, nil
		}
		var resp struct{ Node struct{ Items *itemPage } }
		if err := s.Client.graphql(ctx, projectItemsQuery, map[string]any{"id": id, "cursor": next}, &resp); err != nil {
			return nil, err
		}
		page = resp.Node.Items
	}
	return nil, errors.New("missing project items page")
}
