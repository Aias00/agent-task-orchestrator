package github

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplayLegacyMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old, _, ok := strings.Cut(schema, "CREATE TABLE IF NOT EXISTS github_pr_reviews")
	if !ok {
		t.Fatal("legacy schema")
	}
	if _, err := db.Exec(old + `
  INSERT INTO github_tracked_repos(repo,full_name,owner,name) VALUES ('demo','acme/demo','acme','demo');
  INSERT INTO github_tracked_items(repo_full_name,item_id,item_type,number,title,state)
  VALUES ('acme/demo','pr:7','pr',7,'legacy','OPEN');
  ALTER TABLE github_tracked_items ADD COLUMN head_sha TEXT NOT NULL DEFAULT '';`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		items, err := s.Items(t.Context(), []string{"acme/demo"})
		if err != nil || len(items) != 1 || items[0].Title != "legacy" {
			t.Fatalf("%+v %v", items, err)
		}
		e := items[0].Evidence
		if e == nil || e.Version != 0 || e.Complete || e.HistoryComplete || e.HistoryReason != "not_synced" || e.CheckStatus != "unknown_incomplete" {
			t.Fatal(e)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

var demo = []string{"demo"}

func seeded(t *testing.T) *Service {
	svc, _, _ := newTestService(t)
	ctx := t.Context()
	if _, err := svc.Add(ctx, demo, "demo", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, demo, "demo"); err != nil {
		t.Fatal(err)
	}
	return svc
}

func sampleAt(sha string) *PREvidence {
	e := &PREvidence{RepoFullName: "acme/demo", Number: 12, EvidenceSummary: EvidenceSummary{HeadSHA: sha, Complete: true, HistoryReason: "observed_only"},
		Reviews: []Review{{ID: "R", AuthorID: "A", State: "CHANGES_REQUESTED", CommitSHA: sha, SubmittedAt: "2026-12-28T12:00:00Z"}},
		Checks:  []Check{{ID: "X", Kind: "check_run", CommitSHA: sha, SourceID: "app", Status: "COMPLETED", Conclusion: "FAILURE"}}}
	e.evaluate()
	return e
}

func loadEvidence(t *testing.T, svc *Service) PREvidence {
	t.Helper()
	e, err := svc.PREvidence(t.Context(), demo, "demo", 12)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestTargetRefreshAndRead(t *testing.T) {
	ctx := t.Context()
	svc := seeded(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/repos/acme/demo/pulls/12":
			_, _ = w.Write([]byte(`{"number":12,"state":"open","head":{"sha":"H"}}`))
		case "/graphql":
			var q queryRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				t.Error(err)
			}
			answer(t, w, q, 500, false, func(n int) object {
				checks := checkPage("X", 1, "")
				nodes := checks["nodes"].([]object)
				nodes[0]["conclusion"] = "CANCELLED"
				return pullSample(n, "H", reviewPage("r1", 1, ""), checks)
			})
		case "/repos/acme/demo/actions/runs/77/jobs":
			_, _ = w.Write([]byte(`{"jobs":[{"id":161840200712,"name":"build","run_id":77,"run_attempt":2,"head_sha":"H","check_run_url":"https://api.github.com/repos/acme/demo/check-runs/47"}]}`))
		case "/repos/acme/demo/check-runs/47/annotations":
			_, _ = w.Write([]byte(`[{"message":"The job was not acquired by Runner of type hosted even after multiple attempts."}]`))
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	}))
	defer srv.Close()
	svc.client.APIBase = srv.URL
	before := loadEvidence(t, svc)
	if before.Complete || before.Version != 1 {
		t.Fatal(before)
	}
	for _, grant := range []struct{ visible, control []string }{{demo, nil}, {nil, demo}} {
		if _, err := svc.RefreshPREvidence(ctx, grant.visible, grant.control, "demo", 12); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
	}
	if _, err := svc.PREvidence(ctx, nil, "demo", 12); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	if _, err := svc.RefreshPREvidence(ctx, demo, demo, "demo", 7); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("cache read or denied refresh performed network I/O")
	}
	e, err := svc.RefreshPREvidence(ctx, demo, demo, "demo", 12)
	if err != nil {
		t.Fatal(err)
	}
	if !e.Complete || e.HeadSHA != "H" || e.Version != 2 || e.HistoryComplete || len(e.Reviews) != 1 || !e.Reviews[0].Effective ||
		len(e.Checks) != 1 || e.Checks[0].Result != "cancelled_not_run" || e.Checks[0].EvidenceRef == "" ||
		e.Checks[0].Attempt == nil || *e.Checks[0].Attempt != 2 || calls != 4 {
		t.Fatalf("calls=%d %+v", calls, e)
	}
	if loadEvidence(t, svc).Version != 2 || calls != 4 {
		t.Fatal("unexpected refresh")
	}
	sample := (&Syncer{Client: svc.client}).sampleEvidence(ctx, "acme/demo", map[int]string{12: "H"})[12]
	base, err := svc.store.baseline(ctx, "acme/demo", 12)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.store.publishOne(ctx, base, sample); err != nil {
		t.Fatal(err)
	}
	again := loadEvidence(t, svc)
	if again.Version != 3 || again.CheckStatus != "cancelled_not_run" || again.Checks[0].EvidenceRef != e.Checks[0].EvidenceRef || calls != 5 {
		t.Fatalf("lost job evidence %+v", again)
	}
}

