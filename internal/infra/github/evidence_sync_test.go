package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type object = map[string]any

func page(nodes []object, count int, cursor string) object {
	return object{"nodes": nodes, "totalCount": count, "pageInfo": object{"hasNextPage": cursor != "", "endCursor": cursor}}
}

func reviewPage(id string, total int, next string) object {
	return page([]object{{"id": id, "author": object{"id": "author-" + id, "login": "demo"}, "state": "APPROVED",
		"commit": object{"oid": "H"}, "submittedAt": "2026-12-28T13:45:00Z", "bodyText": "ok"}}, total, next)
}

func checkPage(id string, total int, next string) object {
	return page([]object{{"__typename": "CheckRun", "id": id, "name": "build", "databaseId": 47, "externalId": "job-key",
		"status": "COMPLETED", "conclusion": "SUCCESS", "checkSuite": object{"app": object{"id": "A", "slug": "github-actions"},
			"workflowRun": object{"databaseId": 77, "workflow": object{"id": "W"}}}}}, total, next)
}

func pullSample(n int, sha string, reviews, checks object) object {
	return object{"number": n, "headRefOid": sha, "updatedAt": "2026-12-28T16:00:00Z", "reviewDecision": "REVIEW_REQUIRED", "reviews": reviews,
		"commits": object{"pageInfo": object{"hasPreviousPage": false}, "nodes": []object{{"commit": object{"oid": sha,
			"statusCheckRollup": object{"state": "SUCCESS", "contexts": checks}}}}}}
}

type queryRequest struct {
	Query     string
	Variables map[string]string
}

var prSelections = regexp.MustCompile(`pr([0-9]+):pullRequest\(number:([0-9]+)\)`)

func answer(t *testing.T, w http.ResponseWriter, q queryRequest, remaining int, partial bool, node func(int) object) {
	t.Helper()
	repo := object{}
	matches := prSelections.FindAllStringSubmatch(q.Query, -1)
	if len(matches) == 0 || len(matches) > 20 || !strings.Contains(q.Query, "rateLimit") || !strings.Contains(q.Query, "pageInfo") || !strings.Contains(q.Query, "commits(last:1)") {
		t.Errorf("invalid query %s", q.Query)
	}
	for _, m := range matches {
		if m[1] != m[2] {
			t.Error("incorrect alias")
		}
		n, _ := strconv.Atoi(m[1])
		if p := node(n); p != nil {
			repo[alias(n)] = p
		}
	}
	body := object{"data": object{"repository": repo, "rateLimit": object{"cost": 1, "remaining": remaining, "resetAt": "2026-12-28T18:00:00Z"}}}
	if partial {
		body["errors"] = []object{{"message": "partial"}}
	}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Error(err)
	}
}

