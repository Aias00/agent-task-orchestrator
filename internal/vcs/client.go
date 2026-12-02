// Package vcs reads delivery facts and creates narrowly scoped pull requests
// through the native Git platform APIs.
package vcs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type Remote struct {
	Provider      string              `json:"provider"`
	APIURL        string              `json:"api_url"`
	Repository    string              `json:"repository"`
	Alias         ports.RepoAlias     `json:"repo"`
	Readers       []ports.PrincipalID `json:"readers"`
	Writers       []ports.PrincipalID `json:"writers,omitempty"`
	AllowedBases  []string            `json:"allowed_bases,omitempty"`
	ReadTokenEnv  string              `json:"read_token_env,omitempty"`
	WriteTokenEnv string              `json:"write_token_env,omitempty"`
}

type Client struct {
	Remote     Remote
	HTTP       *http.Client
	readToken  string
	writeToken string
}

func NewClient(r Remote, readToken, writeToken string) (*Client, error) {
	u, err := url.Parse(r.APIURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) ||
		!slices.Contains([]string{"github", "gitlab", "gitea", "forgejo"}, r.Provider) ||
		!validRepository(r.Repository, r.Provider == "gitlab") || !contract.ValidAlias(string(r.Alias)) ||
		len(r.Writers) > 0 && (writeToken == "" || len(r.AllowedBases) == 0) {
		return nil, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	for _, ref := range r.AllowedBases {
		if !ValidBranch(ref) {
			return nil, contract.Error(ports.ErrInvalidServerConfig, nil)
		}
	}
	tr := &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 6 * time.Second}
	return &Client{Remote: r, readToken: readToken, writeToken: writeToken, HTTP: &http.Client{Transport: tr, Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validRepository(path string, nested bool) bool {
	parts := strings.Split(path, "/")
	if len(parts) < 2 || len(parts) > 2 && !nested {
		return false
	}
	for _, p := range parts {
		if !contract.ValidRequestKey(p) || strings.Contains(p, ":") {
			return false
		}
	}
	return true
}

// ValidBranch takes a short branch name and excludes Git revision patterns.
func ValidBranch(s string) bool {
	if len(s) == 0 || len(s) > 255 || s == "HEAD" || s == "@" || strings.Contains(s, "..") || strings.Contains(s, "@{") ||
		strings.HasPrefix(s, "-") || strings.HasPrefix(s, "refs/") || strings.HasSuffix(s, ".") {
		return false
	}
	for _, p := range strings.Split(s, "/") {
		if p == "" || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".lock") {
			return false
		}
		for _, c := range p {
			if c <= 32 || c == 127 || strings.ContainsRune("~^:?*[\\", c) {
				return false
			}
		}
	}
	return true
}

func (c *Client) Alias() ports.RepoAlias                  { return c.Remote.Alias }
func (c *Client) ValidBranch(name string) bool            { return ValidBranch(name) }
func (c *Client) Rejected(err error) bool                 { return Rejected(err) }
func (c *Client) CreateValidationRejected(err error) bool { return CreateValidationRejected(err) }
func (c *Client) WriteDenied(err error) bool              { return WriteDenied(err) }

func (c *Client) Binding() ports.SHA256 {
	r := c.Remote
	value, _ := contract.Digest([]string{"ato-vcs-remote-v1", r.Provider, strings.TrimRight(r.APIURL, "/"), r.Repository, string(r.Alias)})
	return value
}

func (c *Client) CanRead(actor ports.PrincipalID) bool {
	return slices.Contains(c.Remote.Readers, actor) || slices.Contains(c.Remote.Writers, actor)
}

func (c *Client) CanWrite(actor ports.PrincipalID, base string) bool {
	return c.writeToken != "" && slices.Contains(c.Remote.Writers, actor) && slices.Contains(c.Remote.AllowedBases, base)
}

type responseError struct {
	Code           int
	CreateRejected bool
}

func (e responseError) Error() string { return fmt.Sprintf("Git platform returned HTTP %d", e.Code) }
func Rejected(err error) bool {
	var status responseError
	return errors.As(err, &status) && slices.Contains([]int{400, 401, 403, 404, 422}, status.Code)
}

func CreateValidationRejected(err error) bool {
	var status responseError
	return errors.As(err, &status) && status.CreateRejected
}

func WriteDenied(err error) bool {
	var status responseError
	return errors.As(err, &status) && (status.CreateRejected || status.Code == 401 || status.Code == 403)
}

func (c *Client) request(ctx context.Context, method, path string, q url.Values, body any, dst any) error {
	var in io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		in = bytes.NewReader(raw)
	}
	u := strings.TrimRight(c.Remote.APIURL, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, in)
	if err != nil {
		return errors.New("invalid Git platform request")
	}
	token := c.readToken
	if method == http.MethodPost {
		token = c.writeToken
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "ato-vcs/1")
	req.Header.Set("Accept", "application/json")
	if c.Remote.Provider == "github" {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	if token != "" {
		switch c.Remote.Provider {
		case "gitlab":
			req.Header.Set("PRIVATE-TOKEN", token)
		case "gitea", "forgejo":
			req.Header.Set("Authorization", "token "+token)
		default:
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return errors.New("Git platform response unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rejection := responseError{Code: resp.StatusCode}
		if method == http.MethodPost && path == c.pullPath() && resp.StatusCode == http.StatusUnprocessableEntity {
			const maxError = 32 << 10
			raw, err := io.ReadAll(io.LimitReader(resp.Body, maxError+1))
			if err == nil && len(raw) <= maxError {
				rejection.CreateRejected = c.definiteCreateValidation(raw)
			}
		}
		return rejection
	}
	const maxBody = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody || json.Unmarshal(raw, dst) != nil {
		return errors.New("invalid Git platform response")
	}
	return nil
}

// Only recognize validations that definitively prevented creation. Duplicate
// and unrecognized errors retain the correlation lookup path.
func (c *Client) definiteCreateValidation(raw []byte) bool {
	if c.Remote.Provider != "github" {
		return false
	}
	var details struct {
		Message string `json:"message"`
		Errors  []struct {
			Resource string `json:"resource"`
			Code     string `json:"code"`
			Message  string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &details) != nil || details.Message != "Validation Failed" || len(details.Errors) != 1 {
		return false
	}
	e := details.Errors[0]
	return e.Resource == "PullRequest" && e.Code == "custom" && strings.HasPrefix(e.Message, "No commits between ")
}

func (c *Client) repoPath() string {
	if c.Remote.Provider == "gitlab" {
		return "/projects/" + url.PathEscape(c.Remote.Repository)
	}
	return "/repos/" + c.Remote.Repository
}
func (c *Client) pullPath() string {
	if c.Remote.Provider == "gitlab" {
		return c.repoPath() + "/merge_requests"
	}
	return c.repoPath() + "/pulls"
}

type pull struct {
	Number      int64        `json:"number"`
	IID         int64        `json:"iid"`
	URL         string       `json:"html_url"`
	WebURL      string       `json:"web_url"`
	State       string       `json:"state"`
	Body        string       `json:"body"`
	Description string       `json:"description"`
	Merged      bool         `json:"merged"`
	MergedAt    *time.Time   `json:"merged_at"`
	MergeSHA    ports.GitOID `json:"merge_commit_sha"`
	Head        struct {
		Ref  string       `json:"ref"`
		SHA  ports.GitOID `json:"sha"`
		Repo struct {
			Name string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo struct {
			Name string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
	Source   string       `json:"source_branch"`
	Target   string       `json:"target_branch"`
	SHA      ports.GitOID `json:"sha"`
	DiffRefs struct {
		Head ports.GitOID `json:"head_sha"`
	} `json:"diff_refs"`
	SourceProject int64 `json:"source_project_id"`
	TargetProject int64 `json:"target_project_id"`
}

func (c *Client) normalize(p pull) (ports.VCSFact, string, error) {
	r := c.Remote
	f := ports.VCSFact{Provider: r.Provider, Repository: r.Repository, Number: p.Number, URL: p.URL, State: p.State,
		Head: p.Head.Ref, Base: p.Base.Ref, Commit: p.Head.SHA, CIState: "unknown", ObservedAt: time.Now().UTC()}
	body := p.Body
	switch r.Provider {
	case "gitlab":
		if p.SourceProject <= 0 || p.SourceProject != p.TargetProject {
			return f, "", contract.Error(ports.ErrBindingChanged, nil)
		}
		f.Number, f.URL, f.Head, f.Base, f.Commit, body = p.IID, p.WebURL, p.Source, p.Target, p.SHA, p.Description
		if f.Commit == "" {
			f.Commit = p.DiffRefs.Head
		}
		if p.State == "opened" {
			f.State = "open"
		}
	default:
		if !strings.EqualFold(p.Head.Repo.Name, r.Repository) || !strings.EqualFold(p.Base.Repo.Name, r.Repository) {
			return f, "", contract.Error(ports.ErrBindingChanged, nil)
		}
	}
	if p.Merged || p.MergedAt != nil || p.State == "merged" {
		f.State, f.MergedAt = "merged", p.MergedAt
		f.MergeCommit = p.MergeSHA
		if f.MergeCommit != "" && !contract.ValidOID(f.MergeCommit) {
			return f, "", contract.Error(ports.ErrInvalidEvidence, nil)
		}
	}
	u, err := url.Parse(f.URL)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) ||
		f.Number <= 0 || !ValidBranch(f.Head) || !ValidBranch(f.Base) || !contract.ValidOID(f.Commit) ||
		!slices.Contains([]string{"open", "closed", "merged"}, f.State) {
		return f, "", contract.Error(ports.ErrInvalidEvidence, nil)
	}
	return f, body, nil
}

func matchSubject(f ports.VCSFact, s ports.VCSSubject) error {
	if f.Head != s.Head || f.Commit != s.Commit || f.Base != s.Base {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	return nil
}

func (c *Client) Inspect(ctx context.Context, s ports.VCSSubject, number int64) (ports.VCSFact, error) {
	if number <= 0 {
		return ports.VCSFact{}, contract.Error(ports.ErrUsage, nil)
	}
	var p pull
	if err := c.request(ctx, http.MethodGet, c.pullPath()+"/"+strconv.FormatInt(number, 10), nil, nil, &p); err != nil {
		return ports.VCSFact{}, err
	}
	f, _, err := c.normalize(p)
	if err == nil && f.Number != number {
		err = contract.Error(ports.ErrBindingChanged, nil)
	}
	if err == nil {
		err = matchSubject(f, s)
	}
	if err == nil {
		c.observeCI(ctx, &f)
	}
	return f, err
}

func (c *Client) VerifyHead(ctx context.Context, s ports.VCSSubject) error {
	var res struct {
		Commit struct {
			SHA ports.GitOID `json:"sha"`
			ID  ports.GitOID `json:"id"`
		} `json:"commit"`
	}
	path := "/branches/"
	if c.Remote.Provider == "gitlab" {
		path = "/repository/branches/"
	}
	if err := c.request(ctx, http.MethodGet, c.repoPath()+path+url.PathEscape(s.Head), nil, nil, &res); err != nil {
		return err
	}
	if res.Commit.SHA != s.Commit && res.Commit.ID != s.Commit {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	return nil
}

func (c *Client) Create(ctx context.Context, s ports.VCSSubject, title, body, marker string) (ports.VCSFact, error) {
	body = strings.TrimSpace(body) + "\n\n" + marker
	args := map[string]string{"title": title, "body": body, "head": s.Head, "base": s.Base}
	if c.Remote.Provider == "gitlab" {
		args = map[string]string{"title": title, "description": body, "source_branch": s.Head, "target_branch": s.Base}
	}
	var p pull
	if err := c.request(ctx, http.MethodPost, c.pullPath(), nil, args, &p); err != nil {
		return ports.VCSFact{}, err
	}
	f, observed, err := c.normalize(p)
	if err == nil && !containsMarker(observed, marker) {
		err = contract.Error(ports.ErrBindingChanged, nil)
	}
	if err == nil {
		err = matchSubject(f, s)
	}
	return f, err
}

func containsMarker(body, marker string) bool {
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

// Find reads all bounded candidates, including closed or merged requests.
// A missing correlation never authorizes a second POST after an ambiguous write.
func (c *Client) Find(ctx context.Context, s ports.VCSSubject, marker string) (*ports.VCSFact, error) {
	q := url.Values{"state": {"all"}, "limit": {"100"}, "page": {"1"}}
	switch c.Remote.Provider {
	case "github":
		owner, _, _ := strings.Cut(c.Remote.Repository, "/")
		q = url.Values{"state": {"all"}, "head": {owner + ":" + s.Head}, "base": {s.Base}, "per_page": {"100"}}
	case "gitlab":
		q = url.Values{"source_branch": {s.Head}, "target_branch": {s.Base}, "scope": {"all"}, "per_page": {"100"}}
	}
	var found *ports.VCSFact
	for page := 1; page <= 10; page++ {
		q.Set("page", strconv.Itoa(page))
		var pulls []pull
		if err := c.request(ctx, http.MethodGet, c.pullPath(), q, nil, &pulls); err != nil {
			return nil, err
		}
		for _, p := range pulls {
			if !containsMarker(p.Body, marker) && !containsMarker(p.Description, marker) {
				continue
			}
			f, _, err := c.normalize(p)
			if err != nil {
				return nil, err
			}
			if found != nil || matchSubject(f, s) != nil {
				return nil, contract.Error(ports.ErrBindingChanged, nil)
			}
			found = &f
		}
		// Forge servers may clamp the page size below the requested limit.
		if len(pulls) == 0 || len(pulls) < 100 && (c.Remote.Provider == "github" || c.Remote.Provider == "gitlab") {
			if found != nil {
				c.observeCI(ctx, found)
			}
			return found, nil
		}
	}
	return nil, errors.New("Git platform reconciliation page limit reached")
}