func refreshAttempts(t *testing.T, firstConclusion string) (*Service, PREvidence) {
	t.Helper()
	return refreshJobPair(t, firstConclusion, attemptList)
}

const attemptList = `{"jobs":[
    {"id":2,"name":"build","run_id":77,"run_attempt":2,"head_sha":"H","check_run_url":"https://api.github.com/repos/acme/demo/check-runs/48"},
    {"id":1,"name":"build","run_id":77,"run_attempt":1,"head_sha":"H","check_run_url":"https://api.github.com/repos/acme/demo/check-runs/47"}
   ]}`

func TestUnverifiedJobOrder(t *testing.T) {
	for name, jobs := range map[string]string{
		"missing_first":    strings.ReplaceAll(attemptList, `"run_attempt":1,`, ""),
		"missing_second":   strings.ReplaceAll(attemptList, `"run_attempt":2,`, ""),
		"missing_both":     strings.ReplaceAll(strings.ReplaceAll(attemptList, `"run_attempt":2,`, ""), `"run_attempt":1,`, ""),
		"same_name_matrix": strings.Replace(attemptList, `"jobs":[`, `"jobs":[{"id":3,"name":"build","run_id":77,"run_attempt":2,"head_sha":"H","check_run_url":"https://api.github.com/repos/acme/demo/check-runs/49"},`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, e := refreshJobPair(t, "FAILURE", jobs)
			if e.Complete || len(e.Checks) != 2 || e.CheckStatus != "unknown_incomplete" || e.Checks[0].Latest != nil || e.Checks[1].Latest != nil || e.Checks[1].Result != "failed" {
				t.Fatal(e)
			}
		})
	}
}

func refreshJobPair(t *testing.T, firstConclusion, jobs string) (*Service, PREvidence) {
	t.Helper()
	svc := seeded(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/demo/pulls/12":
			_, _ = w.Write([]byte(`{"number":12,"state":"open","head":{"sha":"H"}}`))
		case "/graphql":
			var q queryRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				t.Error(err)
			}
			answer(t, w, q, 500, false, func(n int) object {
				first := checkPage("old", 2, "")["nodes"].([]object)[0]
				second := checkPage("new", 2, "")["nodes"].([]object)[0]
				first["conclusion"] = firstConclusion
				first["completedAt"] = "2026-12-28T16:00:00Z"
				second["databaseId"] = 48
				second["status"] = "QUEUED"
				second["conclusion"] = nil
				return pullSample(n, "H", reviewPage("r", 1, ""), page([]object{second, first}, 2, ""))
			})
		case "/repos/acme/demo/actions/runs/77/jobs":
			_, _ = w.Write([]byte(jobs))

		default:
			t.Errorf("unexpected %s", r.URL)
		}
	}))
	defer server.Close()
	svc.client.APIBase = server.URL
	e, err := svc.RefreshPREvidence(t.Context(), demo, demo, "demo", 12)
	if err != nil {
		t.Fatal(err)
	}
	return svc, e
}