func TestEvidencePaging(t *testing.T) {
	for _, tc := range []struct {
		name   string
		calls  int
		reason string
	}{
		{"ok", 4, ""}, {"head", 2, "head_changed"}, {"final_head", 4, "head_changed"}, {"cursor", 2, "reviews_cursor"},
		{"checks", 5, "checks_truncated"}, {"reviews", 4, "reviews_truncated"}, {"loop", 2, "reviews_cursor"},
		{"rate", 1, "rate_limit"}, {"missing", 1, "missing_pr"}, {"partial", 1, "graphql_error"},
		{"change", 4, "connections_changed"}, {"total", 2, "reviews_changed"}, {"duplicate", 2, "reviews_identity_unknown"},
		{"initial_head", 1, "head_changed"}, {"error", 1, "permission_denied"}, {"omitted", 1, "reviews_truncated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if tc.name == "error" {
					http.Error(w, "denied", 403)
					return
				}
				var q queryRequest
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)
				}
				remaining := 400
				if tc.name == "rate" {
					remaining = 199
				}
				answer(t, w, q, remaining, tc.name == "partial", func(n int) object {
					head := "H"
					if tc.name == "initial_head" || tc.name == "head" && calls == 2 || tc.name == "final_head" && calls == 4 {
						head = "B"
					}
					a, b := reviewPage("a", 2, "r"), checkPage("b", 2, "c")
					cursor := q.Variables["after"]
					if cursor == "r" {
						a = reviewPage("d", 2, "")
					}
					if cursor == "c" {
						b = checkPage("e", 2, "")
					}
					switch tc.name {
					case "missing":
						return nil
					case "omitted":
						delete(a, "pageInfo")
					case "cursor":
						if calls == 2 {
							a = reviewPage("d", 2, " ")
						}
					case "loop":
						if calls == 2 {
							a = reviewPage("d", 2, "r")
						}
					case "duplicate":
						if calls == 2 {
							a = reviewPage("a", 2, "")
						}
					case "total":
						if calls == 2 {
							a = reviewPage("d", 3, "")
						}
					case "change":
						if calls == 4 {
							a = reviewPage("z", 2, "r")
						}
					case "checks":
						b = checkPage(strconv.Itoa(calls), 9, strconv.Itoa(calls))
					case "reviews":
						a = reviewPage(strconv.Itoa(calls), 9, strconv.Itoa(calls))
					}
					return pullSample(n, head, a, b)
				})
			}))
			defer server.Close()
			syncer := Syncer{Client: NewClient("fixture", server.Client())}
			syncer.Client.APIBase = server.URL
			e := syncer.sampleEvidence(t.Context(), "acme/demo", map[int]string{42: "H"})[42]
			if calls != tc.calls || e.Complete != (tc.reason == "") || e.Reason != tc.reason {
				t.Fatalf("calls=%d %+v", calls, e)
			}
			if tc.reason == "" && (len(e.Reviews) != 2 || len(e.Checks) != 2 || e.ReviewStatus != "approved_current" || e.CheckStatus != "passed" || e.HistoryComplete) {
				t.Fatal(e)
			}
			if tc.reason != "" && (e.CheckStatus == "passed" || e.ReviewStatus == "approved_current") {
				t.Fatal(e)
			}
		})
	}
}

func TestEvidenceRequestBudget(t *testing.T) {
	for _, tc := range []struct {
		name             string
		remaining, calls int
		reason           string
	}{
		{"heavy", 500, 20, "graphql_cost_limit"}, {"rate", 199, 1, "rate_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var q queryRequest
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)
				}
				answer(t, w, q, tc.remaining, false, func(n int) object {
					return pullSample(n, "H", reviewPage("r", 2, "after"), checkPage("c", 1, ""))
				})
			}))
			defer server.Close()
			s := Syncer{Client: NewClient("fixture", server.Client())}
			s.Client.APIBase = server.URL
			heads := map[int]string{}
			for n := 1; n <= 50; n++ {
				heads[n] = "H"
			}
			samples := s.sampleEvidence(t.Context(), "acme/demo", heads)
			if calls != tc.calls || len(samples) != 50 {
				t.Fatal(calls)
			}
			gaps := 0
			for _, e := range samples {
				if e.Complete || e.Reason == "" {
					t.Fatal(e)
				}
				if e.Reason == tc.reason {
					gaps++
				}
			}
			if gaps == 0 {
				t.Fatal("missing budget reason")
			}
		})
	}
}

func TestPartialGraphQLPreservesBlockers(t *testing.T) {
	svc := seeded(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/demo/pulls/12" {
			_, _ = w.Write([]byte(`{"number":12,"state":"open","head":{"sha":"H"}}`))
			return
		}
		if r.URL.Path != "/graphql" {
			t.Errorf("unexpected path %q", r.URL.Path)
			return
		}
		var q queryRequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		answer(t, w, q, 200, true, func(n int) object {
			reviews := reviewPage("block", 1, "")
			reviews["nodes"].([]object)[0]["state"] = "CHANGES_REQUESTED"
			checks := checkPage("failure", 1, "")
			checks["nodes"].([]object)[0]["conclusion"] = "FAILURE"
			return pullSample(n, "H", reviews, checks)
		})
	}))
	defer server.Close()
	svc.client.APIBase = server.URL
	e, err := svc.RefreshPREvidence(t.Context(), demo, demo, "demo", 12)
	if err != nil {
		t.Fatal(err)
	}
	if e.Complete || !e.ChangesRequested || e.Reason != "graphql_error" || e.CheckStatus != "unknown_incomplete" ||
		len(e.Checks) != 1 || e.Checks[0].Result != "failed" || e.Checks[0].Latest != nil {
		t.Fatalf("%+v", e)
	}
}

