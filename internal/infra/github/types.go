// Package github holds the ATO-native GitHub dashboard: a server-side GitHub
// client, the synchronous cache sync, and the derived-state store used by the
// GitHub view in web/workbench.
package github

// Repo is one tracked GitHub repository bound to an ATO repository alias.
type Repo struct {
	Alias         string `json:"repo"`
	FullName      string `json:"full_name"`
	Owner         string `json:"owner"`
	Name          string `json:"name"`
	DefaultBranch string `json:"default_branch"`
	ColorTag      string `json:"color_tag"`
	Enabled       bool   `json:"enabled"`
	LastSyncedAt  string `json:"last_synced_at"`
	OpenPRs       int    `json:"open_prs"`
	OpenIssues    int    `json:"open_issues"`
}

// Binding maps an ATO repository alias to a GitHub repository full name.
type Binding struct {
	Alias    string `json:"repo"`
	FullName string `json:"full_name"`
}

// Item is one cached pull request or issue.
type Item struct {
	ID           string           `json:"id"`
	RepoFullName string           `json:"repo_full_name"`
	ItemType     string           `json:"item_type"`
	Number       int              `json:"number"`
	Title        string           `json:"title"`
	State        string           `json:"state"`
	IsDraft      bool             `json:"is_draft"`
	Author       string           `json:"author"`
	Labels       []string         `json:"labels"`
	URL          string           `json:"url"`
	CreatedAt    string           `json:"created_at"`
	UpdatedAt    string           `json:"updated_at"`
	Evidence     *EvidenceSummary `json:"evidence,omitempty"`
}

// ProjectItem is one cached Projects v2 card.
type ProjectItem struct {
	ID            string `json:"id"`
	ProjectID     string `json:"project_id"`
	ProjectTitle  string `json:"project_title"`
	RepoFullName  string `json:"repo_full_name"`
	ContentType   string `json:"content_type"`
	ContentNumber int    `json:"content_number"`
	Title         string `json:"title"`
	StatusName    string `json:"status_name"`
	Priority      string `json:"priority"`
	Iteration     string `json:"iteration"`
	URL           string `json:"url"`
	UpdatedAt     string `json:"updated_at"`
}

// Activity is one dated activity record that feeds the heatmap and daily view.
type Activity struct {
	ID           string `json:"id"`
	RepoFullName string `json:"repo_full_name"`
	Type         string `json:"activity_type"`
	OccurredAt   string `json:"occurred_at"`
	Date         string `json:"activity_date"`
	Title        string `json:"title"`
	Summary      string `json:"summary"`
	RefID        string `json:"ref_id"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	URL          string `json:"url"`
}

// HeatmapDay aggregates the activities of one UTC date.
type HeatmapDay struct {
	Date    string `json:"date"`
	Count   int    `json:"count"`
	Commits int    `json:"commits"`
	PRs     int    `json:"prs"`
	Issues  int    `json:"issues"`
}

// DailyRecord is the activity list of one day.
type DailyRecord struct {
	Date       string     `json:"date"`
	Activities []Activity `json:"activities"`
}

// SyncState is the last synchronization outcome for one scope.
type SyncState struct {
	Scope        string `json:"scope"`
	LastSyncedAt string `json:"last_synced_at"`
	Status       string `json:"status"`
	Error        string `json:"error_message,omitempty"`
}

// Board is the authorized dashboard snapshot served by github_board.
type Board struct {
	Year      int           `json:"year"`
	Date      string        `json:"date"`
	Repos     []Repo        `json:"repos"`
	Available []Binding     `json:"available_repos"`
	Items     []Item        `json:"items"`
	Projects  []ProjectItem `json:"projects"`
	Heatmap   []HeatmapDay  `json:"heatmap"`
	Daily     DailyRecord   `json:"daily"`
	SyncState []SyncState   `json:"sync_state"`
	Warnings  []string      `json:"warnings,omitempty"`
}

// RepoSync reports the outcome for one repository during a sync.
type RepoSync struct {
	Repo       string `json:"repo"`
	FullName   string `json:"full_name"`
	Status     string `json:"status"`
	Error      string `json:"error_message,omitempty"`
	Items      int    `json:"items"`
	Activities int    `json:"activities"`
}

// SyncResult is the receipt of one github_sync call.
type SyncResult struct {
	Repos    []RepoSync `json:"repos"`
	Projects int        `json:"projects"`
	Warnings []string   `json:"warnings,omitempty"`
}