func TestObservedAttemptsThroughRefresh(t *testing.T) {
	_, e := refreshAttempts(t, "FAILURE")
	if !e.Complete || e.CheckStatus != "running" || len(e.Checks) != 2 || e.HistoryComplete {
		t.Fatalf("%+v", e)
	}
	for _, c := range e.Checks {
		if c.Latest == nil || *c.Latest != (c.ID == "new") || c.LogicalKey == "" {
			t.Fatal(c)
		}
	}
}

// Bulk sync samples only GraphQL. It must retain the attempt relationship
// verified by the targeted REST jobs lookup, even as the check progresses.
func publishRollup(t *testing.T, svc *Service, nodes ...object) PREvidence {
	t.Helper()
	ctx := t.Context()
	const repo = "acme/demo"
	base, err := svc.store.baseline(ctx, repo, 0)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			t.Errorf("unexpected %s", r.URL)
			return
		}
		var q queryRequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		answer(t, w, q, 500, false, func(n int) object {
			return pullSample(n, "H", reviewPage("r", 1, ""), page(nodes, len(nodes), ""))
		})
	}))
	defer server.Close()
	svc.client.APIBase = server.URL
	samples := (&Syncer{Client: svc.client}).sampleEvidence(ctx, repo, map[int]string{12: "H"})
	items := []Item{{ID: "pr:12", ItemType: "pr", Number: 12, State: "OPEN"}}
	if err := svc.store.replaceSnapshot(ctx, repo, "main", items, nil, 1, 0, "sample", base, samples, nil); err != nil {
		t.Fatal(err)
	}
	got := loadEvidence(t, svc)
	board, err := svc.store.Items(ctx, []string{repo})
	if err != nil || len(board) != 1 || board[0].Evidence == nil || *board[0].Evidence != got.EvidenceSummary {
		t.Fatalf("board=%+v detail=%+v err=%v", board, got, err)
	}
	return got
}

func TestBulkAttemptTransitions(t *testing.T) {
	for _, tc := range []struct {
		name, first string
		states      []string
	}{
		{"unchanged", "FAILURE", []string{"QUEUED"}},
		{"queued_to_running", "FAILURE", []string{"IN_PROGRESS"}},
		{"running_to_completed", "FAILURE", []string{"IN_PROGRESS", "COMPLETED"}},
		{"queued_to_completed", "FAILURE", []string{"COMPLETED"}},
		{"time_only", "FAILURE", []string{"IN_PROGRESS", "IN_PROGRESS"}},
		{"delayed_success", "SUCCESS", []string{"COMPLETED"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, initial := refreshAttempts(t, tc.first)
			if !initial.Complete || len(initial.Checks) != 2 || initial.Checks[0].LogicalKey == "" {
				t.Fatal(initial)
			}
			key := initial.Checks[0].LogicalKey
			old := checkPage("old", 2, "")["nodes"].([]object)[0]
			old["conclusion"], old["completedAt"] = tc.first, "2026-12-28T16:00:00Z"
			next := checkPage("new", 2, "")["nodes"].([]object)[0]
			next["databaseId"] = 48
			for i, state := range tc.states {
				next["status"], next["conclusion"] = state, nil
				want := "running"
				switch state {
				case "IN_PROGRESS":
					next["startedAt"] = []string{"2026-12-28T14:00:00Z", "2026-12-28T14:01:00Z"}[i]
				case "COMPLETED":
					next["completedAt"], next["conclusion"] = "2026-12-28T15:00:00Z", "SUCCESS"
					want = "passed"
				}
				e := publishRollup(t, svc, old, next)
				if !e.Complete || e.CheckStatus != want || len(e.Checks) != 2 {
					t.Fatalf("%+v", e)
				}
				for _, c := range e.Checks {
					attempt := 1
					if c.ID == "new" {
						attempt = 2
					}
					if c.Attempt == nil || *c.Attempt != attempt || c.LogicalKey != key || c.Latest == nil || *c.Latest != (attempt == 2) {
						t.Fatalf("lost ordering %+v", c)
					}
					if attempt == 2 && (c.Status != state || c.StartedAt != next["startedAt"] && next["startedAt"] != nil || c.CompletedAt != next["completedAt"] && next["completedAt"] != nil) {
						t.Fatalf("stale observation %+v", c)
					}
				}
			}
			if tc.first == "SUCCESS" {
				e := publishRollup(t, svc, old)
				if e.Complete || e.CheckStatus != "unknown_incomplete" || e.Reason != "attempt_order_unknown" || len(e.Checks) != 1 || e.Checks[0].Latest != nil ||
					len(e.History) != 1 || e.History[0].ID != "new" || e.History[0].Attempt == nil || *e.History[0].Attempt != 2 || e.History[0].Status != "COMPLETED" {
					t.Fatalf("accepted delayed success %+v", e)
				}
			}
		})
	}
}