func TestFiftyOpenPullsCost(t *testing.T) {
	svc, fake, _ := newTestService(t)
	ctx := context.Background()
	allow := []string{"demo"}
	if _, err := svc.Add(ctx, allow, "demo", ""); err != nil {
		t.Fatal(err)
	}
	fake.pulls = nil
	for n := 50; n > 0; n-- {
		fake.pulls = append(fake.pulls, object{"number": n, "state": "open", "title": "example"})
	}
	if _, err := svc.Sync(ctx, allow, "demo"); err != nil {
		t.Fatal(err)
	}
	previous := len(fake.calls)
	for _, p := range fake.pulls {
		p["head"] = object{"sha": "H"}
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			var q queryRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				t.Error(err)
			}
			if strings.Contains(q.Query, "query PREvidence") {
				calls++
				answer(t, w, q, 500, false, func(n int) object { return pullSample(n, "H", reviewPage("r", 1, ""), checkPage("c", 1, "")) })
				return
			}
		}
		fake.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()
	fake.calls = nil
	svc.client.APIBase = srv.URL
	result, err := svc.Sync(ctx, allow, "demo")
	if err != nil || result.Repos[0].Status != "success" || len(fake.calls) != previous || calls != 3 {
		t.Fatalf("baseline=%d got=%v extra=%d result=%+v err=%v", previous, fake.calls, calls, result, err)
	}
	items, err := svc.store.Items(ctx, []string{"acme/demo"})
	if err != nil || len(items) != 51 {
		t.Fatalf("%v %d", err, len(items))
	}
	for _, it := range items {
		if it.ItemType != "pr" {
			if it.Evidence != nil {
				t.Fatal("issue has evidence")
			}
			continue
		}
		if it.Evidence == nil || !it.Evidence.Complete || it.Evidence.CheckStatus != "passed" || it.Evidence.ReviewDecision != "REVIEW_REQUIRED" || it.Evidence.HistoryComplete {
			t.Fatalf("%+v", it.Evidence)
		}
	}
}

