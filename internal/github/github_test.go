package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeGitHub struct {
	t      *testing.T
	calls  []string
	fail   string
	pulls  []map[string]any
	issues []map[string]any
}

func (f *fakeGitHub) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/demo", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"default_branch": "main"})
	})
	mux.HandleFunc("/repos/acme/demo/pulls", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		if f.fail == "pulls" {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(f.pulls)
	})
	mux.HandleFunc("/repos/acme/demo/issues", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		_ = json.NewEncoder(w).Encode(f.issues)
	})
	mux.HandleFunc("/repos/acme/demo/commits", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"sha": "aaa111", "html_url": "https://github.com/acme/demo/commit/aaa111",
				"commit": map[string]any{"author": map[string]any{"name": "A", "date": "2026-12-19T10:00:00Z"},
					"message": "Add feature\n\nMore detail"}},
			{"sha": "bbb222", "html_url": "https://github.com/acme/demo/commit/bbb222",
				"commit": map[string]any{"committer": map[string]any{"date": "2026-12-20T08:00:00Z"},
					"message": "Fix bug"}},
		})
	})
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		if f.fail == "graphql" {
			_, _ = w.Write([]byte(`{"errors":[{"message":"Resource not accessible: read:project scope"}]}`))
			return
		}
		_, _ = w.Write([]byte(projectsJSON))
	})
	return mux
}

const projectsJSON = `{"data":{"viewer":{"projectsV2":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[
	{"id":"P1","title":"Roadmap","items":{"nodes":[{"id":"I1",
		"content":{"__typename":"Issue","number":7,"title":"Tracked card","url":"https://github.com/acme/demo/issues/7",
			"updatedAt":"2026-12-18T00:00:00Z","repository":{"nameWithOwner":"acme/demo"}},
		"status":{"name":"In Progress"},
		"priority":{"name":"High"},
		"iteration":{"title":"Sprint 1"}}]}}
]}}}}`

func (f *fakeGitHub) record(r *http.Request) {
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
}