func TestAttemptIdentityBoundaries(t *testing.T) {
	for name, change := range map[string]func(*Check){
		"head":     func(c *Check) { c.CommitSHA = "B" },
		"source":   func(c *Check) { c.SourceID = "other" },
		"workflow": func(c *Check) { c.WorkflowID = "other" },
		"run":      func(c *Check) { c.RunID = "78" },
		"check":    func(c *Check) { c.ID = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			svc, initial := refreshAttempts(t, "FAILURE")
			for _, c := range initial.Checks {
				if c.ID != "new" {
					continue
				}
				if c.Attempt == nil || c.LogicalKey == "" {
					t.Fatal(c)
				}
				c.Attempt, c.LogicalKey, c.Latest = nil, "", nil
				change(&c)
				e := sampleAt(c.CommitSHA)
				e.Checks = []Check{c}
				base, err := svc.store.baseline(t.Context(), e.RepoFullName, e.Number)
				if err != nil {
					t.Fatal(err)
				}
				if err := svc.store.publishOne(t.Context(), base, e); err != nil {
					t.Fatal(err)
				}
				got := loadEvidence(t, svc)
				if len(got.Checks) != 1 || got.Checks[0].Attempt != nil || got.Checks[0].LogicalKey != "" || got.Checks[0].Latest != nil {
					t.Fatal(got)
				}
				return
			}
			t.Fatal("missing second attempt")
		})
	}
}

func TestPublishFencesAndHistory(t *testing.T) {
	ctx := t.Context()
	svc := seeded(t)
	st := svc.store
	const repo = "acme/demo"
	stamp := func(n int) baseline {
		b, err := st.baseline(ctx, repo, n)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	bulk, one := stamp(0), stamp(12)
	newer := sampleAt("B")
	if err := st.publishOne(ctx, one, newer); err != nil {
		t.Fatal(err)
	}
	items := []Item{{ID: "pr:12", ItemType: "pr", Number: 12, State: "OPEN"}}
	swap := func(b baseline, e *PREvidence) error {
		return st.replaceSnapshot(ctx, repo, "main", items, nil, 1, 0, "sampled", b, map[int]*PREvidence{12: e}, nil)
	}
	if err := swap(bulk, sampleAt("A")); err != nil {
		t.Fatal(err)
	}
	if err := st.publishOne(ctx, one, unavailable(repo, 12, "A", "sync_error")); err != nil {
		t.Fatal(err)
	}
	if err := st.failSnapshot(ctx, repo, bulk, "late"); !errors.Is(err, errSuperseded) {
		t.Fatal(err)
	}
	e := loadEvidence(t, svc)
	if e.Version != 2 || e.HeadSHA != "B" || !e.Complete || len(e.History) != 0 || e.CheckStatus != "failed" || !e.ChangesRequested {
		t.Fatalf("%+v", e)
	}
	stale := stamp(12)
	if err := swap(stamp(0), sampleAt("C")); err != nil {
		t.Fatal(err)
	}
	if err := st.publishOne(ctx, stale, sampleAt("A")); err != nil {
		t.Fatal(err)
	}
	e = loadEvidence(t, svc)
	if e.HeadSHA != "C" || e.Version != 3 || len(e.History) != 1 || e.History[0].CommitSHA != "B" || e.History[0].Latest != nil {
		t.Fatalf("%+v", e)
	}
	if err := st.failSnapshot(ctx, repo, stamp(0), "offline"); err != nil {
		t.Fatal(err)
	}
	e = loadEvidence(t, svc)
	if e.Complete || e.Version != 4 || len(e.Checks) != 0 || len(e.History) != 2 || len(e.PreviousReviews) != 1 || e.Reason != "sync_error" || e.CheckStatus != "unknown_incomplete" {
		t.Fatalf("%+v", e)
	}
	old := stamp(12)
	if err := svc.Remove(ctx, demo, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := st.publishOne(ctx, old, sampleAt("D")); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"github_pr_reviews", "github_pr_checks", "github_tracked_items"} {
		var n int
		if err := st.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatal(table, err, n)
		}
	}
}

