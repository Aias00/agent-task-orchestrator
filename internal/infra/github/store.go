package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS github_tracked_repos (
	repo TEXT PRIMARY KEY,
	full_name TEXT NOT NULL UNIQUE,
	owner TEXT NOT NULL,
	name TEXT NOT NULL,
	default_branch TEXT NOT NULL DEFAULT '',
	color_tag TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	last_synced_at TEXT NOT NULL DEFAULT '',
	open_prs INTEGER NOT NULL DEFAULT 0,
	open_issues INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS github_tracked_items (
	repo_full_name TEXT NOT NULL,
	item_id TEXT NOT NULL,
	item_type TEXT NOT NULL,
	number INTEGER NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL DEFAULT '',
	is_draft INTEGER NOT NULL DEFAULT 0,
	author TEXT NOT NULL DEFAULT '',
	labels_json TEXT NOT NULL DEFAULT '[]',
	url TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (repo_full_name, item_id)
);
CREATE INDEX IF NOT EXISTS idx_github_tracked_items_type ON github_tracked_items(item_type, state);
CREATE TABLE IF NOT EXISTS github_project_items (
	item_id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	project_title TEXT NOT NULL DEFAULT '',
	repo_full_name TEXT NOT NULL DEFAULT '',
	content_type TEXT NOT NULL DEFAULT '',
	content_number INTEGER NOT NULL DEFAULT 0,
	title TEXT NOT NULL DEFAULT '',
	status_name TEXT NOT NULL DEFAULT '',
	priority TEXT NOT NULL DEFAULT '',
	iteration TEXT NOT NULL DEFAULT '',
	url TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS github_daily_activities (
	activity_id TEXT PRIMARY KEY,
	repo_full_name TEXT NOT NULL,
	activity_type TEXT NOT NULL,
	occurred_at TEXT NOT NULL,
	activity_date TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	ref_id TEXT NOT NULL DEFAULT '',
	additions INTEGER NOT NULL DEFAULT 0,
	deletions INTEGER NOT NULL DEFAULT 0,
	url TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_github_daily_activities_date ON github_daily_activities(activity_date);
CREATE INDEX IF NOT EXISTS idx_github_daily_activities_repo_date ON github_daily_activities(repo_full_name, activity_date);
CREATE TABLE IF NOT EXISTS github_sync_state (
	scope_key TEXT PRIMARY KEY,
	last_synced_at TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'idle',
	error_message TEXT NOT NULL DEFAULT ''
);
`

// Store is the GitHub dashboard cache. It is derived state kept in a dedicated
// SQLite file beside the ATO state directory.
type Store struct {
	db *sql.DB
}

// OpenStore opens or creates the cache at path.
func OpenStore(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("github cache path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("github cache directory: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	loc := url.URL{Scheme: "file", Path: slash}
	query := url.Values{"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "foreign_keys(ON)"}}
	loc.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", loc.String())
	if err != nil {
		return nil, fmt.Errorf("open github cache: %w", err)
	}
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("github cache schema: %w", err)
	}
	_ = os.Chmod(abs, 0o600)
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) ListRepos(ctx context.Context) ([]Repo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo, full_name, owner, name, default_branch, color_tag,
		enabled, last_synced_at, open_prs, open_issues FROM github_tracked_repos ORDER BY full_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Repo{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type scanner interface{ Scan(...any) error }

func scanRepo(row scanner) (Repo, error) {
	var r Repo
	var enabled int
	err := row.Scan(&r.Alias, &r.FullName, &r.Owner, &r.Name, &r.DefaultBranch, &r.ColorTag,
		&enabled, &r.LastSyncedAt, &r.OpenPRs, &r.OpenIssues)
	r.Enabled = enabled != 0
	return r, err
}

func getRepo(ctx context.Context, tx *sql.Tx, b Binding) (Repo, error) {
	r, err := scanRepo(tx.QueryRowContext(ctx, `SELECT repo, full_name, owner, name, default_branch, color_tag,
		enabled, last_synced_at, open_prs, open_issues FROM github_tracked_repos WHERE repo = ? AND full_name = ?`, b.Alias, b.FullName))
	if errors.Is(err, sql.ErrNoRows) {
		return Repo{}, ErrNotFound
	}
	return r, err
}

// ErrNotFound reports a missing tracked repository.
var ErrNotFound = errors.New("github repository is not tracked")

// purgeRepoCache drops derived cache rows and sync status for one repository.
// The Projects v2 success state is global across bindings, so purging a
// repository's project cards also invalidates that status until the next sync.
func purgeRepoCache(ctx context.Context, tx *sql.Tx, fullName string) error {
	for _, stmt := range []struct {
		query string
		arg   any
	}{
		{`DELETE FROM github_tracked_items WHERE repo_full_name = ?`, fullName},
		{`DELETE FROM github_daily_activities WHERE repo_full_name = ?`, fullName},
		{`DELETE FROM github_project_items WHERE repo_full_name = ?`, fullName},
		{`DELETE FROM github_sync_state WHERE scope_key = ?`, "repo:" + fullName},
		{`DELETE FROM github_sync_state WHERE scope_key = 'projects'`, nil},
	} {
		if stmt.arg == nil {
			if _, err := tx.ExecContext(ctx, stmt.query); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt.query, stmt.arg); err != nil {
			return err
		}
	}
	return nil
}

// AddRepo starts tracking binding, enabling it and updating its color tag.
func (s *Store) AddRepo(ctx context.Context, b Binding, colorTag string) (Repo, error) {
	owner, name, ok := splitFullName(b.FullName)
	if !ok {
		return Repo{}, errors.New("invalid GitHub repository name")
	}
	var out Repo
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var existing int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM github_tracked_repos
			WHERE repo = ? AND full_name = ?`, b.Alias, b.FullName).Scan(&existing); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT full_name FROM github_tracked_repos
			WHERE (repo = ? AND full_name <> ?) OR (full_name = ? AND repo <> ?)`,
			b.Alias, b.FullName, b.FullName, b.Alias)
		if err != nil {
			return err
		}
		stale := map[string]bool{}
		for rows.Next() {
			var fullName string
			if err := rows.Scan(&fullName); err != nil {
				_ = rows.Close()
				return err
			}
			stale[fullName] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if existing == 0 {
			// A new or rebound binding must not inherit cached rows or sync
			// status from a previous alias or owner.
			stale[b.FullName] = true
		}
		// Configured aliases and full names are unique. Discard only obsolete
		// mappings so a newly tracked binding starts with fresh metadata.
		if _, err := tx.ExecContext(ctx, `DELETE FROM github_tracked_repos
			WHERE (repo = ? AND full_name <> ?) OR (full_name = ? AND repo <> ?)`,
			b.Alias, b.FullName, b.FullName, b.Alias); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO github_tracked_repos
			(repo, full_name, owner, name, color_tag, enabled) VALUES (?, ?, ?, ?, ?, 1)
			ON CONFLICT(repo) DO UPDATE SET enabled = 1,
				color_tag = CASE WHEN excluded.color_tag != '' THEN excluded.color_tag ELSE github_tracked_repos.color_tag END`,
			b.Alias, b.FullName, owner, name, colorTag); err != nil {
			return err
		}
		for fullName := range stale {
			if err := purgeRepoCache(ctx, tx, fullName); err != nil {
				return err
			}
		}
		out, err = getRepo(ctx, tx, b)
		return err
	})
	return out, err
}

