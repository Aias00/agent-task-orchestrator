package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	evidenceBatchSize   = 20
	maxEvidenceRequests = 20
	maxExtraPages       = 3
)

const reviewFields = `reviews(first:50%s) {
 totalCount pageInfo { hasNextPage endCursor }
 nodes { id author { login ... on Node { id } } state commit { oid } submittedAt bodyText }
}`

const checkFields = `statusCheckRollup {
 state contexts(first:50%s) {
  totalCount pageInfo { hasNextPage endCursor }
  nodes {
   __typename
   ... on CheckRun {
    id databaseId externalId name status conclusion startedAt completedAt detailsUrl
    checkSuite { app { id slug } workflowRun { databaseId workflow { id } } }
   }
   ... on StatusContext { id context state createdAt targetUrl creator { login ... on Node { id } } }
  }
 }
}`

type connection[T any] struct {
	TotalCount *int
	PageInfo   *struct {
		HasNextPage *bool
		EndCursor   string
	}
	Nodes []T
}

type reviewNode struct {
	ID, State, SubmittedAt, BodyText string
	Author                           struct{ ID, Login string }
	Commit                           struct{ OID string }
}

type contextNode struct {
	Kind                                                             string `json:"__typename"`
	ID, Name, Status, Conclusion, StartedAt, CompletedAt, DetailsURL string
	Context, State, CreatedAt, TargetURL                             string
	DatabaseID                                                       json.Number
	ExternalID                                                       string
	Creator                                                          struct{ ID, Login string }
	CheckSuite                                                       struct {
		App         struct{ ID, Slug string }
		WorkflowRun struct {
			DatabaseID json.Number
			Workflow   struct{ ID string }
		}
	}
}

type pullNode struct {
	Number                                int
	HeadRefOid, ReviewDecision, UpdatedAt string
	Reviews                               *connection[reviewNode]
	Commits                               struct {
		PageInfo *pageInfo
		Nodes    []struct {
			Commit struct {
				OID               string
				StatusCheckRollup *struct {
					State    string
					Contexts *connection[contextNode]
				}
			}
		}
	}
}

type evidenceBudget struct {
	client *Client
	calls  int
	stop   string
}

func alias(number int) string { return "pr" + strconv.Itoa(number) }

// Each request selects only the connections whose cursors it advances.
// A recheck repeats the first pages to compare their available change markers.
func (b *evidenceBudget) fetch(ctx context.Context, repo string, numbers []int, reviews, checks bool, cursor string) (map[string]*pullNode, string) {
	if b.stop != "" {
		return nil, b.stop
	}
	if b.calls >= maxEvidenceRequests {
		return nil, "graphql_cost_limit"
	}
	owner, name, ok := splitFullName(repo)
	if !ok {
		return nil, "invalid_repo"
	}
	vars := map[string]any{"owner": owner, "name": name}
	params := "$owner:String!, $name:String!"
	after := ""
	if cursor != "" {
		params += ", $after:String!"
		vars["after"] = cursor
		after = ", after:$after"
	}
	var q strings.Builder
	fmt.Fprintf(&q, "query PREvidence(%s){ rateLimit { cost remaining resetAt } repository(owner:$owner,name:$name){", params)
	for _, n := range numbers {
		fmt.Fprintf(&q, "%s:pullRequest(number:%d){ number headRefOid reviewDecision updatedAt ", alias(n), n)
		if reviews {
			fmt.Fprintf(&q, reviewFields, after)
		}
		q.WriteString(" commits(last:1){ pageInfo { hasPreviousPage startCursor } nodes { commit { oid ")
		if checks {
			fmt.Fprintf(&q, checkFields, after)
		}
		q.WriteString(" } } } } ")
	}
	q.WriteString("} }")
	var data struct {
		RateLimit *struct {
			Cost, Remaining *int
			ResetAt         string
		}
		Repository map[string]*pullNode
	}
	b.calls++
	err := b.client.graphql(ctx, q.String(), vars, &data)
	if data.RateLimit == nil || data.RateLimit.Remaining == nil {
		b.stop = "rate_limit_unknown"
	} else if *data.RateLimit.Remaining < 200 {
		b.stop = "rate_limit"
	}
	if err != nil {
		var api *APIError
		if errors.As(err, &api) {
			if api.Status == 403 || api.Status == 401 {
				b.stop = "permission_denied"
				return data.Repository, b.stop
			}
			if api.Status == 429 {
				b.stop = "rate_limit"
				return data.Repository, b.stop
			}
			if api.Status == 0 {
				return data.Repository, "graphql_error"
			}
		}
		return data.Repository, "sync_error"
	}
	if b.stop == "rate_limit_unknown" {
		return data.Repository, b.stop
	}
	return data.Repository, ""
}

