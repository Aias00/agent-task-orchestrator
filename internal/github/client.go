package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAPIBase  = "https://api.github.com"
	maxResponseSize = 8 << 20
)

// APIError reports a non-2xx GitHub response or a GraphQL error.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("github api status %d: %s", e.Status, e.Message)
	}
	return "github api: " + e.Message
}

// IsScope reports a missing OAuth scope such as read:project.
func (e *APIError) IsScope() bool {
	m := strings.ToLower(e.Message)
	return e.Status == 401 || e.Status == 403 && (strings.Contains(m, "scope") || strings.Contains(m, "permission"))
}

// IsRateLimit reports a primary or secondary rate limit response.
func (e *APIError) IsRateLimit() bool {
	m := strings.ToLower(e.Message)
	return e.Status == 429 || e.Status == 403 && strings.Contains(m, "rate limit")
}

// ErrUsage reports an invalid input to the GitHub service.
var ErrUsage = errors.New("invalid github request")

// ErrForbidden reports a repository alias outside the caller's authorization.
var ErrForbidden = errors.New("github repository is not authorized")

// Client talks to the fixed https://api.github.com origin.
type Client struct {
	Token   string
	APIBase string
	HTTP    *http.Client
}

// NewClient builds a client with a bounded timeout and no redirects.
// The token is sent only over Authorization headers.
func NewClient(token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &Client{Token: token, APIBase: defaultAPIBase, HTTP: httpClient}
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) (http.Header, error) {
	base := strings.TrimRight(c.APIBase, "/")
	if base == "" {
		base = defaultAPIBase
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ato-github")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseSize {
		return nil, errors.New("github response exceeds size limit")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var failure struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &failure)
		message := strings.TrimSpace(failure.Message)
		if message == "" {
			message = truncateString(string(data), 200)
		}
		return nil, &APIError{Status: resp.StatusCode, Message: message}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("decode github response: %w", err)
		}
	}
	return resp.Header, nil
}

// Follow page numbers only. GitHub may use a numeric repository ID in Link,
// but every request must keep the configured origin, path and filters.
func restPages[T any](ctx context.Context, c *Client, path string, query url.Values) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		for page := 1; ; page++ {
			if page > 1 {
				query.Set("page", strconv.Itoa(page))
			}
			var rows []T
			headers, err := c.do(ctx, http.MethodGet, path+"?"+query.Encode(), nil, &rows)
			if err != nil {
				var apiErr *APIError
				if page == 1 && strings.HasSuffix(path, "/commits") && errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
					return // Empty repository.
				}
				yield(zero, err)
				return
			}
			for _, row := range rows {
				if !yield(row, nil) {
					return
				}
			}
			more, err := nextPage(headers.Values("Link"), page)
			if err != nil {
				yield(zero, err)
				return
			}
			if !more {
				return
			}
		}
	}
}

func nextPage(links []string, current int) (bool, error) {
	for _, link := range links {
		for part := range strings.SplitSeq(link, ",") {
			target, params, ok := strings.Cut(part, ";")
			if !ok || !strings.Contains(params, `rel="next"`) {
				continue
			}
			u, err := url.Parse(strings.Trim(strings.TrimSpace(target), "<>"))
			if err != nil || u.Query().Get("page") != strconv.Itoa(current+1) {
				return false, errors.New("invalid GitHub next page")
			}
			return true, nil
		}
	}
	return false, nil
}

func (c *Client) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := c.do(ctx, http.MethodPost, "/graphql", map[string]any{"query": query, "variables": vars}, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		return &APIError{Message: resp.Errors[0].Message}
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return errors.New("missing GitHub GraphQL data")
	}
	return json.Unmarshal(resp.Data, out)
}

func truncateString(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}
