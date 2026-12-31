package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
)

const (
	githubPath            = "/webhooks/github"
	githubAssociations    = "/manage/github/associations"
	githubSignatureHeader = "X-Hub-Signature-256"
	githubDeliveryHeader  = "X-GitHub-Delivery"
	githubEventHeader     = "X-GitHub-Event"
	githubDefaultAPI      = "https://api.github.com"
	maxGitHubEventBytes   = 1 << 20
	maxGitHubBodyText     = 4096
	maxGitHubTitleText    = 300
	maxGitHubArgsText     = 2048
	githubAttemptLimit    = 6
)

var (
	githubLoginRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	githubDeliveryRE   = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	githubCommandRE    = regexp.MustCompile(`^/[A-Za-z0-9_-]+( [A-Za-z0-9_:-]+)?$`)
	githubNumberRE     = regexp.MustCompile(`^[0-9]{1,12}$`)
	githubPlaceholder  = regexp.MustCompile(`\{[a-z][a-z0-9_.]*\}`)
	githubLabelChars   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.: -]{0,99}$`)
	githubAllowedEvent = map[string]bool{"issues": true, "issue_comment": true, "pull_request": true, "ping": true}
	githubPRActions    = map[string]bool{"opened": true, "reopened": true, "synchronize": true, "ready_for_review": true, "converted_to_draft": true}
	githubPlaceholders = map[string]bool{
		"issue.number": true, "issue.title": true, "issue.body": true, "issue.url": true, "issue.labels": true,
		"pr.number": true, "pr.title": true, "pr.body": true, "pr.url": true,
		"pr.head_sha": true, "pr.head_ref": true, "pr.base_ref": true,
		"sender": true, "command_args": true, "comment_url": true,
	}
)

type githubConfig struct {
	WebhookSecretEnv string                     `json:"webhook_secret_env"`
	TokenEnv         string                     `json:"token_env"`
	Repositories     map[string]githubRepoEntry `json:"repositories"`
}

type githubRepoEntry struct {
	Repo      string           `json:"repo"`
	Senders   []string         `json:"senders"`
	Triggers  githubTriggers   `json:"triggers"`
	Writeback *githubWriteback `json:"writeback,omitempty"`
}

type githubTriggers struct {
	IssueLabel     *githubLabelTrigger   `json:"issue_label,omitempty"`
	CommentCommand *githubCommentTrigger `json:"comment_command,omitempty"`
	PullRequest    *githubPullTrigger    `json:"pull_request,omitempty"`
}

type githubLabelTrigger struct {
	Labels []string        `json:"labels"`
	Spec   json.RawMessage `json:"spec"`
}

type githubCommentTrigger struct {
	Command string          `json:"command"`
	Spec    json.RawMessage `json:"spec"`
}

type githubPullTrigger struct {
	Actions []string        `json:"actions"`
	Spec    json.RawMessage `json:"spec"`
}

type githubWriteback struct {
	Comments bool              `json:"comments"`
	Labels   map[string]string `json:"labels,omitempty"`
}

type githubSettings struct {
	secret          string
	token           string
	apiBase         string
	taskWebURL      string
	trustedProxies  []netip.Prefix
	trustUnixSocket bool
	routes          map[string]githubRoute
}

type githubRoute struct {
	repo           string
	senders        map[string]bool
	issueLabels    map[string]bool
	issueSpec      json.RawMessage
	commentCommand string
	commentSpec    json.RawMessage
	pullActions    map[string]bool
	pullSpec       json.RawMessage
	writeback      *githubWriteback
}

func validGitHubFullName(full string) bool {
	owner, name, ok := strings.Cut(full, "/")
	if !ok || strings.Contains(name, "/") {
		return false
	}
	if !githubLoginRE.MatchString(owner) {
		return false
	}
	if name == "." || name == ".." || len(name) > 100 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func compileGitHub(cfg githubConfig) (*githubSettings, error) {
	webhookSecret, err := secret(cfg.WebhookSecretEnv, "webhook_secret_env")
	if err != nil || len(webhookSecret) < 16 {
		return nil, errors.New("github webhook_secret_env must name a secret of at least 16 bytes")
	}
	token, err := secret(cfg.TokenEnv, "token_env")
	if err != nil || strings.ContainsAny(token, " \t") {
		return nil, errors.New("github token_env must name a bearer credential without whitespace")
	}
	if len(cfg.Repositories) == 0 || len(cfg.Repositories) > 64 {
		return nil, errors.New("configure between 1 and 64 GitHub repository routes")
	}
	out := &githubSettings{secret: webhookSecret, token: token, apiBase: githubDefaultAPI, routes: make(map[string]githubRoute, len(cfg.Repositories))}
	for fullName, entry := range cfg.Repositories {
		if !validGitHubFullName(fullName) {
			return nil, errors.New("invalid GitHub repository full name")
		}
		routeKey := strings.ToLower(fullName)
		if _, dup := out.routes[routeKey]; dup {
			return nil, errors.New("duplicate GitHub repository route")
		}
		if !contract.ValidAlias(entry.Repo) {
			return nil, errors.New("github route repo must be an ATO repository alias")
		}
		if len(entry.Senders) == 0 || len(entry.Senders) > 128 {
			return nil, errors.New("github route needs between 1 and 128 senders")
		}
		r := githubRoute{repo: entry.Repo, senders: make(map[string]bool, len(entry.Senders))}
		for _, login := range entry.Senders {
			if !githubLoginRE.MatchString(login) {
				return nil, errors.New("invalid GitHub sender login")
			}
			r.senders[strings.ToLower(login)] = true
		}
		if t := entry.Triggers.IssueLabel; t != nil {
			if len(t.Labels) == 0 || len(t.Labels) > 64 {
				return nil, errors.New("github issue_label trigger needs between 1 and 64 labels")
			}
			r.issueLabels = make(map[string]bool, len(t.Labels))
			for _, label := range t.Labels {
				if !validGitHubLabel(label) || r.issueLabels[label] {
					return nil, errors.New("invalid or duplicate GitHub label")
				}
				r.issueLabels[label] = true
			}
			if r.issueSpec, err = compileGitHubSpec(t.Spec, entry.Repo); err != nil {
				return nil, fmt.Errorf("github issue_label spec: %w", err)
			}
		}
		if t := entry.Triggers.CommentCommand; t != nil {
			if !githubCommandRE.MatchString(t.Command) {
				return nil, errors.New("github comment_command must be a slash command like /ato run")
			}
			r.commentCommand = t.Command
			if r.commentSpec, err = compileGitHubSpec(t.Spec, entry.Repo); err != nil {
				return nil, fmt.Errorf("github comment_command spec: %w", err)
			}
		}
		if t := entry.Triggers.PullRequest; t != nil {
			if len(t.Actions) == 0 || len(t.Actions) > 8 {
				return nil, errors.New("github pull_request trigger needs between 1 and 8 actions")
			}
			r.pullActions = make(map[string]bool, len(t.Actions))
			for _, action := range t.Actions {
				if !githubPRActions[action] || r.pullActions[action] {
					return nil, errors.New("unsupported or duplicate GitHub pull_request action")
				}
				r.pullActions[action] = true
			}
			if r.pullSpec, err = compileGitHubSpec(t.Spec, entry.Repo); err != nil {
				return nil, fmt.Errorf("github pull_request spec: %w", err)
			}
		}
		if r.issueLabels == nil && r.commentCommand == "" && r.pullActions == nil {
			return nil, errors.New("github route needs at least one trigger")
		}
		if wb := entry.Writeback; wb != nil {
			if !wb.Comments && len(wb.Labels) == 0 {
				return nil, errors.New("github writeback needs comments or labels")
			}
			clean := &githubWriteback{Comments: wb.Comments, Labels: map[string]string{}}
			for state, label := range wb.Labels {
				switch state {
				case "running", "passed", "failed":
				default:
					return nil, errors.New("github writeback labels support running, passed and failed")
				}
				if !validGitHubLabel(label) {
					return nil, errors.New("invalid GitHub writeback label")
				}
				clean.Labels[state] = label
			}
			r.writeback = clean
		}
		out.routes[routeKey] = r
	}
	return out, nil
}

func validGitHubLabel(label string) bool {
	return githubLabelChars.MatchString(label)
}

func compileGitHubSpec(raw json.RawMessage, alias string) (json.RawMessage, error) {
	if len(raw) == 0 || len(raw) > maxSpecBytes {
		return nil, errors.New("spec template is missing or oversized")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, errors.New("spec template must be a JSON object")
	}
	for field := range fields {
		switch field {
		case "schema_version", "repo", "base_ref", "worker_contract", "reviewer", "worktree", "guardrails", "materials":
		default:
			return nil, errors.New("spec template fields must belong to a standalone task")
		}
	}
	var version int
	var repo, base, objective, scope, authorization string
	var worker map[string]json.RawMessage
	var acceptance []json.RawMessage
	if json.Unmarshal(fields["schema_version"], &version) != nil || version != 1 ||
		json.Unmarshal(fields["repo"], &repo) != nil || repo != alias ||
		json.Unmarshal(fields["base_ref"], &base) != nil || !nonblank(base) || len(base) > 255 ||
		json.Unmarshal(fields["worker_contract"], &worker) != nil || worker == nil ||
		json.Unmarshal(worker["objective"], &objective) != nil || !nonblank(objective) ||
		json.Unmarshal(worker["scope"], &scope) != nil || !nonblank(scope) ||
		json.Unmarshal(worker["authorization"], &authorization) != nil || !nonblank(authorization) ||
		json.Unmarshal(worker["acceptance"], &acceptance) != nil || len(acceptance) == 0 || len(acceptance) > 64 {
		return nil, errors.New("spec template needs version 1, matching repo, base_ref and a worker contract")
	}
	if err := validateGitHubPlaceholders(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func validateGitHubPlaceholders(raw []byte) error {
	var tree any
	if json.Unmarshal(raw, &tree) != nil {
		return errors.New("invalid spec template JSON")
	}
	var bad string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			for _, tok := range githubPlaceholder.FindAllString(t, -1) {
				if !githubPlaceholders[tok[1:len(tok)-1]] {
					bad = tok
					return
				}
			}
		case map[string]any:
			for _, val := range t {
				if bad != "" {
					return
				}
				walk(val)
			}
		case []any:
			for _, val := range t {
				if bad != "" {
					return
				}
				walk(val)
			}
		}
	}
	walk(tree)
	if bad != "" {
		return fmt.Errorf("unknown template placeholder %s", bad)
	}
	return nil
}

func renderGitHubSpec(template json.RawMessage, values map[string]string) ([]byte, error) {
	var tree any
	if json.Unmarshal(template, &tree) != nil {
		return nil, errors.New("invalid spec template")
	}
	var substitute func(any) (any, error)
	substitute = func(v any) (any, error) {
		switch t := v.(type) {
		case string:
			var firstErr error
			out := githubPlaceholder.ReplaceAllStringFunc(t, func(token string) string {
				if firstErr != nil {
					return token
				}
				value, ok := values[token[1:len(token)-1]]
				if !ok {
					firstErr = fmt.Errorf("template placeholder %s is unavailable for this event", token)
					return token
				}
				return value
			})
			if firstErr != nil {
				return nil, firstErr
			}
			return out, nil
		case map[string]any:
			out := make(map[string]any, len(t))
			for key, val := range t {
				rendered, err := substitute(val)
				if err != nil {
					return nil, err
				}
				out[key] = rendered
			}
			return out, nil
		case []any:
			out := make([]any, len(t))
			for i, val := range t {
				rendered, err := substitute(val)
				if err != nil {
					return nil, err
				}
				out[i] = rendered
			}
			return out, nil
		default:
			return v, nil
		}
	}
	rendered, err := substitute(tree)
	if err != nil {
		return nil, err
	}
	return contract.Encode(rendered)
}

func githubText(s string, max int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) > max {
		return string(runes[:max])
	}
	return s
}

type githubRepositoryPayload struct {
	FullName string `json:"full_name"`
	Owner    struct {
		Login string `json:"login"`
	} `json:"owner"`
	Name string `json:"name"`
}

type githubUserPayload struct {
	Login string `json:"login"`
}

type githubLabelPayload struct {
	Name string `json:"name"`
}

type githubIssuePayload struct {
	Number      int                  `json:"number"`
	Title       string               `json:"title"`
	Body        string               `json:"body"`
	HTMLURL     string               `json:"html_url"`
	Labels      []githubLabelPayload `json:"labels"`
	PullRequest *json.RawMessage     `json:"pull_request"`
}

type githubCommentPayload struct {
	ID      int64              `json:"id"`
	Body    string             `json:"body"`
	HTMLURL string             `json:"html_url"`
	User    *githubUserPayload `json:"user"`
}

type githubPullPayload struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	Head    struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type githubPlan struct {
	fullName      string
	repoAlias     string
	trigger       string
	subjectKind   string
	subjectNumber int
	sender        string
	spec          []byte
}

func githubIssueValues(issue githubIssuePayload) map[string]string {
	labels := make([]string, 0, len(issue.Labels))
	for _, label := range issue.Labels {
		labels = append(labels, label.Name)
	}
	return map[string]string{
		"issue.number": strconv.Itoa(issue.Number),
		"issue.title":  githubText(issue.Title, maxGitHubTitleText),
		"issue.body":   githubText(issue.Body, maxGitHubBodyText),
		"issue.url":    githubText(issue.HTMLURL, 512),
		"issue.labels": githubText(strings.Join(labels, ","), maxGitHubTitleText),
	}
}

func githubPullValues(pr githubPullPayload) map[string]string {
	return map[string]string{
		"pr.number":   strconv.Itoa(pr.Number),
		"pr.title":    githubText(pr.Title, maxGitHubTitleText),
		"pr.body":     githubText(pr.Body, maxGitHubBodyText),
		"pr.url":      githubText(pr.HTMLURL, 512),
		"pr.head_sha": githubText(pr.Head.SHA, 64),
		"pr.head_ref": githubText(pr.Head.Ref, 255),
		"pr.base_ref": githubText(pr.Base.Ref, 255),
	}
}

func (g *githubSettings) plan(event string, raw []byte, now time.Time) (*githubPlan, bool, error) {
	switch event {
	case "issues":
		var payload struct {
			Action     string                   `json:"action"`
			Issue      *githubIssuePayload      `json:"issue"`
			Label      *githubLabelPayload      `json:"label"`
			Repository *githubRepositoryPayload `json:"repository"`
			Sender     *githubUserPayload       `json:"sender"`
		}
		if !DecodeObject(raw, &payload) || payload.Action != "labeled" || payload.Issue == nil || payload.Label == nil ||
			payload.Repository == nil || payload.Sender == nil {
			return nil, false, nil
		}
		route, ok := g.routes[strings.ToLower(payload.Repository.FullName)]
		if !ok || route.issueLabels == nil || !route.issueLabels[payload.Label.Name] ||
			!route.senders[strings.ToLower(payload.Sender.Login)] {
			return nil, false, nil
		}
		values := githubIssueValues(*payload.Issue)
		values["sender"] = payload.Sender.Login
		spec, err := renderGitHubSpec(route.issueSpec, values)
		if err != nil {
			return nil, false, err
		}
		return &githubPlan{fullName: payload.Repository.FullName, repoAlias: route.repo, trigger: "issue_label",
			subjectKind: "issue", subjectNumber: payload.Issue.Number, sender: payload.Sender.Login, spec: spec}, true, nil
	case "issue_comment":
		var payload struct {
			Action     string                   `json:"action"`
			Issue      *githubIssuePayload      `json:"issue"`
			Comment    *githubCommentPayload    `json:"comment"`
			Repository *githubRepositoryPayload `json:"repository"`
			Sender     *githubUserPayload       `json:"sender"`
		}
		if !DecodeObject(raw, &payload) || payload.Action != "created" || payload.Issue == nil || payload.Comment == nil ||
			payload.Repository == nil || payload.Sender == nil || payload.Comment.User == nil ||
			payload.Sender.Login != payload.Comment.User.Login {
			return nil, false, nil
		}
		route, ok := g.routes[strings.ToLower(payload.Repository.FullName)]
		if !ok || route.commentCommand == "" || !route.senders[strings.ToLower(payload.Sender.Login)] {
			return nil, false, nil
		}
		body := strings.ReplaceAll(strings.ReplaceAll(payload.Comment.Body, "\r\n", "\n"), "\r", "\n")
		body = strings.TrimLeft(body, " \t\n")
		line, _, _ := strings.Cut(body, "\n")
		line = strings.TrimRight(line, " \t")
		if !strings.HasPrefix(line, route.commentCommand) {
			return nil, false, nil
		}
		args := line[len(route.commentCommand):]
		if args != "" && args[0] != ' ' && args[0] != '\t' {
			return nil, false, nil
		}
		values := githubIssueValues(*payload.Issue)
		values["sender"] = payload.Sender.Login
		values["command_args"] = githubText(args, maxGitHubArgsText)
		values["comment_url"] = githubText(payload.Comment.HTMLURL, 512)
		kind := "issue"
		if payload.Issue.PullRequest != nil {
			kind = "pr"
			values["pr.number"] = strconv.Itoa(payload.Issue.Number)
			values["pr.title"] = githubText(payload.Issue.Title, maxGitHubTitleText)
			values["pr.body"] = githubText(payload.Issue.Body, maxGitHubBodyText)
			values["pr.url"] = githubText(payload.Issue.HTMLURL, 512)
		}
		spec, err := renderGitHubSpec(route.commentSpec, values)
		if err != nil {
			return nil, false, err
		}
		return &githubPlan{fullName: payload.Repository.FullName, repoAlias: route.repo, trigger: "comment_command",
			subjectKind: kind, subjectNumber: payload.Issue.Number, sender: payload.Sender.Login, spec: spec}, true, nil
	case "pull_request":
		var payload struct {
			Action      string                   `json:"action"`
			PullRequest *githubPullPayload       `json:"pull_request"`
			Repository  *githubRepositoryPayload `json:"repository"`
			Sender      *githubUserPayload       `json:"sender"`
		}
		if !DecodeObject(raw, &payload) || payload.PullRequest == nil || payload.Repository == nil || payload.Sender == nil {
			return nil, false, nil
		}
		route, ok := g.routes[strings.ToLower(payload.Repository.FullName)]
		if !ok || route.pullActions == nil || !route.pullActions[payload.Action] ||
			!route.senders[strings.ToLower(payload.Sender.Login)] {
			return nil, false, nil
		}
		values := githubPullValues(*payload.PullRequest)
		values["sender"] = payload.Sender.Login
		issue := githubIssuePayload{Number: payload.PullRequest.Number, Title: payload.PullRequest.Title,
			Body: payload.PullRequest.Body, HTMLURL: payload.PullRequest.HTMLURL}
		for key, value := range githubIssueValues(issue) {
			if _, exists := values[key]; !exists {
				values[key] = value
			}
		}
		spec, err := renderGitHubSpec(route.pullSpec, values)
		if err != nil {
			return nil, false, err
		}
		return &githubPlan{fullName: payload.Repository.FullName, repoAlias: route.repo, trigger: "pull_request",
			subjectKind: "pr", subjectNumber: payload.PullRequest.Number, sender: payload.Sender.Login, spec: spec}, true, nil
	}
	return nil, false, nil
}

// githubReceiver authenticates GitHub webhook deliveries, admits durable jobs
// into the shared webhook store and hosts the GitHub association surface.
type githubReceiver struct {
	cfg           *githubSettings
	store         *store
	ato           submitter
	writer        *githubWriter
	now           func() time.Time
	slots         chan struct{}
	sourceLimiter *ingressRateLimiter
	senderLimiter *ingressRateLimiter
	secret        []byte
	token         string
	webBase       string
}

func openGitHubReceiver(db *store, cfg *githubSettings, ato submitter, token, webBase string, now func() time.Time) (*githubReceiver, error) {
	if _, err := db.db.Exec(`CREATE TABLE IF NOT EXISTS github_tasks (
		key TEXT PRIMARY KEY,
		delivery_id TEXT NOT NULL,
		full_name TEXT NOT NULL,
		repo_alias TEXT NOT NULL,
		subject_kind TEXT NOT NULL,
		subject_number INTEGER NOT NULL,
		trigger TEXT NOT NULL,
		writeback INTEGER NOT NULL DEFAULT 0,
		comment_id TEXT NOT NULL DEFAULT '',
		comment_receipt TEXT,
		last_state TEXT NOT NULL DEFAULT '',
		applied_labels TEXT NOT NULL DEFAULT '[]',
		attempts INTEGER NOT NULL DEFAULT 0,
		done INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		next_check_at INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS github_tasks_due ON github_tasks(done, next_check_at);`); err != nil {
		return nil, errors.New("cannot initialize GitHub webhook state")
	}
	// NULL marks legacy associations, including redeliveries after an upgrade.
	var hasReceipt bool
	if err := db.db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('github_tasks') WHERE name='comment_receipt')").Scan(&hasReceipt); err != nil {
		return nil, errors.New("cannot read GitHub webhook schema")
	}
	if !hasReceipt {
		if _, err := db.db.Exec("ALTER TABLE github_tasks ADD COLUMN comment_receipt TEXT"); err != nil {
			return nil, errors.New("cannot initialize GitHub comment receipts")
		}
	}
	if now == nil {
		now = time.Now
	}
	return &githubReceiver{
		cfg: cfg, store: db, ato: ato, writer: newGitHubWriter(cfg.token, cfg.apiBase),
		now: now, slots: make(chan struct{}, 32),
		sourceLimiter: newIngressRateLimiter(defaultWebhookSourceBurst, defaultWebhookSourceRate, defaultWebhookLimitBuckets, now),
		senderLimiter: newIngressRateLimiter(defaultWebhookSenderBurst, defaultWebhookSenderRate, defaultWebhookLimitBuckets, now),
		secret:        []byte(cfg.secret), token: token, webBase: webBase,
	}, nil
}

func singleHeader(h http.Header, name string) string {
	values := h.Values(name)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func (g *githubReceiver) validSignature(h http.Header, raw []byte) bool {
	signature := singleHeader(h, githubSignatureHeader)
	encoded, ok := strings.CutPrefix(signature, "sha256=")
	if !ok || len(encoded) != sha256.Size*2 {
		return false
	}
	got, err := hex.DecodeString(encoded)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, g.secret)
	mac.Write(raw)
	return subtle.ConstantTimeCompare(got, mac.Sum(nil)) == 1
}

func (g *githubReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if len(r.Header.Values("Origin")) > 0 {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if wait, ok := g.sourceLimiter.allow(webhookSourceKey(r, g.cfg.trustedProxies, g.cfg.trustUnixSocket)); !ok {
		writeRateLimitExceeded(w, wait)
		return
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		http.Error(w, "receiver busy", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == githubAssociations {
		g.manageAssociations(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctrl := http.NewResponseController(w)
	_ = ctrl.SetReadDeadline(time.Now().Add(5 * time.Second))
	_ = ctrl.SetWriteDeadline(time.Now().Add(6 * time.Second))
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	body := http.MaxBytesReader(w, r.Body, maxGitHubEventBytes)
	defer body.Close()
	raw, err := io.ReadAll(body)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		http.Error(w, "event too large", http.StatusRequestEntityTooLarge)
		return
	case err != nil:
		http.Error(w, "cannot read event", http.StatusBadRequest)
		return
	}
	deliveryID := singleHeader(r.Header, githubDeliveryHeader)
	if !githubDeliveryRE.MatchString(deliveryID) {
		http.Error(w, "missing delivery id", http.StatusBadRequest)
		return
	}
	if !g.validSignature(r.Header, raw) {
		http.Error(w, "request could not be verified", http.StatusUnauthorized)
		return
	}
	event := strings.ToLower(singleHeader(r.Header, githubEventHeader))
	if event == "" {
		http.Error(w, "missing event", http.StatusBadRequest)
		return
	}
	if event == "ping" {
		writeJSON(w, struct{}{})
		return
	}
	if !githubAllowedEvent[event] {
		writeJSON(w, struct{}{})
		return
	}
	now := g.now().UTC().Truncate(time.Millisecond)
	plan, ok, err := g.cfg.plan(event, raw, now)
	if err != nil {
		http.Error(w, "invalid event", http.StatusBadRequest)
		return
	}
	if !ok {
		writeJSON(w, struct{}{})
		return
	}
	senderKey := "github:" + plan.fullName + ":" + strings.ToLower(plan.sender)
	if wait, ok := g.senderLimiter.allow(senderKey); !ok {
		writeRateLimitExceeded(w, wait)
		return
	}
	if err := g.admit(ctx, plan, deliveryID, now); err != nil {
		http.Error(w, "admission unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, struct{}{})
}

func (g *githubReceiver) admit(ctx context.Context, plan *githubPlan, deliveryID string, now time.Time) error {
	identity, err := contract.InboundKey(webhookKeyPrefix, "ato-webhook-v1", "github", plan.fullName, deliveryID)
	if err != nil {
		return err
	}
	request, err := contract.Encode(map[string]any{"repo": plan.repoAlias, "spec": json.RawMessage(plan.spec)})
	if err != nil {
		return err
	}
	digest := sha256.Sum256(request)
	owner, name, _ := strings.Cut(plan.fullName, "/")
	m := message{provider: "github", tenant: owner, app: name, id: deliveryID, chat: plan.fullName, sender: plan.sender}
	a := admission{key: string(identity), fingerprint: hex.EncodeToString(digest[:]), message: m, repo: plan.repoAlias, request: request}
	route := g.cfg.routes[strings.ToLower(plan.fullName)]
	writeback := 0
	if route.writeback != nil {
		writeback = 1
	}
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := bindStandaloneStatus(ctx, tx, &a.message, a.repo, a.project, a.node); err != nil {
		return err
	}
	if err := insertAdmission(ctx, tx, a, now); err != nil {
		return err
	}
	if err := freezeFeishuAssociation(ctx, tx, a); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO github_tasks (key, delivery_id, full_name, repo_alias, subject_kind, subject_number,
		trigger, writeback, comment_receipt, next_check_at, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,'{}',?,?,?) ON CONFLICT(key) DO NOTHING`,
		a.key, deliveryID, plan.fullName, plan.repoAlias, plan.subjectKind, plan.subjectNumber, plan.trigger,
		writeback, now.UnixMilli(), now.UnixMilli(), now.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

type githubAssociationView struct {
	Key            string `json:"key"`
	DeliveryID     string `json:"delivery_id"`
	FullName       string `json:"full_name"`
	RepoAlias      string `json:"repo"`
	SubjectKind    string `json:"subject_kind"`
	SubjectNumber  int    `json:"subject_number"`
	Trigger        string `json:"trigger"`
	TaskID         string `json:"task_id"`
	LastState      string `json:"last_state,omitempty"`
	LastError      string `json:"last_error,omitempty"`
	CommentPending bool   `json:"comment_receipt_pending,omitempty"`
	Done           bool   `json:"done"`
}

func (g *githubReceiver) manageAssociations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	bearer, ok := strings.CutPrefix(singleHeader(r.Header, "Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(bearer), []byte(g.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	query := `SELECT a.key, a.delivery_id, a.full_name, a.repo_alias,
		a.subject_kind, a.subject_number, a.trigger, COALESCE(j.task_id,''), a.last_state, a.last_error, a.done, a.writeback
		FROM github_tasks a LEFT JOIN jobs j ON j.key=a.key`
	var args []any
	if r.URL.Query().Has("pr") {
		params := r.URL.Query()
		number, err := strconv.Atoi(params.Get("pr"))
		if err != nil || number <= 0 || params.Get("repo") == "" || params.Get("full_name") == "" {
			http.Error(w, "invalid pull request", http.StatusBadRequest)
			return
		}
		query += ` WHERE a.repo_alias=? AND a.full_name=? COLLATE NOCASE AND a.subject_kind='pr' AND a.subject_number=? AND j.task_id<>''`
		query += " GROUP BY j.task_id"
		args = []any{params.Get("repo"), params.Get("full_name"), number}
	}
	tail := " ORDER BY a.created_at DESC, a.key LIMIT 200"
	if len(args) > 0 {
		tail = " ORDER BY MAX(a.created_at) DESC,j.task_id LIMIT 201"
	}
	rows, err := g.store.db.QueryContext(r.Context(), query+tail, args...)
	if err != nil {
		http.Error(w, "state unavailable", http.StatusServiceUnavailable)
		return
	}
	defer rows.Close()
	out := []githubAssociationView{}
	truncated := false
	for rows.Next() {
		if len(out) == 200 {
			truncated = true
			break
		}
		var item githubAssociationView
		var done, writeback int
		if err := rows.Scan(&item.Key, &item.DeliveryID, &item.FullName, &item.RepoAlias, &item.SubjectKind,
			&item.SubjectNumber, &item.Trigger, &item.TaskID, &item.LastState, &item.LastError, &done, &writeback); err != nil {
			http.Error(w, "state unavailable", http.StatusServiceUnavailable)
			return
		}
		if len(args) > 0 {
			// The filtered reader only needs a binding, not writeback diagnostics.
			item = githubAssociationView{RepoAlias: item.RepoAlias, FullName: item.FullName, SubjectKind: item.SubjectKind, SubjectNumber: item.SubjectNumber, TaskID: item.TaskID}
		} else {
			item.Done = done != 0
			item.CommentPending = writeback == githubAwaitingReceipt
		}
		out = append(out, item)
	}
	if rows.Err() != nil {
		http.Error(w, "state unavailable", http.StatusServiceUnavailable)
		return
	}
	reply := map[string]any{"associations": out}
	if truncated && len(args) > 0 {
		reply["truncated"] = true
	}
	writeJSON(w, reply)
}

type githubWriteError struct {
	Status    int
	Message   string
	Permanent bool
}

func (e *githubWriteError) Error() string {
	return "github writeback failed: " + e.Message
}

type githubWriter struct {
	token   string
	apiBase string
	client  *http.Client
}

func newGitHubWriter(token, apiBase string) *githubWriter {
	if apiBase == "" {
		apiBase = githubDefaultAPI
	}
	return &githubWriter{token: token, apiBase: strings.TrimRight(apiBase, "/"), client: directClient(15*time.Second, 12*time.Second)}
}

func (c *githubWriter) do(ctx context.Context, method, path string, body, out any) error {
	_, err := c.request(ctx, method, path, body, out)
	return err
}

func (c *githubWriter) request(ctx context.Context, method, path string, body, out any) (http.Header, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, &githubWriteError{Message: "invalid request"}
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase+path, reader)
	if err != nil {
		return nil, &githubWriteError{Message: "invalid destination", Permanent: true}
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ato-webhook")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, &githubWriteError{Message: "transport error"}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return nil, &githubWriteError{Message: "unreadable response"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		permanent := resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 408 && resp.StatusCode != 429
		return nil, &githubWriteError{Status: resp.StatusCode, Message: "status " + strconv.Itoa(resp.StatusCode), Permanent: permanent}
	}
	if method == http.MethodGet && (resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "") ||
		out != nil && json.Unmarshal(raw, out) != nil {
		return nil, &githubWriteError{Message: "invalid response"}
	}
	return resp.Header, nil
}

func githubIssuePath(fullName string, number int) string {
	owner, name, _ := strings.Cut(fullName, "/")
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/issues/" + strconv.Itoa(number)
}

func (c *githubWriter) createComment(ctx context.Context, fullName string, number int, body string) (string, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, githubIssuePath(fullName, number)+"/comments", map[string]any{"body": body}, &out); err != nil {
		return "", err
	}
	if out.ID <= 0 {
		return "", &githubWriteError{Message: "invalid comment receipt"}
	}
	return strconv.FormatInt(out.ID, 10), nil
}

func (c *githubWriter) editComment(ctx context.Context, fullName, commentID, body string) error {
	if !githubNumberRE.MatchString(commentID) {
		return &githubWriteError{Message: "invalid stored comment id", Permanent: true}
	}
	owner, name, _ := strings.Cut(fullName, "/")
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/issues/comments/" + commentID
	return c.do(ctx, http.MethodPatch, path, map[string]any{"body": body}, nil)
}

func (c *githubWriter) addLabel(ctx context.Context, fullName string, number int, label string) error {
	return c.do(ctx, http.MethodPost, githubIssuePath(fullName, number)+"/labels", map[string]any{"labels": []string{label}}, nil)
}

func (c *githubWriter) removeLabel(ctx context.Context, fullName string, number int, label string) error {
	err := c.do(ctx, http.MethodDelete, githubIssuePath(fullName, number)+"/labels/"+url.PathEscape(label), nil, nil)
	var failure *githubWriteError
	if errors.As(err, &failure) && failure.Status == http.StatusNotFound {
		return nil
	}
	return err
}

type githubTaskRow struct {
	key         string
	fullName    string
	repoAlias   string
	subjectKind string
	number      int
	commentID   string
	fingerprint string
	receipt     githubCommentReceipt
	receiptRaw  string
	lastState   string
	labels      []string
	attempts    int
}

type githubWorker struct {
	recv *githubReceiver
	now  func() time.Time
}

func (w *githubWorker) run(ctx context.Context) error {
	for ctx.Err() == nil {
		if err := w.poll(ctx); err != nil && ctx.Err() == nil {
			return err
		}
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	return nil
}

func (w *githubWorker) poll(ctx context.Context) error {
	now := w.now().UTC()
	rows, err := w.recv.store.db.QueryContext(ctx, `SELECT key, full_name, repo_alias, subject_kind, subject_number,
		comment_id, last_state, applied_labels, attempts, COALESCE(comment_receipt,''), writeback FROM github_tasks
		WHERE done=0 AND (writeback=1 OR (writeback=? AND attempts<?)) AND next_check_at<=?
		ORDER BY next_check_at LIMIT 8`, githubAwaitingReceipt, githubAttemptLimit, now.UnixMilli())
	if err != nil {
		return errors.New("cannot read GitHub writeback state")
	}
	var tasks []githubTaskRow
	for rows.Next() {
		var row githubTaskRow
		var labels string
		var writeback int
		if err := rows.Scan(&row.key, &row.fullName, &row.repoAlias, &row.subjectKind, &row.number,
			&row.commentID, &row.lastState, &labels, &row.attempts, &row.receiptRaw, &writeback); err != nil {
			rows.Close()
			return errors.New("cannot read GitHub writeback state")
		}
		if row.receiptRaw != "" && json.Unmarshal([]byte(row.receiptRaw), &row.receipt) != nil ||
			(row.receipt.Pending != "") != (writeback == githubAwaitingReceipt) {
			rows.Close()
			return errors.New("cannot read GitHub comment receipt")
		}
		_ = json.Unmarshal([]byte(labels), &row.labels)
		tasks = append(tasks, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return errors.New("cannot read GitHub writeback state")
	}
	rows.Close()
	for _, row := range tasks {
		if err := w.process(ctx, row, now); err != nil {
			return err
		}
	}
	return nil
}

func githubStateForStatus(status string) string {
	switch status {
	case "":
		return ""
	case "completed", "passed":
		return "passed"
	case "failed", "stopped", "cancelled", "canceled", "invalidated", "rejected":
		return "failed"
	default:
		// queued, running, blocked, waiting_input, awaiting_acceptance, stopping,
		// unknown and other recoverable or in-flight states keep the running label.
		return "running"
	}
}

func (w *githubWorker) process(ctx context.Context, row githubTaskRow, now time.Time) error {
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var taskID, jobState, outcomeText string
	err := w.recv.store.db.QueryRowContext(ctx, `SELECT task_id, state, outcome, fingerprint FROM jobs WHERE key=?`, row.key).Scan(&taskID, &jobState, &outcomeText, &row.fingerprint)
	if row.receipt.Pending != "" && (errors.Is(err, sql.ErrNoRows) || err == nil && taskID == "") {
		return w.retry(ctx, row, now)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return w.finish(ctx, row.key, "missing job", now)
	}
	if err != nil {
		return errors.New("cannot read GitHub job state")
	}
	if taskID == "" {
		switch jobState {
		case rejected, conflict, uncertain:
			return w.finish(ctx, row.key, "task was not admitted: "+outcomeText, now)
		default:
			return w.reschedule(ctx, row.key, row.attempts, now)
		}
	}
	status, err := w.recv.taskStatus(callCtx, taskID)
	if err != nil {
		return w.retry(ctx, row, now)
	}
	state := githubStateForStatus(status)
	if state == "" {
		return w.reschedule(ctx, row.key, row.attempts, now)
	}
	terminal := state == "passed" || state == "failed"
	if state == row.lastState && row.receipt.Pending == "" {
		if terminal {
			return w.finish(ctx, row.key, "", now)
		}
		return w.reschedule(ctx, row.key, row.attempts, now)
	}
	route, ok := w.recv.cfg.routes[strings.ToLower(row.fullName)]
	if row.receipt.Pending != "" && (!ok || route.writeback == nil || !route.writeback.Comments || route.repo != row.repoAlias) {
		return w.retry(ctx, row, now)
	}
	if !ok || route.writeback == nil {
		return w.finish(ctx, row.key, "route removed", now)
	}
	previousID := row.commentID
	labels, err := w.applyWriteback(callCtx, &row, route.writeback, taskID, state, now)
	if err != nil {
		if row.receipt.Pending != "" {
			return w.retry(ctx, row, now)
		}
		if row.receiptRaw == "" && row.commentID != "" && row.commentID != previousID {
			if _, err := w.recv.store.db.ExecContext(ctx, `UPDATE github_tasks SET comment_id=?, updated_at=? WHERE key=?`, row.commentID, now.UnixMilli(), row.key); err != nil {
				return errors.New("cannot record GitHub comment id")
			}
		}
		var failure *githubWriteError
		if errors.As(err, &failure) && failure.Permanent {
			return w.finish(ctx, row.key, failure.Error(), now)
		}
		return w.retry(ctx, row, now)
	}
	labelsJSON, _ := json.Marshal(labels)
	next := now.Add(15 * time.Second).UnixMilli()
	done := 0
	if terminal {
		done = 1
		next = 0
	}
	if _, err := w.recv.store.db.ExecContext(ctx, `UPDATE github_tasks SET comment_id=?, last_state=?, applied_labels=?,
		attempts=0, last_error='', next_check_at=?, updated_at=?, done=? WHERE key=?`,
		row.commentID, state, string(labelsJSON), next, now.UnixMilli(), done, row.key); err != nil {
		return errors.New("cannot record GitHub writeback state")
	}
	return nil
}

func githubStatusComment(taskID, state, webBase string) string {
	text := "<!-- ato-association:" + taskID + " -->\nATO task `" + taskID + "` is **" + state + "**."
	if webBase != "" {
		text += "\n\n" + strings.TrimRight(webBase, "/") + "/tasks/" + url.PathEscape(taskID)
	}
	return text
}

func (w *githubWorker) applyWriteback(ctx context.Context, row *githubTaskRow, wb *githubWriteback, taskID, state string, now time.Time) ([]string, error) {
	if wb.Comments {
		if err := w.applyComment(ctx, row, taskID, state, now); err != nil {
			return nil, err
		}
	}
	if len(wb.Labels) == 0 {
		return nil, nil
	}
	target := wb.Labels[state]
	applied := []string{}
	for _, label := range row.labels {
		if label == target {
			continue
		}
		if err := w.recv.writer.removeLabel(ctx, row.fullName, row.number, label); err != nil {
			return nil, err
		}
	}
	if target != "" {
		if err := w.recv.writer.addLabel(ctx, row.fullName, row.number, target); err != nil {
			return nil, err
		}
		applied = append(applied, target)
	}
	return applied, nil
}

func (w *githubWorker) retry(ctx context.Context, row githubTaskRow, now time.Time) error {
	attempts := row.attempts + 1
	if row.receipt.Pending != "" {
		// Keep an unresolved receipt visible after the ordinary retry budget.
		delay := (15 * time.Second) << min(attempts, 5)
		if _, err := w.recv.store.db.ExecContext(ctx, `UPDATE github_tasks SET attempts=?, next_check_at=?, updated_at=?
			WHERE key=? AND writeback=? AND comment_receipt=?`, attempts, now.Add(delay).UnixMilli(), now.UnixMilli(), row.key, githubAwaitingReceipt, row.receiptRaw); err != nil {
			return errors.New("cannot schedule GitHub comment verification")
		}
		return nil
	}
	if attempts >= githubAttemptLimit {
		return w.finish(ctx, row.key, "github writeback retries exhausted", now)
	}
	delay := (15 * time.Second) << min(attempts, 5)
	if _, err := w.recv.store.db.ExecContext(ctx, `UPDATE github_tasks SET attempts=?, next_check_at=?, updated_at=? WHERE key=?`,
		attempts, now.Add(delay).UnixMilli(), now.UnixMilli(), row.key); err != nil {
		return errors.New("cannot record GitHub writeback retry")
	}
	return nil
}

func (w *githubWorker) reschedule(ctx context.Context, key string, attempts int, now time.Time) error {
	if _, err := w.recv.store.db.ExecContext(ctx, `UPDATE github_tasks SET attempts=?, next_check_at=?, updated_at=? WHERE key=?`,
		attempts, now.Add(15*time.Second).UnixMilli(), now.UnixMilli(), key); err != nil {
		return errors.New("cannot schedule GitHub writeback")
	}
	return nil
}

func (w *githubWorker) finish(ctx context.Context, key, lastError string, now time.Time) error {
	if _, err := w.recv.store.db.ExecContext(ctx, `UPDATE github_tasks SET done=1, next_check_at=0, last_error=?, updated_at=? WHERE key=?`,
		truncateGitHubError(lastError), now.UnixMilli(), key); err != nil {
		return errors.New("cannot finish GitHub writeback")
	}
	return nil
}

func truncateGitHubError(message string) string {
	runes := []rune(message)
	if len(runes) > 300 {
		return string(runes[:300])
	}
	return message
}

func (g *githubReceiver) taskStatus(ctx context.Context, taskID string) (string, error) {
	if !strings.HasPrefix(taskID, "task-") {
		return "", errors.New("invalid task id")
	}
	var out struct {
		Status string `json:"status"`
	}
	_, ok := g.ato.projectCall(ctx, http.MethodGet, "/tasks/"+url.PathEscape(taskID), "", nil, &out)
	if !ok {
		return "", errors.New("task status unavailable")
	}
	return out.Status, nil
}