func TestObservedHistoryNeverReplacesCurrentHead(t *testing.T) {
	svc := seeded(t)
	ctx := t.Context()
	observe := func(head, id string, attempt int, conclusion string) PREvidence {
		t.Helper()
		e := sampleAt(head)
		c := &e.Checks[0]
		c.ID, c.RunID, c.WorkflowID, c.LogicalKey = id, "77", "workflow", "key"
		c.Attempt, c.Conclusion = &attempt, conclusion
		base, err := svc.store.baseline(ctx, e.RepoFullName, e.Number)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.store.publishOne(ctx, base, e); err != nil {
			t.Fatal(err)
		}
		return loadEvidence(t, svc)
	}
	observe("H", "failed", 1, "FAILURE")
	e := observe("H", "retried", 2, "SUCCESS")
	if !e.Complete || e.CheckStatus != "passed" || len(e.History) != 1 || e.History[0].Latest == nil || *e.History[0].Latest || e.HistoryComplete {
		t.Fatalf("incorrect observed order %+v", e)
	}
	e = observe("H", "failed", 1, "FAILURE")
	if e.Complete || e.Reason != "attempt_order_unknown" || e.Checks[0].Latest != nil {
		t.Fatalf("regressed %+v", e)
	}
	e = observe("new", "first", 1, "SUCCESS")
	if !e.Complete || e.CheckStatus != "passed" || len(e.History) != 2 || e.History[0].Latest != nil {
		t.Fatalf("mixed heads %+v", e)
	}
}

func TestOutOfOrderRefresh(t *testing.T) {
	for _, outcome := range []string{"success", "rest_failure", "graphql_failure"} {
		t.Run(outcome, func(t *testing.T) {
			svc := seeded(t)
			entered, release := make(chan struct{}), make(chan struct{})
			graphCalls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/acme/demo/pulls/12":
					close(entered)
					<-release
					if outcome == "rest_failure" {
						http.Error(w, "denied", 403)
						return
					}
					_, _ = w.Write([]byte(`{"number":12,"state":"open","head":{"sha":"old"}}`))
				case "/graphql":
					graphCalls++
					if outcome == "graphql_failure" {
						http.Error(w, "denied", 403)
						return
					}
					var q queryRequest
					if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
						t.Error(err)
					}
					answer(t, w, q, 500, false, func(n int) object {
						checks := checkPage("late", 1, "")
						checks["nodes"].([]object)[0]["checkSuite"] = object{"app": object{"id": "external"}}
						return pullSample(n, "old", reviewPage("late-review", 1, ""), checks)
					})
				default:
					t.Errorf("unexpected %s", r.URL)
				}
			}))
			defer srv.Close()
			svc.client.APIBase = srv.URL
			ctx := t.Context()
			done := make(chan error, 1)
			var refreshed PREvidence
			go func() {
				var err error
				refreshed, err = svc.RefreshPREvidence(ctx, demo, demo, "demo", 12)
				done <- err
			}()
			<-entered
			base, err := svc.store.baseline(ctx, "acme/demo", 0)
			if err == nil {
				err = svc.store.replaceSnapshot(ctx, "acme/demo", "main", []Item{{ID: "pr:12", ItemType: "pr", Number: 12, State: "OPEN"}}, nil, 1, 0, "sample", base, map[int]*PREvidence{12: sampleAt("new")}, nil)
			}
			close(release)
			if refreshErr := <-done; refreshErr != nil || err != nil {
				t.Fatal(refreshErr, err)
			}
			srv.Close()
			wantCalls := 1
			if outcome == "rest_failure" {
				wantCalls = 0
			}
			if graphCalls != wantCalls {
				t.Fatalf("GraphQL calls=%d", graphCalls)
			}
			for _, e := range []PREvidence{refreshed, loadEvidence(t, svc)} {
				if !e.Complete || e.HeadSHA != "new" || e.Version != 2 || len(e.History) != 0 || len(e.PreviousReviews) != 0 ||
					len(e.Checks) != 1 || e.Checks[0].Result != "failed" || len(e.Reviews) != 1 || !e.ChangesRequested {
					t.Fatal(e)
				}
			}
		})
	}
}

