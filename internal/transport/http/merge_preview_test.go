package http

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type previewIssueAccess struct {
	ports.ProjectQueries
	ports.ProjectWorkbenchService
	rechecked int
}

func (*previewIssueAccess) IssueTaskContext(ctx context.Context, _ ports.Caller, _ ports.IssueID, _ ports.TaskTarget, _ ports.Operation) (context.Context, error) {
	return ctx, nil
}

func (p *previewIssueAccess) AuthorizeIssueTask(context.Context, ports.Caller, ports.IssueID, ports.TaskTarget, ports.Operation) error {
	p.rechecked++
	return nil
}

type previewReloadQueries struct {
	stallReloadQueries
	last ports.MergePreviewQuery
}

func (q *previewReloadQueries) Evidence(_ context.Context, _ ports.Caller, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	q.count++
	q.last = *req.Preview
	report := `{"merge_preview":{"candidates":[{"commit_oid":"private-candidate"}]}}`
	if q.last.Mode == "scope" {
		report = `{"members":{"private-member":"fixture"},"scope_comparisons":[{"overlaps":[{"path":"private-path"}]}]}`
	}
	if q.fire != nil {
		q.fire()
	}
	return ports.EvidenceView{Target: ports.TaskBinding{ID: req.Target.TaskID}, Section: *req.Section, Document: []byte(report)}, nil
}

func TestWorkbenchMergePolicyDuringRead(t *testing.T) {
	const root = "task-00000000000000000000000000000001"
	const issue = "issue-00000000000000000000000000000001"
	for _, route := range []string{"direct", "issue"} {
		for _, mode := range []string{"scope", "pair", "ordered_dependencies"} {
			for _, cached := range []bool{false, true} {
				if cached && mode == "scope" {
					continue
				}
				name := route + "/" + mode + "/fresh"
				if cached {
					name = route + "/" + mode + "/cached"
				}
				t.Run(name, func(t *testing.T) {
					svc, _ := testBrowserService()
					svc.Config.ExecutionBoardEnabled = true
					store := auth.NewConfigStore(svc.Config)
					svc.ConfigSource = store.Current
					q := &previewReloadQueries{}
					links := &previewIssueAccess{}
					svc.Gateway.Backend.Authorizer = q
					svc.Gateway.Backend.Projector = presentation.New()
					svc.Gateway.Backend.Workbench = links
					svc.Gateway.Backend.ProjectQueries = links
					svc.Gateway.Backend.Queries = q
					h := svc.NewHandler()
					path := workbenchAPIPath + "tasks/" + root + "/evidence?section=merge_preview"
					if route == "issue" {
						path = workbenchAPIPath + "issues/" + issue + "/tasks/" + root + "?operation=evidence&section=merge_preview"
					}
					path += "&preview_mode=" + mode
					if cached {
						path += "&preview_cache=only"
					}
					if mode == "pair" {
						path += "&left=" + strings.Repeat("1", 40) + "&right=" + strings.Repeat("2", 40)
					}
					read := func(ok bool) {
						t.Helper()
						cookie, _ := mintTestCookie(t, newTaskBrowser(svc, ""), store.Current().Principals["alice"])
						before := q.count
						w := sendBrowserRequest(h, path, nil, cookie)
						body := w.Body.String()
						if q.count != before+1 || q.last.Mode != mode || q.last.Cached != cached {
							t.Fatalf("missing read: %d %s", w.Code, body)
						}
						if ok {
							if w.Code != http.StatusOK || !strings.Contains(body, "private-") {
								t.Fatalf("authorized read: %d %s", w.Code, body)
							}
						} else if w.Code < 400 || strings.Contains(body, "private-") || strings.Contains(body, "merge_preview") || strings.Contains(body, "members") {
							t.Fatalf("leaked across policy change: %d %s", w.Code, body)
						}
					}
					read(true)
					for _, revoke := range []string{"principal", "repository"} {
						q.fire = func() {
							next := store.Current()
							next.Principals = maps.Clone(next.Principals)
							if revoke == "principal" {
								delete(next.Principals, "alice")
							} else {
								p := next.Principals["alice"]
								p.Repos = map[ports.RepoAlias]bool{"other": true}
								next.Principals["alice"] = p
							}
							store.Swap(next)
						}
						read(false)
						store.Swap(svc.Config)
					}
					if route == "issue" && links.rechecked == 0 {
						t.Fatal("issue authorization not rechecked")
					}
				})
			}
		}
	}
}
