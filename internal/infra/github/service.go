package github

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"
)

// PREvidence only reads the local cache. The caller supplies visible aliases.
func (s *Service) PREvidence(ctx context.Context, visible []string, repo string, number int) (PREvidence, error) {
	if !aliasSet(visible)[repo] {
		return PREvidence{}, ErrForbidden
	}
	b, ok := s.bindings[repo]
	if !ok || number <= 0 {
		return PREvidence{}, ErrUsage
	}
	return s.store.evidence(ctx, b, number)
}

// RefreshPREvidence requires both visibility and the caller's control grant.
// Transport resolves these sets independently before invoking the mutation.
func (s *Service) RefreshPREvidence(ctx context.Context, visible, controlled []string, repo string, number int) (PREvidence, error) {
	if !aliasSet(visible)[repo] || !aliasSet(controlled)[repo] {
		return PREvidence{}, ErrForbidden
	}
	b, ok := s.bindings[repo]
	if !ok || number <= 0 {
		return PREvidence{}, ErrUsage
	}
	base, err := s.store.baseline(ctx, b.FullName, number)
	if err != nil {
		return PREvidence{}, err
	}
	if base.alias != b.Alias {
		return PREvidence{}, ErrNotFound
	}
	var pull restPull
	_, err = s.client.do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d", b.FullName, number), nil, &pull)
	var e *PREvidence
	switch {
	case err != nil:
		e = unavailable(b.FullName, number, base.rows[number].head, "sync_error")
	case pull.Number != number:
		e = unavailable(b.FullName, number, base.rows[number].head, "missing_pr")
	case pull.State != "open":
		e = unavailable(b.FullName, number, pull.Head.SHA, "missing_pr")
	default:
		syncer := Syncer{Client: s.client, Store: s.store, Now: s.now}
		e = syncer.fetchEvidence(ctx, b.FullName, map[int]string{number: pull.Head.SHA}, &evidenceBudget{client: s.client}, true)[number]
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		e = unavailable(b.FullName, number, base.rows[number].head, "sync_error")
	}
	if err := s.store.publishOne(writeCtx, base, e); err != nil {
		return PREvidence{}, err
	}
	// Preserve the terminal cache receipt when the caller disconnected.
	// Read back the winning sample with its retained history.
	return s.PREvidence(writeCtx, visible, repo, number)
}

// Config configures the GitHub dashboard service.
type Config struct {
	Token      string
	Bindings   []Binding
	DBPath     string
	APIBase    string
	HTTPClient *http.Client
	Now        func() time.Time
}

// Service owns the dashboard cache and the GitHub client for one ATO service.
type Service struct {
	cfg      Config
	bindings map[string]Binding
	ordered  []Binding
	store    *Store
	client   *Client
	now      func() time.Time
	syncMu   sync.Mutex
}

// Open validates bindings and opens the cache.
func Open(cfg Config) (*Service, error) {
	if cfg.Token == "" || cfg.DBPath == "" || len(cfg.Bindings) == 0 {
		return nil, ErrUsage
	}
	bindings := map[string]Binding{}
	names := map[string]bool{}
	for _, b := range cfg.Bindings {
		if !validAlias(b.Alias) {
			return nil, ErrUsage
		}
		if _, _, ok := splitFullName(b.FullName); !ok {
			return nil, ErrUsage
		}
		if _, dup := bindings[b.Alias]; dup || names[b.FullName] {
			return nil, ErrUsage
		}
		bindings[b.Alias] = b
		names[b.FullName] = true
	}
	store, err := OpenStore(cfg.DBPath)
	if err != nil {
		return nil, err
	}
	client := NewClient(cfg.Token, cfg.HTTPClient)
	if cfg.APIBase != "" {
		client.APIBase = cfg.APIBase
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	ordered := make([]Binding, 0, len(bindings))
	for _, b := range bindings {
		ordered = append(ordered, b)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Alias < ordered[j].Alias })
	return &Service{cfg: cfg, bindings: bindings, ordered: ordered, store: store, client: client, now: now}, nil
}

// Close releases the cache database.
func (s *Service) Close() error {
	if s == nil || s.store == nil {
		return nil
	}
	return s.store.Close()
}

func validAlias(alias string) bool {
	if alias == "" || len(alias) > 64 {
		return false
	}
	for _, r := range alias {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return alias != "." && alias != ".."
}

func validColorTag(tag string) bool {
	if len(tag) > 32 {
		return false
	}
	for _, r := range tag {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '#' || r == '_' || r == '-' || r == '.' || r == ',' || r == ' ' || r == '(' || r == ')') {
			return false
		}
	}
	return true
}

func aliasSet(allowed []string) map[string]bool {
	out := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		out[a] = true
	}
	return out
}

// A cached alias may have been removed or rebound in the server configuration.
func (s *Service) tracked(ctx context.Context) ([]Repo, error) {
	rows, err := s.store.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	current := rows[:0]
	for _, r := range rows {
		if b, ok := s.bindings[r.Alias]; ok && b.FullName == r.FullName {
			current = append(current, r)
		}
	}
	return current, nil
}