// UpdateRepo changes the enabled flag and color tag of a tracked repository.
func (s *Store) UpdateRepo(ctx context.Context, b Binding, enabled *bool, colorTag *string) (Repo, error) {
	var out Repo
	err := s.tx(ctx, func(tx *sql.Tx) error {
		cur, err := getRepo(ctx, tx, b)
		if err != nil {
			return err
		}
		if enabled != nil {
			cur.Enabled = *enabled
		}
		if colorTag != nil {
			cur.ColorTag = *colorTag
		}
		if _, err := tx.ExecContext(ctx, `UPDATE github_tracked_repos SET enabled = ?, color_tag = ? WHERE repo = ?`,
			boolInt(cur.Enabled), cur.ColorTag, b.Alias); err != nil {
			return err
		}
		out = cur
		return nil
	})
	return out, err
}

// DeleteRepo stops tracking alias and drops its cached rows. Missing aliases are a no-op.
func (s *Store) DeleteRepo(ctx context.Context, b Binding) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		cur, err := getRepo(ctx, tx, b)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := purgeRepoCache(ctx, tx, cur.FullName); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM github_tracked_repos WHERE repo = ?`, b.Alias)
		return err
	})
}

// ReplaceRepoSnapshot swaps the cached items and activities of one repository.
func (s *Store) ReplaceRepoSnapshot(ctx context.Context, fullName, defaultBranch string, items []Item,
	activities []Activity, openPRs, openIssues int, syncedAt string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM github_tracked_items WHERE repo_full_name = ?`, fullName); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM github_daily_activities WHERE repo_full_name = ?`, fullName); err != nil {
			return err
		}
		for _, it := range items {
			labels, err := json.Marshal(it.Labels)
			if err != nil {
				return err
			}
			if it.Labels == nil {
				labels = []byte("[]")
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO github_tracked_items
				(repo_full_name, item_id, item_type, number, title, state, is_draft, author, labels_json, url, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				fullName, it.ID, it.ItemType, it.Number, it.Title, it.State, boolInt(it.IsDraft), it.Author,
				string(labels), it.URL, it.CreatedAt, it.UpdatedAt); err != nil {
				return err
			}
		}
		for _, a := range activities {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO github_daily_activities
				(activity_id, repo_full_name, activity_type, occurred_at, activity_date, title, summary, ref_id, additions, deletions, url)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				a.ID, fullName, a.Type, a.OccurredAt, a.Date, a.Title, a.Summary, a.RefID, a.Additions, a.Deletions, a.URL); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE github_tracked_repos SET default_branch = ?, open_prs = ?, open_issues = ?,
			last_synced_at = ? WHERE full_name = ?`, defaultBranch, openPRs, openIssues, syncedAt, fullName); err != nil {
			return err
		}
		return setSyncState(ctx, tx, "repo:"+fullName, syncedAt, "success", "")
	})
}