func TestChangedConnectionsKeepObservedBlockers(t *testing.T) {
	for _, change := range []string{"review_total", "check_total", "updated", "decision", "rollup", "recheck", "partial", "missing_rollup"} {
		t.Run(change, func(t *testing.T) {
			svc := seeded(t)
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var q queryRequest
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)
				}
				answer(t, w, q, 500, change == "partial" && calls == 4, func(n int) object {
					a, b := reviewPage("r", 2, "rnext"), checkPage("c", 2, "cnext")
					switch q.Variables["after"] {
					case "rnext":
						a = reviewPage("second", 2, "")
						if change == "review_total" {
							a["totalCount"] = 3
						}
						if change == "review_total" || change == "updated" || change == "decision" {
							a["nodes"].([]object)[0]["state"] = "CHANGES_REQUESTED"
						}
					case "cnext":
						b = checkPage("second", 2, "")
						if change == "check_total" {
							b["totalCount"] = 3
						}
						if change == "check_total" || change == "rollup" {
							b["nodes"].([]object)[0]["conclusion"] = "FAILURE"
						}
					}
					if calls == 4 {
						a["nodes"].([]object)[0]["state"] = "CHANGES_REQUESTED"
						b["nodes"].([]object)[0]["conclusion"] = "FAILURE"
					}
					p := pullSample(n, "H", a, b)
					if calls == 2 && change == "updated" {
						p["updatedAt"] = "changed"
					}
					if calls == 2 && change == "decision" {
						p["reviewDecision"] = "CHANGES_REQUESTED"
					}
					rollup := p["commits"].(object)["nodes"].([]object)[0]["commit"].(object)["statusCheckRollup"].(object)
					if calls == 3 && change == "rollup" {
						rollup["state"] = "FAILURE"
					}
					if change == "missing_rollup" {
						delete(rollup, "state")
					}
					return p
				})
			}))
			defer server.Close()
			svc.client.APIBase = server.URL
			e := (&Syncer{Client: svc.client}).sampleEvidence(t.Context(), "acme/demo", map[int]string{12: "H"})[12]
			base, err := svc.store.baseline(t.Context(), e.RepoFullName, 12)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.store.publishOne(t.Context(), base, e); err != nil {
				t.Fatal(err)
			}
			got := loadEvidence(t, svc)
			if got.Complete || got.CheckStatus != "unknown_incomplete" || got.EvidenceSummary != e.EvidenceSummary {
				t.Fatal(got)
			}
			switch change {
			case "missing_rollup":
				if got.Reason != "rollup_state_missing" {
					t.Fatal(got)
				}
			case "review_total", "updated", "decision":
				if !got.ChangesRequested {
					t.Fatal(got)
				}
			case "check_total", "rollup":
				if len(got.Checks) != 2 || got.Checks[1].Result != "failed" {
					t.Fatal(got)
				}
			default:
				if !got.ChangesRequested || len(got.Reviews) != 2 || len(got.Checks) != 2 || got.Checks[0].Result != "failed" || got.Checks[0].ConflictingState != "SUCCESS" || got.Reviews[0].ConflictingState != "APPROVED" {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestEvidenceRateLimitAcrossRepositories(t *testing.T) {
	for _, phase := range []string{"initial", "supplement", "recheck", "threshold"} {
		t.Run(phase, func(t *testing.T) {
			svc, _, _ := newTestService(t)
			ctx := t.Context()
			allowed := []string{"demo", "other"}
			for _, repo := range allowed {
				if _, err := svc.Add(ctx, allowed, repo, ""); err != nil {
					t.Fatal(err)
				}
			}
			limit := false
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/pulls"):
					_, _ = w.Write([]byte(`[{"number":12,"state":"open","head":{"sha":"H"}}]`))
				case r.URL.Path == "/graphql":
					var q queryRequest
					if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
						t.Error(err)
					}
					if !strings.Contains(q.Query, "query PREvidence") {
						_, _ = w.Write([]byte(`{"data":{"viewer":{"projectsV2":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}`))
						return
					}
					calls++
					remaining := 200
					if limit && calls == map[string]int{"initial": 1, "supplement": 2, "recheck": 3}[phase] {
						remaining = 199
					}
					answer(t, w, q, remaining, false, func(n int) object {
						a := reviewPage("a", 1, "")
						if limit && phase != "threshold" && phase != "initial" {
							a = reviewPage("a", 2, "next")
							if q.Variables["after"] == "next" {
								a = reviewPage("b", 2, "")
							}
						}
						return pullSample(n, "H", a, checkPage("c", 1, ""))
					})
				case strings.HasSuffix(r.URL.Path, "/issues"), strings.HasSuffix(r.URL.Path, "/commits"):
					_, _ = w.Write([]byte("[]"))
				default:
					_, _ = w.Write([]byte(`{"default_branch":"main"}`))
				}
			}))
			defer server.Close()
			svc.client.APIBase = server.URL
			for _, limited := range []bool{false, true, false} {
				limit, calls = limited, 0
				res, err := svc.Sync(ctx, allowed, "")
				if err != nil || len(res.Repos) != 2 {
					t.Fatal(res, err)
				}
				want := 2
				if limited {
					want = map[string]int{"initial": 1, "supplement": 2, "recheck": 3, "threshold": 2}[phase]
				}
				if calls != want {
					t.Fatalf("calls=%d want %d", calls, want)
				}
				last, err := svc.PREvidence(ctx, allowed, res.Repos[1].Repo, 12)
				if err != nil {
					t.Fatal(err)
				}
				if limited && phase != "threshold" {
					if last.Complete || last.Reason != "rate_limit" || last.CheckStatus != "unknown_incomplete" {
						t.Fatal(last)
					}
				} else if !last.Complete {
					t.Fatal(last)
				}
			}
		})
	}
}