// Board returns the authorized dashboard snapshot. allowed lists the ATO
// repository aliases the caller may access.
func (s *Service) Board(ctx context.Context, allowed []string, year int, date, repoAlias string) (Board, error) {
	now := s.now().UTC()
	if year == 0 {
		year = now.Year()
	}
	if year < 2008 || year > 2100 {
		return Board{}, ErrUsage
	}
	if date == "" {
		date = now.Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return Board{}, ErrUsage
	}
	allow := aliasSet(allowed)
	if repoAlias != "" && !allow[repoAlias] {
		return Board{}, ErrForbidden
	}
	allRepos, err := s.tracked(ctx)
	if err != nil {
		return Board{}, err
	}
	tracked := map[string]bool{}
	for _, r := range allRepos {
		tracked[r.Alias] = true
	}
	selected := []Repo{}
	fullNames := []string{}
	for _, r := range allRepos {
		if !allow[r.Alias] || repoAlias != "" && r.Alias != repoAlias {
			continue
		}
		selected = append(selected, r)
		fullNames = append(fullNames, r.FullName)
	}
	available := []Binding{}
	for _, b := range s.ordered {
		if !allow[b.Alias] || tracked[b.Alias] || repoAlias != "" && b.Alias != repoAlias {
			continue
		}
		available = append(available, b)
	}
	items, err := s.store.Items(ctx, fullNames)
	if err != nil {
		return Board{}, err
	}
	yearActs, err := s.store.ActivitiesBetween(ctx, fullNames, fmt.Sprintf("%d-01-01", year), fmt.Sprintf("%d-12-31", year))
	if err != nil {
		return Board{}, err
	}
	dailyActs, err := s.store.ActivitiesBetween(ctx, fullNames, date, date)
	if err != nil {
		return Board{}, err
	}
	projects, err := s.store.ProjectItems(ctx, fullNames, true)
	if err != nil {
		return Board{}, err
	}
	states, err := s.store.SyncStates(ctx)
	if err != nil {
		return Board{}, err
	}
	selectedScopes := map[string]bool{"projects": len(fullNames) > 0}
	for _, fn := range fullNames {
		selectedScopes["repo:"+fn] = true
	}
	filteredStates := []SyncState{}
	for _, st := range states {
		if selectedScopes[st.Scope] {
			filteredStates = append(filteredStates, st)
		}
	}
	return Board{
		Year: year, Date: date, Repos: selected, Available: available, Items: items, Projects: projects,
		Heatmap: aggregateHeatmap(yearActs), Daily: DailyRecord{Date: date, Activities: dailyActs},
		SyncState: filteredStates,
	}, nil
}

func aggregateHeatmap(activities []Activity) []HeatmapDay {
	byDate := map[string]*HeatmapDay{}
	for _, a := range activities {
		if a.Date == "" {
			continue
		}
		day := byDate[a.Date]
		if day == nil {
			day = &HeatmapDay{Date: a.Date}
			byDate[a.Date] = day
		}
		day.Count++
		switch a.Type {
		case "commit":
			day.Commits++
		case "pr":
			day.PRs++
		case "issue":
			day.Issues++
		}
	}
	out := make([]HeatmapDay, 0, len(byDate))
	for _, day := range byDate {
		out = append(out, *day)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out
}

// Sync refreshes cached data for one tracked repository or all allowed enabled ones.
func (s *Service) Sync(ctx context.Context, allowed []string, repoAlias string) (SyncResult, error) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	allow := aliasSet(allowed)
	tracked, err := s.tracked(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	targets := []Repo{}
	if repoAlias != "" {
		if !allow[repoAlias] {
			return SyncResult{}, ErrForbidden
		}
		found := false
		for _, r := range tracked {
			if r.Alias == repoAlias {
				targets = []Repo{r}
				found = true
				break
			}
		}
		if !found {
			return SyncResult{}, ErrNotFound
		}
	} else {
		for _, r := range tracked {
			if allow[r.Alias] && r.Enabled {
				targets = append(targets, r)
			}
		}
		if len(targets) == 0 {
			return SyncResult{Repos: []RepoSync{}}, nil
		}
	}
	syncer := &Syncer{Client: s.client, Store: s.store, Now: s.now}
	return syncer.Sync(ctx, targets)
}

// Add starts tracking a bound repository.
func (s *Service) Add(ctx context.Context, allowed []string, repoAlias, colorTag string) (Repo, error) {
	if !validColorTag(colorTag) {
		return Repo{}, ErrUsage
	}
	allow := aliasSet(allowed)
	if !allow[repoAlias] {
		return Repo{}, ErrForbidden
	}
	b, ok := s.bindings[repoAlias]
	if !ok {
		return Repo{}, ErrNotFound
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return s.store.AddRepo(ctx, b, colorTag)
}

// Update changes the enabled flag and color tag of a tracked repository.
func (s *Service) Update(ctx context.Context, allowed []string, repoAlias string, enabled *bool, colorTag *string) (Repo, error) {
	allow := aliasSet(allowed)
	if !allow[repoAlias] {
		return Repo{}, ErrForbidden
	}
	if colorTag != nil && !validColorTag(*colorTag) {
		return Repo{}, ErrUsage
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return s.store.UpdateRepo(ctx, s.bindings[repoAlias], enabled, colorTag)
}

// Remove stops tracking a repository and drops its cached rows.
func (s *Service) Remove(ctx context.Context, allowed []string, repoAlias string) error {
	allow := aliasSet(allowed)
	if !allow[repoAlias] {
		return ErrForbidden
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return s.store.DeleteRepo(ctx, s.bindings[repoAlias])
}

// Bindings lists configured bindings in alias order.
func (s *Service) Bindings() []Binding {
	out := make([]Binding, len(s.ordered))
	copy(out, s.ordered)
	return out
}