func TestConcurrentSnapshotReceipt(t *testing.T) {
	for _, state := range []string{"OPEN", "CLOSED", "MERGED", "omitted"} {
		t.Run(state, func(t *testing.T) {
			svc := seeded(t)
			ctx := t.Context()
			const repo = "acme/demo"
			base, err := svc.store.baseline(ctx, repo, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.store.publishOne(ctx, base, sampleAt("B")); err != nil {
				t.Fatal(err)
			}
			items := []Item{{ID: "pr:11", ItemType: "pr", Number: 11, State: "OPEN"}}
			acts := []Activity{}
			if state != "omitted" {
				items = append(items, Item{ID: "pr:12", ItemType: "pr", Number: 12, State: state})
			}
			if state == "MERGED" {
				acts = append(acts, Activity{Type: "pr", RefID: "12", ID: "merged"})
			}
			other := sampleAt("C")
			other.Number = 11
			var rs RepoSync
			if err := svc.store.replaceSnapshot(ctx, repo, "main", items, acts, 1, 0, "snapshot", base, map[int]*PREvidence{11: other, 12: sampleAt("A")}, &rs); err != nil {
				t.Fatal(err)
			}
			b, err := svc.Board(ctx, demo, 2026, "2026-12-18", "demo")
			if err != nil || len(b.Repos) != 1 || b.Repos[0].OpenPRs != 2 || len(b.Items) != 2 || rs.Items != 2 || rs.Activities != 1 || len(b.Daily.Activities) != 1 || b.Daily.Activities[0].RefID != "12" {
				t.Fatalf("receipt=%+v board=%+v err=%v", rs, b, err)
			}
			for _, item := range b.Items {
				if item.State != "OPEN" || item.Evidence.HeadSHA != map[int]string{11: "C", 12: "B"}[item.Number] {
					t.Fatal(item)
				}
			}
			if _, err := svc.Sync(ctx, demo, "demo"); err != nil {
				t.Fatal(err)
			}
			b, err = svc.Board(ctx, demo, 2026, "2026-12-18", "demo")
			if err != nil || len(b.Repos) != 1 || b.Repos[0].OpenPRs != 1 || len(b.Items) != 3 {
				t.Fatal(b, err)
			}
		})
	}
}

func TestTargetScopeAfterRepoFailure(t *testing.T) {
	svc := seeded(t)
	const repo = "acme/demo"
	ctx := t.Context()
	initial, err := svc.store.baseline(ctx, repo, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.store.failSnapshot(ctx, repo, initial, "offline"); err != nil {
		t.Fatal(err)
	}
	if got := loadEvidence(t, svc); got.Complete || got.Reason != "sync_error" || got.SampleScope != "repo" {
		t.Fatal(got)
	}
	late, err := svc.store.baseline(ctx, repo, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.store.publishOne(ctx, late, sampleAt("B")); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.failSnapshot(ctx, repo, late, "delayed"); err != nil {
		t.Fatal(err)
	}
	b, err := svc.Board(ctx, demo, 2026, "", "demo")
	if err != nil {
		t.Fatal(err)
	}
	got := loadEvidence(t, svc)
	if !got.Complete || got.SampleScope != "pr" || got.HeadSHA != "B" {
		t.Fatal(got)
	}
	found := false
	for _, state := range b.SyncState {
		if state.Scope == "repo:"+repo && state.Status == "error" {
			found = true
		}
	}
	if !found {
		t.Fatal(b.SyncState)
	}
	for _, item := range b.Items {
		if item.Number == 12 && *item.Evidence != got.EvidenceSummary {
			t.Fatal(item)
		}
		if item.Number == 11 && (item.Evidence.Complete || item.Evidence.Reason != "sync_error" || item.Evidence.SampleScope != "repo") {
			t.Fatal(item)
		}
	}
	if _, err := svc.Sync(ctx, demo, "demo"); err != nil {
		t.Fatal(err)
	}
	b, err = svc.Board(ctx, demo, 2026, "", "demo")
	if err != nil || loadEvidence(t, svc).SampleScope != "repo" {
		t.Fatal(b, err)
	}
	for _, state := range b.SyncState {
		if state.Scope == "repo:"+repo && state.Status != "success" {
			t.Fatal(state)
		}
	}
}

func TestClosedHeadAndReopen(t *testing.T) {
	svc, fake, _ := newTestService(t)
	ctx := t.Context()
	if _, err := svc.Add(ctx, demo, "demo", ""); err != nil {
		t.Fatal(err)
	}
	fake.pulls[0]["head"] = object{"sha": "A"}
	fake.pulls[1]["head"] = object{"sha": "first-merged"}
	calls := 0
	handler := fake.handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/demo/pulls/12":
			_, _ = w.Write([]byte(`{"number":12,"state":"closed","head":{"sha":"B"}}`))
			return
		case "/graphql":
			var q queryRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				t.Error(err)
			}
			if strings.Contains(q.Query, "query PREvidence") {
				calls++
				answer(t, w, q, 500, false, func(n int) object {
					sha := fake.pulls[0]["head"].(object)["sha"].(string)
					return pullSample(n, sha, reviewPage("R", 1, ""), checkPage("X", 1, ""))
				})
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	svc.client.APIBase = server.URL
	syncRepo := func() PREvidence {
		t.Helper()
		if _, err := svc.Sync(ctx, demo, "demo"); err != nil {
			t.Fatal(err)
		}
		return loadEvidence(t, svc)
	}
	if e := syncRepo(); e.HeadSHA != "A" || !e.Complete || calls != 1 {
		t.Fatal(e)
	}
	merged, err := svc.PREvidence(ctx, demo, "demo", 11)
	if err != nil || merged.HeadSHA != "first-merged" || merged.Complete {
		t.Fatal(merged, err)
	}
	e, err := svc.RefreshPREvidence(ctx, demo, demo, "demo", 12)
	if err != nil || e.HeadSHA != "B" || e.Complete || len(e.History) != 1 || e.History[0].CommitSHA != "A" || calls != 1 {
		t.Fatal(e, err)
	}
	fake.pulls[0]["state"] = "closed"
	fake.pulls[0]["head"] = object{"sha": "B"}
	if e := syncRepo(); e.HeadSHA != "B" || e.Complete || calls != 1 {
		t.Fatal(e)
	}
	fake.pulls[0]["merged_at"] = "2026-12-19T12:00:00Z"
	fake.pulls[0]["head"] = object{"sha": "C"}
	if e := syncRepo(); e.HeadSHA != "C" || e.Complete || calls != 1 {
		t.Fatal(e)
	}
	fake.pulls[0]["state"], fake.pulls[0]["merged_at"] = "open", nil
	if e := syncRepo(); e.HeadSHA != "C" || !e.Complete || calls != 2 || e.Version != 5 || len(e.History) != 1 || e.History[0].CommitSHA != "A" {
		t.Fatal(e)
	}
}

func TestJobsOutsideRollup(t *testing.T) {
	for _, current := range []int{1, 2} {
		t.Run([]string{"old", "new"}[current-1], func(t *testing.T) {
			svc := seeded(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/acme/demo/pulls/12":
					_, _ = w.Write([]byte(`{"number":12,"state":"open","head":{"sha":"H"}}`))
				case "/graphql":
					var q queryRequest
					if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
						t.Error(err)
					}
					answer(t, w, q, 500, false, func(n int) object {
						checks := checkPage("visible", 1, "")
						checks["nodes"].([]object)[0]["databaseId"] = 46 + current
						return pullSample(n, "H", reviewPage("r", 1, ""), checks)
					})
				case "/repos/acme/demo/actions/runs/77/jobs":
					_, _ = w.Write([]byte(`{"total_count":101,"jobs":[
						{"id":1,"name":"build","run_id":77,"run_attempt":1,"head_sha":"H","check_run_url":"https://api.github.com/repos/acme/demo/check-runs/47","status":"completed","conclusion":"failure"},
						{"id":2,"name":"build","run_id":77,"run_attempt":2,"head_sha":"H","check_run_url":"https://api.github.com/repos/acme/demo/check-runs/48","status":"completed","conclusion":"success"}
					]}`))
				default:
					t.Errorf("unexpected %s", r.URL)
				}
			}))
			defer server.Close()
			svc.client.APIBase = server.URL
			for range 2 {
				e, err := svc.RefreshPREvidence(t.Context(), demo, demo, "demo", 12)
				if err != nil || len(e.History) != 1 || e.HistoryReason != "jobs_truncated" || e.HistoryComplete || e.History[0].Attempt == nil ||
					*e.History[0].Attempt != 3-current || e.History[0].Latest != nil || e.History[0].EvidenceRef == "" {
					t.Fatal(e, err)
				}
				if current == 1 && (e.Complete || e.CheckStatus != "unknown_incomplete") {
					t.Fatal(e)
				}
				if current == 2 && (e.History[0].Result != "failed" || e.CheckStatus != "passed") {
					t.Fatal(e)
				}
			}
		})
	}
}

