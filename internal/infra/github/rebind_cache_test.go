package github

import (
	"context"
	"path/filepath"
	"testing"
)

func TestRebindAliasPurgesStaleCacheAndSyncState(t *testing.T) {
	ctx := context.Background()
	old, _, _ := newTestService(t)
	oldAllowed := []string{"demo"}
	if _, err := old.Add(ctx, oldAllowed, "demo", "blue"); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Sync(ctx, oldAllowed, "demo"); err != nil {
		t.Fatal(err)
	}
	before, err := old.Board(ctx, oldAllowed, 2026, "2026-12-19", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Items) == 0 || len(before.Projects) == 0 || len(before.SyncState) == 0 {
		t.Fatalf("old snapshot was not populated: %+v", before)
	}
	cfg := old.cfg
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	cfg.Bindings = []Binding{{Alias: "rebound", FullName: "acme/demo"}}
	svc, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	allowed := []string{"rebound"}
	repo, err := svc.Add(ctx, allowed, "rebound", "purple")
	if err != nil {
		t.Fatal(err)
	}
	if repo.FullName != "acme/demo" || repo.ColorTag != "purple" || repo.LastSyncedAt != "" ||
		repo.OpenPRs != 0 || repo.OpenIssues != 0 || repo.DefaultBranch != "" {
		t.Fatalf("rebound repo metadata inherited stale state: %+v", repo)
	}
	board, err := svc.Board(ctx, allowed, 2026, "2026-12-19", "rebound")
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Repos) != 1 || len(board.Items) != 0 || len(board.Projects) != 0 ||
		len(board.Heatmap) != 0 || len(board.Daily.Activities) != 0 || len(board.SyncState) != 0 {
		t.Fatalf("rebound alias exposed stale cache rows: %+v", board)
	}

	result, err := svc.Sync(ctx, allowed, "rebound")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Repos) != 1 || result.Repos[0].Status != "success" || result.Repos[0].Items != 3 {
		t.Fatalf("sync after rebind: %+v", result)
	}
	board, err = svc.Board(ctx, allowed, 2026, "2026-12-19", "rebound")
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Items) != 3 || len(board.Projects) != 1 || len(board.SyncState) == 0 {
		t.Fatalf("sync after rebind did not rebuild cache: %+v", board)
	}
}

func TestAddRepoPurgesOnlyDisplacedFullNameCaches(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "github-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.AddRepo(ctx, Binding{Alias: "old", FullName: "acme/one"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddRepo(ctx, Binding{Alias: "keep", FullName: "acme/two"}, ""); err != nil {
		t.Fatal(err)
	}
	for _, fullName := range []string{"acme/one", "acme/two"} {
		if err := store.ReplaceRepoSnapshot(ctx, fullName, "main",
			[]Item{{ID: "pr:1", RepoFullName: fullName, ItemType: "pr", Number: 1, Title: "cached PR", State: "OPEN"}},
			[]Activity{{ID: fullName + ":commit-a", RepoFullName: fullName, Type: "commit", Date: "2026-01-02", Title: "cached activity"}},
			1, 0, "2026-01-02T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ReplaceProjectItems(ctx, []ProjectItem{
		{ID: "I1", ProjectID: "P1", RepoFullName: "acme/one", Title: "old card"},
		{ID: "I2", ProjectID: "P1", RepoFullName: "acme/two", Title: "kept card"},
	}, "2026-01-02T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddRepo(ctx, Binding{Alias: "new", FullName: "acme/one"}, ""); err != nil {
		t.Fatal(err)
	}

	items, err := store.Items(ctx, []string{"acme/one"})
	if err != nil || len(items) != 0 {
		t.Fatalf("displaced item cache = %+v, %v", items, err)
	}
	activities, err := store.ActivitiesBetween(ctx, []string{"acme/one"}, "2026-01-01", "2026-01-03")
	if err != nil || len(activities) != 0 {
		t.Fatalf("displaced activity cache = %+v, %v", activities, err)
	}
	projects, err := store.ProjectItems(ctx, []string{"acme/one"}, true)
	if err != nil || len(projects) != 0 {
		t.Fatalf("displaced project cache = %+v, %v", projects, err)
	}
	keptItems, err := store.Items(ctx, []string{"acme/two"})
	if err != nil || len(keptItems) != 1 {
		t.Fatalf("kept item cache = %+v, %v", keptItems, err)
	}
	keptProjects, err := store.ProjectItems(ctx, []string{"acme/two"}, true)
	if err != nil || len(keptProjects) != 1 {
		t.Fatalf("kept project cache = %+v, %v", keptProjects, err)
	}
	states, err := store.SyncStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stateByScope := map[string]SyncState{}
	for _, state := range states {
		stateByScope[state.Scope] = state
	}
	if _, ok := stateByScope["repo:acme/one"]; ok {
		t.Fatalf("displaced repo sync state retained: %+v", states)
	}
	if _, ok := stateByScope["repo:acme/two"]; !ok {
		t.Fatalf("kept repo sync state missing: %+v", states)
	}
	if _, ok := stateByScope["projects"]; ok {
		t.Fatalf("global projects sync state retained after purge: %+v", states)
	}
	repos, err := store.ListRepos(ctx)
	if err != nil || len(repos) != 2 {
		t.Fatalf("tracked repos = %+v, %v", repos, err)
	}
	byAlias := map[string]Repo{}
	for _, repo := range repos {
		byAlias[repo.Alias] = repo
	}
	if _, ok := byAlias["old"]; ok || byAlias["new"].FullName != "acme/one" || byAlias["keep"].FullName != "acme/two" {
		t.Fatalf("unexpected tracked mappings: %+v", repos)
	}
}

func TestReAddSameBindingPreservesCachedSnapshot(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newTestService(t)
	allowed := []string{"demo"}
	if _, err := svc.Add(ctx, allowed, "demo", "blue"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, allowed, "demo"); err != nil {
		t.Fatal(err)
	}
	before, err := svc.Board(ctx, allowed, 2026, "2026-12-19", "demo")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := svc.Add(ctx, allowed, "demo", "green")
	if err != nil {
		t.Fatal(err)
	}
	if repo.ColorTag != "green" || repo.LastSyncedAt == "" {
		t.Fatalf("re-added repo metadata lost: %+v", repo)
	}
	after, err := svc.Board(ctx, allowed, 2026, "2026-12-19", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Items) != len(before.Items) || len(after.Projects) != len(before.Projects) ||
		len(after.SyncState) != len(before.SyncState) || len(after.Daily.Activities) != len(before.Daily.Activities) {
		t.Fatalf("re-adding an existing binding cleared its cache: before=%+v after=%+v", before, after)
	}
}