func (e *PREvidence) matches(p *pullNode) bool {
	if p == nil || p.Number != e.Number {
		e.incomplete("missing_pr")
		return false
	}
	if e.HeadSHA == "" || p.HeadRefOid == "" || len(p.Commits.Nodes) != 1 || p.Commits.Nodes[0].Commit.OID == "" {
		e.incomplete("missing_head")
		return false
	}
	if p.HeadRefOid != e.HeadSHA || p.Commits.Nodes[0].Commit.OID != e.HeadSHA {
		e.incomplete("head_changed")
		return false
	}
	if p.Commits.PageInfo == nil {
		e.incomplete("commits_truncated")
	}
	return true
}

type progress struct {
	cursor              string
	total, count, pages int
	seen                map[string]bool
	ids                 map[string]bool
}

func advance[T any](e *PREvidence, pg *progress, kind string, c *connection[T], add func(T) string) {
	pg.cursor = ""
	if c == nil || c.Nodes == nil || c.PageInfo == nil || c.TotalCount == nil {
		e.incomplete(kind + "_truncated")
		if c == nil {
			return
		}
	}
	if pg.seen == nil {
		pg.seen = map[string]bool{}
		pg.ids = map[string]bool{}
		if c.TotalCount != nil {
			pg.total = *c.TotalCount
		}
	} else if c.TotalCount != nil && *c.TotalCount != pg.total {
		e.incomplete(kind + "_changed")
	}
	for _, n := range c.Nodes {
		id := add(n)
		if id == "" || pg.ids[id] {
			e.incomplete(kind + "_identity_unknown")
		}
		pg.ids[id] = true
		pg.count++
	}
	if c.PageInfo == nil || c.TotalCount == nil {
		return
	}
	if c.PageInfo.HasNextPage == nil {
		e.incomplete(kind + "_truncated")
		return
	}
	info := pageInfo{HasNextPage: *c.PageInfo.HasNextPage, EndCursor: c.PageInfo.EndCursor}
	next, err := info.next(pg.seen)
	switch {
	case err != nil || next != "" && strings.TrimSpace(next) == "":
		e.incomplete(kind + "_cursor")
	case pg.count > pg.total || (next == "" && pg.count != pg.total) || (next != "" && pg.count >= pg.total):
		e.incomplete(kind + "_truncated")
	case next != "" && pg.pages >= maxExtraPages:
		e.incomplete(kind + "_truncated")
	default:
		pg.cursor = next
	}
}

type sample struct {
	*PREvidence
	first           *pullNode
	reviews, checks progress
	paged           bool
	rollup          string
}

func (s *sample) appendPage(p *pullNode, reviews, checks bool) {
	if reviews {
		advance(s.PREvidence, &s.reviews, "reviews", p.Reviews, func(n reviewNode) string {
			s.Reviews = append(s.Reviews, Review{ID: n.ID, SampleHead: s.HeadSHA, AuthorID: n.Author.ID, Author: n.Author.Login, State: n.State, CommitSHA: n.Commit.OID,
				SubmittedAt: n.SubmittedAt, Dismissed: n.State == "DISMISSED", BodyExcerpt: truncateString(n.BodyText, 200)})
			return n.ID
		})
	}
	if checks {
		rollup := p.Commits.Nodes[0].Commit.StatusCheckRollup
		if rollup == nil {
			s.incomplete("checks_unavailable")
			return
		}
		if rollup.State == "" {
			s.incomplete("rollup_state_missing")
		}
		if s.paged && s.rollup != rollup.State {
			s.incomplete("checks_changed")
		}
		s.rollup = rollup.State
		s.RollupState = rollup.State
		advance(s.PREvidence, &s.checks, "checks", rollup.Contexts, func(n contextNode) string {
			c := Check{ID: n.ID, CommitSHA: s.HeadSHA, Execution: "unknown"}
			switch n.Kind {
			case "CheckRun":
				c.Kind = "check_run"
				c.Name, c.Status, c.Conclusion = n.Name, n.Status, n.Conclusion
				c.StartedAt, c.CompletedAt, c.DetailsURL = n.StartedAt, n.CompletedAt, n.DetailsURL
				c.SourceID = n.CheckSuite.App.ID
				c.WorkflowID = n.CheckSuite.WorkflowRun.Workflow.ID
				c.RunID = n.CheckSuite.WorkflowRun.DatabaseID.String()
				if n.CheckSuite.App.Slug == "github-actions" {
					if c.RunID == "" || c.WorkflowID == "" {
						s.incomplete("workflow_unknown")
					}
					c.databaseID = n.DatabaseID.String()
					c.externalID = n.ExternalID
				}
			case "StatusContext":
				c.Kind = "status_context"
				c.SourceID = n.Creator.ID
				c.Name, c.Status, c.StartedAt, c.DetailsURL = n.Context, n.State, n.CreatedAt, n.TargetURL
			default:
				s.incomplete("unknown_context")
			}
			s.Checks = append(s.Checks, c)
			return n.ID
		})
	}
}