func newTestService(t *testing.T) (*Service, *fakeGitHub, *httptest.Server) {
	t.Helper()
	fake := &fakeGitHub{t: t,
		pulls: []map[string]any{
			{"number": 12, "title": "Open draft PR", "state": "open", "draft": true,
				"html_url": "https://github.com/acme/demo/pull/12", "created_at": "2026-12-18T00:00:00Z",
				"updated_at": "2026-12-20T00:00:00Z", "merged_at": nil,
				"user": map[string]any{"login": "alice"}, "labels": []map[string]any{{"name": "enhancement"}}},
			{"number": 11, "title": "Merged PR", "state": "closed", "draft": false,
				"html_url": "https://github.com/acme/demo/pull/11", "created_at": "2026-12-10T00:00:00Z",
				"updated_at": "2026-12-19T00:00:00Z", "merged_at": "2026-12-19T12:00:00Z",
				"user": map[string]any{"login": "bob"}, "labels": []any{}},
		},
		issues: []map[string]any{
			{"number": 7, "title": "Bug report", "state": "open", "html_url": "https://github.com/acme/demo/issues/7",
				"created_at": "2026-12-15T00:00:00Z", "updated_at": "2026-12-17T00:00:00Z",
				"user": map[string]any{"login": "carol"}, "labels": []any{}},
			// Issues endpoint also returns pull requests; they must be skipped.
			{"number": 99, "title": "PR in issues", "state": "open", "html_url": "https://github.com/acme/demo/pull/99",
				"created_at": "2026-12-15T00:00:00Z", "updated_at": "2026-12-17T00:00:00Z",
				"pull_request": map[string]any{"url": "x"}},
		},
	}
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	fixedNow := func() time.Time { return time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC) }
	svc, err := Open(Config{
		Token: "test-token",
		Bindings: []Binding{
			{Alias: "demo", FullName: "acme/demo"},
			{Alias: "other", FullName: "acme/other"},
		},
		DBPath:  filepath.Join(t.TempDir(), "github-cache.db"),
		APIBase: srv.URL,
		Now:     fixedNow,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc, fake, srv
}

func TestBoardSyncAndRepositoryLifecycle(t *testing.T) {
	svc, fake, _ := newTestService(t)
	ctx := context.Background()

	board, err := svc.Board(ctx, []string{"demo"}, 2026, "2026-12-19", "")
	if err != nil {
		t.Fatalf("Board: %v", err)
	}
	if len(board.Repos) != 0 || len(board.Available) != 1 || board.Available[0].Alias != "demo" {
		t.Fatalf("unexpected initial board: %+v", board)
	}
	if _, err := svc.Add(ctx, []string{"demo"}, "other", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("adding unauthorized binding: %v", err)
	}
	repo, err := svc.Add(ctx, []string{"demo"}, "demo", "blue")
	if err != nil || repo.Alias != "demo" || repo.FullName != "acme/demo" || repo.ColorTag != "blue" || !repo.Enabled {
		t.Fatalf("Add: %+v %v", repo, err)
	}
	if _, err := svc.Add(ctx, []string{"demo", "missing"}, "missing", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("add unbound alias: %v", err)
	}

	if _, err := svc.Sync(ctx, []string{"demo"}, "other"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sync unauthorized: %v", err)
	}
	result, err := svc.Sync(ctx, []string{"demo"}, "demo")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(result.Repos) != 1 || result.Repos[0].Status != "success" || result.Repos[0].Items != 3 || result.Repos[0].Activities != 6 {
		t.Fatalf("unexpected sync result: %+v", result)
	}
	if result.Projects != 1 {
		t.Fatalf("projects = %d, want 1", result.Projects)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", result.Warnings)
	}
	found := 0
	for _, call := range fake.calls {
		if call == "GET /repos/acme/demo/pulls" || call == "POST /graphql" {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("expected GitHub API calls, got %v", fake.calls)
	}

	board, err = svc.Board(ctx, []string{"demo"}, 2026, "2026-12-19", "")
	if err != nil {
		t.Fatalf("Board after sync: %v", err)
	}
	if len(board.Repos) != 1 || board.Repos[0].DefaultBranch != "main" || board.Repos[0].OpenPRs != 1 ||
		board.Repos[0].OpenIssues != 1 || board.Repos[0].LastSyncedAt != "2026-12-20T09:00:00Z" {
		t.Fatalf("unexpected repo snapshot: %+v", board.Repos)
	}
	if len(board.Items) != 3 {
		t.Fatalf("items = %d, want 3", len(board.Items))
	}
	byID := map[string]Item{}
	for _, it := range board.Items {
		byID[it.ID] = it
	}
	if it := byID["pr:11"]; it.State != "MERGED" || it.ItemType != "pr" || it.Author != "bob" {
		t.Fatalf("merged PR mapping: %+v", it)
	}
	if it := byID["pr:12"]; it.State != "OPEN" || !it.IsDraft || len(it.Labels) != 1 || it.Labels[0] != "enhancement" {
		t.Fatalf("draft PR mapping: %+v", it)
	}
	if it := byID["issue:7"]; it.State != "OPEN" || it.ItemType != "issue" || it.Author != "carol" {
		t.Fatalf("issue mapping: %+v", it)
	}
	if _, ok := byID["issue:99"]; ok {
		t.Fatalf("pull request leaked into issues: %+v", byID["issue:99"])
	}
	if len(board.Projects) != 1 || board.Projects[0].StatusName != "In Progress" ||
		board.Projects[0].Priority != "High" || board.Projects[0].Iteration != "Sprint 1" {
		t.Fatalf("project items: %+v", board.Projects)
	}
	day := map[string]HeatmapDay{}
	for _, d := range board.Heatmap {
		day[d.Date] = d
	}
	if d := day["2026-12-19"]; d.Commits != 1 || d.PRs != 1 || d.Count != 2 {
		t.Fatalf("heatmap 12-19: %+v", d)
	}
	if d := day["2026-12-18"]; d.PRs != 1 || d.Count != 1 {
		t.Fatalf("heatmap 12-18: %+v", d)
	}
	if board.Daily.Date != "2026-12-19" || len(board.Daily.Activities) != 2 {
		t.Fatalf("daily record: %+v", board.Daily)
	}
	if len(board.SyncState) == 0 || board.SyncState[0].Status != "success" {
		t.Fatalf("sync state: %+v", board.SyncState)
	}

	disabled := false
	updated, err := svc.Update(ctx, []string{"demo"}, "demo", &disabled, nil)
	if err != nil || updated.Enabled {
		t.Fatalf("Update: %+v %v", updated, err)
	}
	if _, err := svc.Update(ctx, []string{"demo"}, "demo", nil, nil); err != nil {
		t.Fatalf("Update no-op: %v", err)
	}
	if _, err := svc.Update(ctx, []string{"demo"}, "demo", nil, strPtr(strings.Repeat("x", 33))); !errors.Is(err, ErrUsage) {
		t.Fatalf("long color tag: %v", err)
	}
	if err := svc.Remove(ctx, []string{"demo"}, "demo"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := svc.Remove(ctx, []string{"demo"}, "demo"); err != nil {
		t.Fatalf("Remove replay: %v", err)
	}
	board, err = svc.Board(ctx, []string{"demo"}, 2026, "2026-12-19", "")
	if err != nil || len(board.Repos) != 0 || len(board.Items) != 0 || len(board.Heatmap) != 0 {
		t.Fatalf("board after remove: %+v %v", board, err)
	}
}

func strPtr(v string) *string { return &v }

func TestSyncFailureKeepsPreviousSnapshot(t *testing.T) {
	svc, fake, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Add(ctx, []string{"demo"}, "demo", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, []string{"demo"}, "demo"); err != nil {
		t.Fatal(err)
	}
	fake.fail = "pulls"
	result, err := svc.Sync(ctx, []string{"demo"}, "demo")
	if err != nil {
		t.Fatalf("Sync failure should be reported per repository: %v", err)
	}
	if len(result.Repos) != 1 || result.Repos[0].Status != "error" || result.Repos[0].Error == "" {
		t.Fatalf("sync error result: %+v", result.Repos)
	}
	board, err := svc.Board(ctx, []string{"demo"}, 2026, "2026-12-19", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Items) != 3 {
		t.Fatalf("previous snapshot dropped: %d items", len(board.Items))
	}
	states := map[string]SyncState{}
	for _, st := range board.SyncState {
		states[st.Scope] = st
	}
	if st := states["repo:acme/demo"]; st.Status != "error" || st.Error == "" || st.LastSyncedAt == "" {
		t.Fatalf("error sync state: %+v", st)
	}
	fake.fail = "graphql"
	result, err = svc.Sync(ctx, []string{"demo"}, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) == 0 || result.Projects != 0 {
		t.Fatalf("project warning expected: %+v", result)
	}
	board, _ = svc.Board(ctx, []string{"demo"}, 2026, "2026-12-19", "")
	if len(board.Projects) != 1 {
		t.Fatalf("previous projects dropped: %+v", board.Projects)
	}
}

func TestBoardInputValidationAndIsolation(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Board(ctx, []string{"demo"}, 1800, "", ""); !errors.Is(err, ErrUsage) {
		t.Fatalf("invalid year: %v", err)
	}
	if _, err := svc.Board(ctx, []string{"demo"}, 2026, "19-12-2026", ""); !errors.Is(err, ErrUsage) {
		t.Fatalf("invalid date: %v", err)
	}
	if _, err := svc.Board(ctx, []string{"demo"}, 2026, "", "other"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unauthorized repo filter: %v", err)
	}
	if _, err := svc.Add(ctx, []string{"demo"}, "demo", "invalid\x00tag"); !errors.Is(err, ErrUsage) {
		t.Fatalf("invalid color tag: %v", err)
	}
	// Another principal only sees its own allowed alias.
	if _, err := svc.Add(ctx, []string{"other"}, "other", ""); err != nil {
		t.Fatal(err)
	}
	board, err := svc.Board(ctx, []string{"other"}, 2026, "", "")
	if err != nil || len(board.Repos) != 1 || board.Repos[0].Alias != "other" {
		t.Fatalf("isolation: %+v %v", board, err)
	}
	board, err = svc.Board(ctx, []string{"other"}, 2026, "", "")
	if err != nil || len(board.Available) != 0 {
		t.Fatalf("available repos leak tracked aliases: %+v", board)
	}
}

func TestOpenRejectsInvalidBindings(t *testing.T) {
	dir := t.TempDir()
	for name, cfg := range map[string]Config{
		"no token":      {Bindings: []Binding{{Alias: "demo", FullName: "acme/demo"}}, DBPath: filepath.Join(dir, "a.db")},
		"no bindings":   {Token: "t", DBPath: filepath.Join(dir, "b.db")},
		"bad full name": {Token: "t", Bindings: []Binding{{Alias: "demo", FullName: "acme"}}, DBPath: filepath.Join(dir, "c.db")},
		"bad alias":     {Token: "t", Bindings: []Binding{{Alias: "bad alias", FullName: "acme/demo"}}, DBPath: filepath.Join(dir, "d.db")},
		"duplicate":     {Token: "t", Bindings: []Binding{{Alias: "demo", FullName: "acme/demo"}, {Alias: "demo2", FullName: "acme/demo"}}, DBPath: filepath.Join(dir, "e.db")},
	} {
		if _, err := Open(cfg); !errors.Is(err, ErrUsage) {
			t.Errorf("%s: err = %v, want ErrUsage", name, err)
		}
	}
}

func TestSyncMultiRepoActivityIsolationAndEmptyCommits(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/alpha", "/repos/acme/beta":
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case "/repos/acme/alpha/pulls", "/repos/acme/beta/pulls":
			_, _ = w.Write([]byte(`[{"number":1,"title":"First PR","state":"open","html_url":"https://github.com/acme/x/pull/1","created_at":"2026-12-19T10:00:00Z","updated_at":"2026-12-19T10:00:00Z","user":{"login":"alice"}}]`))
		case "/repos/acme/alpha/issues", "/repos/acme/beta/issues":
			_, _ = w.Write([]byte(`[]`))
		case "/repos/acme/alpha/commits":
			_, _ = w.Write([]byte(`[{"sha":"abc123","html_url":"https://github.com/acme/alpha/commit/abc123","commit":{"author":{"name":"alice","date":"2026-12-19T11:00:00Z"},"message":"init"}}]`))
		case "/repos/acme/beta/commits":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"Git Repository is empty."}`))
		case "/graphql":
			_, _ = w.Write([]byte(`{"data":{"viewer":{"projectsV2":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	svc, err := Open(Config{
		Token: "test-token",
		Bindings: []Binding{
			{Alias: "alpha", FullName: "acme/alpha"},
			{Alias: "beta", FullName: "acme/beta"},
		},
		DBPath:     filepath.Join(t.TempDir(), "github-cache.db"),
		APIBase:    ts.URL,
		HTTPClient: ts.Client(),
		Now:        func() time.Time { return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	ctx := context.Background()
	allowed := []string{"alpha", "beta"}
	if _, err := svc.Add(ctx, allowed, "alpha", "blue"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Add(ctx, allowed, "beta", "green"); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Sync(ctx, allowed, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res.Repos {
		if r.Status != "success" {
			t.Fatalf("expected repo %s sync success, got %+v", r.Repo, r)
		}
	}
	board, err := svc.Board(ctx, allowed, 2026, "2026-12-19", "")
	if err != nil {
		t.Fatal(err)
	}
	// alpha has 1 PR + 1 commit, beta has 1 PR (and 0 commits from 409) => 3 activities total without #1 collision.
	if len(board.Daily.Activities) != 3 {
		t.Fatalf("expected 3 non-colliding activities across both repos, got %d: %+v", len(board.Daily.Activities), board.Daily.Activities)
	}
}

func TestReboundAliasRequiresNewTracking(t *testing.T) {
	old, fake, _ := newTestService(t)
	ctx, allowed := t.Context(), []string{"demo"}
	if _, err := old.Add(ctx, allowed, "demo", "blue"); err != nil {
		t.Fatal(err)
	}
	if result, err := old.Sync(ctx, allowed, "demo"); err != nil || result.Repos[0].Items != 3 {
		t.Fatalf("old snapshot: %+v %v", result, err)
	}
	calls := len(fake.calls)
	cfg := old.cfg
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.Bindings = []Binding{{Alias: "demo", FullName: "acme/new"}}
	svc, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	b, err := svc.Board(ctx, allowed, 2026, "", "demo")
	if err != nil || len(b.Available) != 1 || b.Available[0].FullName != "acme/new" ||
		len(b.Repos)+len(b.Items)+len(b.Projects)+len(b.Heatmap)+len(b.Daily.Activities)+len(b.SyncState) != 0 {
		t.Fatalf("rebound board: %+v %v", b, err)
	}
	if _, err := svc.Sync(ctx, allowed, "demo"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sync: %v", err)
	}
	if result, err := svc.Sync(ctx, allowed, ""); err != nil || len(result.Repos) != 0 || len(fake.calls) != calls {
		t.Fatalf("old binding synced: %+v %v", result, err)
	}
	if _, err := svc.Update(ctx, allowed, "demo", nil, strPtr("red")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update: %v", err)
	}
	r, err := svc.Add(ctx, allowed, "demo", "")
	if err != nil || r.FullName != "acme/new" || r.OpenPRs+r.OpenIssues != 0 || r.ColorTag != "" || r.LastSyncedAt != "" || r.DefaultBranch != "" {
		t.Fatalf("stale repo metadata: %+v %v", r, err)
	}
}

func TestSyncAllPagesAndKeepSnapshotsOnLaterFailure(t *testing.T) {
	svc, fake, _ := newTestService(t)
	initial := fake.handler()
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(body string) { _, _ = w.Write([]byte(body)) }
		if r.URL.Path == "/graphql" {
			var req struct{ Variables map[string]string }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			switch req.Variables["cursor"] {
			case "":
				write(`{"data":{"viewer":{"projectsV2":{"pageInfo":{"hasNextPage":true,"endCursor":"more-projects"},
					"nodes":[{"id":"P1","title":"First","items":{"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"more-items"}}}]}}}}`)
			case "more-items":
				if req.Variables["id"] != "P1" {
					t.Error("missing project id")
				}
				if fail.Load() {
					http.Error(w, "unavailable", 503)
					return
				}
				write(`{"data":{"node":{"items":{"nodes":[{"id":"I2","content":{"title":"Second card","repository":{"nameWithOwner":"acme/demo"}}}]}}}}`)
			case "more-projects":
				write(strings.Replace(projectsJSON, "P1", "P2", 1))
			default:
				t.Errorf("unexpected cursor %v", req.Variables)
			}
			return
		}
		if r.URL.Path == "/repos/acme/demo" {
			initial.ServeHTTP(w, r)
			return
		}
		q := r.URL.Query()
		switch q.Get("page") {
		case "":
			w.Header().Set("Link", `<https://api.github.com/repositories/123/ignored?page=2>; rel="next", <https://api.github.com/?page=2>; rel="last"`)
			initial.ServeHTTP(w, r)
		case "2":
			switch r.URL.Path {
			case "/repos/acme/demo/pulls", "/repos/acme/demo/issues":
				if q.Get("state") != "all" {
					t.Error("missing state")
				}
				write(`[{"number":22,"state":"open"}]`)
			case "/repos/acme/demo/commits":
				if q.Get("since") != "2026-01-01T00:00:00Z" || q.Get("sha") != "main" {
					t.Error("missing commit filters")
				}
				if fail.Load() {
					http.Error(w, "conflict", 409)
					return
				}
				write(`[{"sha":"ccc333","commit":{"author":{"date":"2026-12-20T00:00:00Z"}}}]`)
			default:
				t.Errorf("unexpected URL %s", r.URL)
			}
		default:
			t.Errorf("unexpected page %s", r.URL)
		}
	}))
	defer srv.Close()
	svc.client.APIBase = srv.URL
	ctx, allowed := t.Context(), []string{"demo"}
	if _, err := svc.Add(ctx, allowed, "demo", ""); err != nil {
		t.Fatal(err)
	}
	for _, failed := range []bool{false, true} {
		fail.Store(failed)
		res, err := svc.Sync(ctx, allowed, "demo")
		if err != nil || len(res.Repos) != 1 || (res.Repos[0].Status == "error") != failed || (len(res.Warnings) > 0) != failed {
			t.Fatalf("failed=%t sync=%+v err=%v", failed, res, err)
		}
		b, err := svc.Board(ctx, allowed, 2026, "2026-12-20", "demo")
		if err != nil || len(b.Items) != 5 || len(b.Projects) != 2 || len(b.Daily.Activities) != 2 ||
			len(b.Repos) != 1 || b.Repos[0].OpenPRs != 2 || b.Repos[0].OpenIssues != 2 {
			t.Fatalf("failed=%t board=%+v err=%v", failed, b, err)
		}
	}
}
