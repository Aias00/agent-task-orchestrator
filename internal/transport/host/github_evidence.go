package host

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/github"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// The receiver owns its journal. Only the configured loopback management
// endpoint receives its bearer, never a PR-provided URL or a redirect.
type githubAssociations struct {
	port  int
	token string
}

func (a githubAssociations) tasks(ctx context.Context, repo ports.RepoAlias, e github.PREvidence) ([]ports.TaskID, bool) {
	if a.port == 0 || a.token == "" {
		return nil, false
	}
	params := url.Values{"repo": {string(repo)}, "full_name": {e.RepoFullName}, "pr": {strconv.Itoa(e.Number)}}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/manage/github/associations?", a.port) + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, false
	}
	var data struct {
		Truncated    bool `json:"truncated"`
		Associations []struct {
			Repo     ports.RepoAlias `json:"repo"`
			FullName string          `json:"full_name"`
			Kind     string          `json:"subject_kind"`
			Number   int             `json:"subject_number"`
			Task     ports.TaskID    `json:"task_id"`
		} `json:"associations"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&data) != nil {
		return nil, false
	}
	seen := map[ports.TaskID]bool{}
	var ids []ports.TaskID
	for _, a := range data.Associations {
		if contract.ValidID(string(a.Task), "task") && a.Repo == repo && strings.EqualFold(a.FullName, e.RepoFullName) && a.Kind == "pr" && a.Number == e.Number && !seen[a.Task] {
			ids = append(ids, a.Task)
			seen[a.Task] = true
		}
	}
	return ids, data.Truncated
}

type prDetail struct {
	github.PREvidence
	Partial  bool                  `json:"internal_partial,omitempty"`
	Internal []presentation.PRTask `json:"internal"`
}

func (q *LocalQueries) githubProjection(cfg auth.Config) func(context.Context, ports.Caller, ports.RepoAlias, github.PREvidence) any {
	reader := githubAssociations{port: cfg.GitHub.WebhookPort, token: cfg.Principals[cfg.GitHub.WebhookPrincipal].Token}
	return func(ctx context.Context, c ports.Caller, repo ports.RepoAlias, e github.PREvidence) any {
		out := prDetail{PREvidence: e, Internal: []presentation.PRTask{}}
		if reader.port == 0 || q.authorize(ctx, c, ports.OpStatus, nil, &repo) != nil {
			return out
		}
		head := e.HeadSHA
		// An unavailable sample may carry the previous SHA for history.
		// Partial reviews or checks can still have a freshly observed head.
		if e.SyncedAt == "" || e.Reason == "head_changed" || e.Reason == "missing_head" || e.Reason == "sync_error" || e.Reason == "missing_pr" {
			head = ""
		}
		ids, partial := reader.tasks(ctx, repo, e)
		for _, id := range ids {
			if ctx.Err() != nil {
				partial = true
				break
			}
			target := ports.TaskTarget{TaskID: id}
			scope, err := q.authorizeScope(ctx, c, ports.OpStatus, &target, &repo)
			if err != nil || scope.Task == nil || scope.Task.ID != id || scope.Repo == nil ||
				scope.Repo.Alias != repo || !repoMatches(*scope.Repo, scope.Task.Repository) {
				continue
			}
			item, ok := q.prTask(ctx, *scope.Task, head)
			if !ok {
				partial = true
				continue
			}
			if auth.PolicyCurrent(ctx) {
				out.Internal = append(out.Internal, item)
			}
		}
		// Suppress coverage metadata when no task is visible.
		out.Partial = len(out.Internal) > 0 && partial
		return out
	}
}

// Read only the status sources needed by the comparison. Fence the independent
// review and verification snapshots against a concurrent task revision.
func (q *LocalQueries) prTask(ctx context.Context, target ports.TaskBinding, head string) (presentation.PRTask, bool) {
	var empty presentation.PRTask
	row, active, err := q.Store.WatchdogTarget(ctx, target.ID)
	if err != nil || row.Summary.Task.ID != target.ID || !record.Equal(row.Summary.Task.Generation, target.Generation) || !repoMatches(row.Summary.Task.Repository, target.Repository) {
		return empty, false
	}
	checks, criteria, err := q.Store.VerificationSnapshot(ctx, row.Summary.Task, false)
	if err != nil {
		return empty, false
	}
	var verified *ports.RunID
	if row.Product != nil {
		verified = &row.Product.Run.RunID
	}
	review, panel, err := q.Store.StatusReviews(ctx, row, verified)
	if err != nil {
		return empty, false
	}
	latest, run, err := q.Store.WatchdogTarget(ctx, target.ID)
	if err != nil || !repoMatches(latest.Summary.Task.Repository, target.Repository) || latest.Revision != row.Revision ||
		!record.Equal(runID(active), runID(run)) || !record.Equal(latest.Summary.Task.Generation, row.Summary.Task.Generation) {
		return empty, false
	}
	return presentation.PRTaskEvidence(row, active, checks, criteria, review, panel, head), true
}