// ReplaceProjectItems swaps all cached Projects v2 cards.
func (s *Store) ReplaceProjectItems(ctx context.Context, items []ProjectItem, syncedAt string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM github_project_items`); err != nil {
			return err
		}
		for _, p := range items {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO github_project_items
				(item_id, project_id, project_title, repo_full_name, content_type, content_number, title, status_name, priority, iteration, url, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				p.ID, p.ProjectID, p.ProjectTitle, p.RepoFullName, p.ContentType, p.ContentNumber, p.Title,
				p.StatusName, p.Priority, p.Iteration, p.URL, p.UpdatedAt); err != nil {
				return err
			}
		}
		return setSyncState(ctx, tx, "projects", syncedAt, "success", "")
	})
}

// MarkSyncError records a failed sync scope without discarding cached rows.
func (s *Store) MarkSyncError(ctx context.Context, scope, message string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var last string
		_ = tx.QueryRowContext(ctx, `SELECT last_synced_at FROM github_sync_state WHERE scope_key = ?`, scope).Scan(&last)
		return setSyncState(ctx, tx, scope, last, "error", message)
	})
}

func setSyncState(ctx context.Context, tx *sql.Tx, scope, syncedAt, status, message string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO github_sync_state (scope_key, last_synced_at, status, error_message)
		VALUES (?, ?, ?, ?) ON CONFLICT(scope_key) DO UPDATE SET last_synced_at = excluded.last_synced_at,
		status = excluded.status, error_message = excluded.error_message`, scope, syncedAt, status, message)
	return err
}

func (s *Store) SyncStates(ctx context.Context) ([]SyncState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT scope_key, last_synced_at, status, error_message FROM github_sync_state ORDER BY scope_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SyncState{}
	for rows.Next() {
		var st SyncState
		if err := rows.Scan(&st.Scope, &st.LastSyncedAt, &st.Status, &st.Error); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func anySlice(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func (s *Store) Items(ctx context.Context, fullNames []string) ([]Item, error) {
	if len(fullNames) == 0 {
		return []Item{}, nil
	}
	q := `SELECT repo_full_name, item_id, item_type, number, title, state, is_draft, author, labels_json, url, created_at, updated_at
		FROM github_tracked_items WHERE repo_full_name IN (` + placeholders(len(fullNames)) + `)
		ORDER BY updated_at DESC, number DESC`
	rows, err := s.db.QueryContext(ctx, q, anySlice(fullNames)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Item{}
	for rows.Next() {
		var it Item
		var draft int
		var labels string
		if err := rows.Scan(&it.RepoFullName, &it.ID, &it.ItemType, &it.Number, &it.Title, &it.State,
			&draft, &it.Author, &labels, &it.URL, &it.CreatedAt, &it.UpdatedAt); err != nil {
			return nil, err
		}
		it.IsDraft = draft != 0
		_ = json.Unmarshal([]byte(labels), &it.Labels)
		if it.Labels == nil {
			it.Labels = []string{}
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) ActivitiesBetween(ctx context.Context, fullNames []string, fromDate, toDate string) ([]Activity, error) {
	if len(fullNames) == 0 {
		return []Activity{}, nil
	}
	args := append(anySlice(fullNames), fromDate, toDate)
	q := `SELECT activity_id, repo_full_name, activity_type, occurred_at, activity_date, title, summary, ref_id, additions, deletions, url
		FROM github_daily_activities WHERE repo_full_name IN (` + placeholders(len(fullNames)) + `)
		AND activity_date >= ? AND activity_date <= ? ORDER BY occurred_at DESC, activity_id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.RepoFullName, &a.Type, &a.OccurredAt, &a.Date, &a.Title, &a.Summary,
			&a.RefID, &a.Additions, &a.Deletions, &a.URL); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ProjectItems(ctx context.Context, fullNames []string, filterRepo bool) ([]ProjectItem, error) {
	q := `SELECT item_id, project_id, project_title, repo_full_name, content_type, content_number, title, status_name, priority, iteration, url, updated_at
		FROM github_project_items`
	var args []any
	if filterRepo {
		if len(fullNames) == 0 {
			return []ProjectItem{}, nil
		}
		q += ` WHERE repo_full_name IN (` + placeholders(len(fullNames)) + `)`
		args = anySlice(fullNames)
	}
	q += ` ORDER BY updated_at DESC, item_id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProjectItem{}
	for rows.Next() {
		var p ProjectItem
		if err := rows.Scan(&p.ID, &p.ProjectID, &p.ProjectTitle, &p.RepoFullName, &p.ContentType, &p.ContentNumber,
			&p.Title, &p.StatusName, &p.Priority, &p.Iteration, &p.URL, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func splitFullName(fullName string) (owner, name string, ok bool) {
	parts := strings.Split(fullName, "/")
	if len(parts) != 2 || !validSegment(parts[0]) || !validSegment(parts[1]) {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func validSegment(s string) bool {
	if s == "" || len(s) > 100 || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}