func TestCancellationProofSurvivesUnavailableAnnotations(t *testing.T) {
	for _, outcome := range []string{"denied", "truncated", "limit", "conflicting"} {
		t.Run(outcome, func(t *testing.T) {
			svc := seeded(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/acme/demo/actions/runs/77/jobs":
					_, _ = w.Write([]byte(`{"jobs":[{"id":1,"name":"build","run_id":77,"head_sha":"H","check_run_url":"https://api.github.com/repos/acme/demo/check-runs/47","steps":[{"number":1,"status":"completed","conclusion":"success"}]}]}`))
				case "/repos/acme/demo/check-runs/47/annotations":
					switch outcome {
					case "denied":
						http.Error(w, "denied", 403)
					case "truncated":
						w.Header().Set("Link", "<next>; rel=next")
						_, _ = w.Write([]byte("[]"))
					case "conflicting":
						_, _ = w.Write([]byte(`[{"message":"The job was not acquired by a hosted runner even after multiple attempts."}]`))
					default:
						t.Error("exceeded annotation budget")
					}
				default:
					t.Errorf("unexpected %s", r.URL)
				}
			}))
			defer server.Close()
			svc.client.APIBase = server.URL
			e := sampleAt("H")
			c := &e.Checks[0]
			c.Name, c.RunID, c.WorkflowID, c.databaseID, c.Conclusion = "build", "77", "W", "47", "CANCELLED"
			publishCheck := func() PREvidence {
				t.Helper()
				base, err := svc.store.baseline(t.Context(), e.RepoFullName, 12)
				if err != nil {
					t.Fatal(err)
				}
				if err := svc.store.publishOne(t.Context(), base, e); err != nil {
					t.Fatal(err)
				}
				return loadEvidence(t, svc)
			}
			if outcome == "conflicting" {
				c.Execution, c.EvidenceRef = "not_run", "job:1/check:47/annotations"
				publishCheck()
				c.Execution, c.EvidenceRef = "unknown", ""
			}
			budget := evidenceBudget{client: svc.client}
			if outcome == "limit" {
				budget.calls = maxEvidenceRequests - 1
			}
			(&Syncer{Client: svc.client}).jobEvidence(t.Context(), e, &budget)
			want := "cancelled_executed"
			if outcome == "conflicting" {
				want = "cancelled_unknown"
			}
			got := publishCheck()
			if got.CheckStatus != want || got.Checks[0].EvidenceRef == "" || got.Checks[0].Attempt != nil {
				t.Fatal(got)
			}
			c.Execution, c.EvidenceRef = "unknown", ""
			again := publishCheck()
			if again.CheckStatus != want || again.Checks[0].EvidenceRef != got.Checks[0].EvidenceRef {
				t.Fatal(again)
			}
		})
	}
}

func TestReviewTieIndependentOfStorageOrder(t *testing.T) {
	svc := seeded(t)
	e := sampleAt("H")
	a := e.Reviews[0]
	b, c := a, a
	b.ID, b.State = "B", "APPROVED"
	c.ID, c.State, c.SubmittedAt = "C", "APPROVED", "2026-12-28T16:00:00Z"
	for _, reviews := range [][]Review{{c, a, b}, {a, b, c}, {a, b}, {b, a}} {
		e := sampleAt("H")
		e.Reviews = reviews
		e.evaluate()
		base, err := svc.store.baseline(t.Context(), e.RepoFullName, 12)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.store.publishOne(t.Context(), base, e); err != nil {
			t.Fatal(err)
		}
		got := loadEvidence(t, svc)
		if got.EvidenceSummary != e.EvidenceSummary || got.Complete != (len(reviews) == 3) || got.ChangesRequested == got.Complete {
			t.Fatal(got)
		}
	}
}