func (s *sample) supplement(ctx context.Context, b *evidenceBudget, reviews bool) {
	pg := &s.checks
	if reviews {
		pg = &s.reviews
	}
	for pg.cursor != "" && s.Complete {
		s.paged = true
		pg.pages++
		nodes, reason := b.fetch(ctx, s.RepoFullName, []int{s.Number}, reviews, !reviews, pg.cursor)
		if reason != "" {
			s.incomplete(reason)
		}
		p := nodes[alias(s.Number)]
		if !s.matches(p) {
			return
		}
		if p.UpdatedAt != s.first.UpdatedAt || p.ReviewDecision != s.ReviewDecision {
			s.incomplete("connections_changed")
		}
		s.appendPage(p, reviews, !reviews)
	}
}

func (s *Syncer) sampleEvidence(ctx context.Context, repo string, heads map[int]string) map[int]*PREvidence {
	return s.fetchEvidence(ctx, repo, heads, &evidenceBudget{client: s.Client}, false)
}

func (s *Syncer) fetchEvidence(ctx context.Context, repo string, heads map[int]string, budget *evidenceBudget, detail bool) map[int]*PREvidence {
	out := make(map[int]*PREvidence, len(heads))
	numbers := make([]int, 0, len(heads))
	for n, sha := range heads {
		e := &PREvidence{RepoFullName: repo, Number: n, EvidenceSummary: EvidenceSummary{
			HeadSHA: sha, Complete: true, HistoryReason: "observed_only", SyncedAt: s.now().UTC().Format(time.RFC3339Nano)}}
		out[n] = e
		if sha == "" {
			e.incomplete("missing_head")
			continue
		}
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)
	var pages []*sample
	for batch := range slices.Chunk(numbers, evidenceBatchSize) {
		nodes, reason := budget.fetch(ctx, repo, batch, true, true, "")
		for _, n := range batch {
			p := nodes[alias(n)]
			a := &sample{PREvidence: out[n], first: p}
			if reason != "" {
				a.incomplete(reason)
			}
			if !a.matches(p) {
				continue
			}
			a.ReviewDecision = p.ReviewDecision
			a.appendPage(p, true, true)
			if a.reviews.cursor != "" || a.checks.cursor != "" {
				pages = append(pages, a)
			}
		}
	}
	var recheck []int
	initial := map[int]*pullNode{}
	for _, a := range pages {
		a.supplement(ctx, budget, true)
		a.supplement(ctx, budget, false)
		if a.paged && a.Complete {
			recheck = append(recheck, a.Number)
			initial[a.Number] = a.first
		}
	}
	for batch := range slices.Chunk(recheck, evidenceBatchSize) {
		nodes, reason := budget.fetch(ctx, repo, batch, true, true, "")
		for _, n := range batch {
			e := out[n]
			if reason != "" {
				e.incomplete(reason)
			}
			p := nodes[alias(n)]
			if !e.matches(p) {
				continue
			}
			if !reflect.DeepEqual(p, initial[n]) {
				e.incomplete("connections_changed")
				(&sample{PREvidence: e}).appendPage(p, true, true)
			}
		}
	}
	for _, e := range out {
		if !e.Complete {
			e.mergeObservations()
		}
		if detail && budget.stop == "" && e.Complete {
			s.jobEvidence(ctx, e, budget)
		}
		if ctx.Err() != nil {
			e.incomplete("sync_error")
		}
		e.evaluate()
	}
	return out
}
