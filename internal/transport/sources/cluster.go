package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// ClusterReader is scoped to a single request. The controller authenticates
// and authorizes each GET independently, including every continuation.
type ClusterReader struct {
	view      ports.SHA256
	Principal ports.PrincipalID
	MCP       bool
	Board     bool
	ID        ports.ClusterID
	Origin    string
	Token     string
	Client    *http.Client
	verify    sync.Once
	rejected  ports.ErrorCode
}

// BoardView is attested by the authenticated controller for this request.
func (c *ClusterReader) BoardView() ports.SHA256 { return c.view }

func (c *ClusterReader) Read(ctx context.Context, op ports.Operation, args document) envelope.Result {
	if !catalog.SourceRead(op) {
		return failure(ports.ErrUsage)
	}
	checked, err := validate.ClusterArguments(op, args)
	if err != nil {
		return envelope.FromError(err)
	}
	c.verify.Do(func() {
		if c.Token == "" {
			c.rejected = ports.ErrAuthRequired
			return
		}
		r := c.get(ctx, "/health", "")
		if !r.OK {
			c.rejected = code(r)
			// A missing health route says nothing about task visibility.
			if c.rejected == ports.ErrNotFound {
				c.rejected = ports.ErrNodeUnavailable
			}
			return
		}
		var view ports.HealthView
		if json.Unmarshal(r.Data, &view) != nil || view.Authority != ports.ClusterAuthority || view.Cluster == nil || *view.Cluster != c.ID || view.Status != "ready" {
			c.rejected = ports.ErrBindingChanged
		}
	})
	if c.rejected != "" {
		return failure(c.rejected)
	}
	routes := catalog.LocalRoutes
	if op == ports.OpExecutionBoard {
		routes = []catalog.Route{catalog.ExecutionBoardRoute}
	}
	for _, route := range routes {
		if route.Operation != op || route.Method != http.MethodGet {
			continue
		}
		path := route.Path
		if id, ok := checked["task_id"].(string); ok {
			path = strings.Replace(path, "{task_id}", url.PathEscape(id), 1)
			delete(checked, "task_id")
		}
		values := url.Values{}
		for field, v := range checked {
			if kinds, ok := v.([]string); ok {
				values[field] = kinds
			} else {
				values.Set(field, fmt.Sprint(v))
			}
		}
		if len(values) > 0 {
			path += "?" + values.Encode()
		}
		return c.get(ctx, path, op)
	}
	return failure(ports.ErrUnsupportedCapability)
}

func (c *ClusterReader) get(ctx context.Context, path string, op ports.Operation) envelope.Result {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Origin+path, nil)
	if err != nil {
		return failure(ports.ErrInvalidServerConfig)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if c.Principal != "" {
		req.Header.Set("ATO-Task-Principal", string(c.Principal))
		if c.MCP && op == ports.OpStatus {
			req.Header.Set("ATO-Status-Format", "mcp-v1")
		}
		if c.Board && op != "" && op != ports.OpList {
			req.Header.Set("ATO-Board-Read", "v1")
		}
	}
	var ceiling string
	if access, ok := auth.BoardAccessFrom(ctx); ok && c.Board && c.Principal != "" &&
		(op == ports.OpExecutionBoard || op == ports.OpStatus || op == ports.OpActionItems) {
		ceiling = access.Wire()
		req.Header.Set(auth.BoardAccessHeader, ceiling)
	}
	if op == ports.OpActionItems {
		req.Header.Set("ATO-Action-View", "v1")
	} else if op == ports.OpList {
		req.Header.Set("ATO-List-View", "v1")
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return failure(ports.ErrNodeUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return failure(ports.ErrAuthRequired)
	}
	if resp.StatusCode == http.StatusForbidden {
		return failure(ports.ErrForbidden)
	}
	// A route-level 404 lacks both attestations. Only an authenticated
	// board lookup can establish that a root is invisible to this caller.
	if c.Principal != "" && op != "" && (resp.StatusCode == http.StatusOK || op == ports.OpExecutionBoard && resp.StatusCode == http.StatusNotFound) && resp.Header.Get("ATO-Task-Principal") != string(c.Principal) {
		return failure(ports.ErrBindingChanged)
	}
	if ceiling != "" && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound) &&
		(resp.Header.Get(auth.BoardAccessHeader) != ceiling || len(resp.Header.Values(auth.BoardAccessHeader)) != 1) {
		return failure(ports.ErrUnsupportedCapability)
	}
	if c.Principal != "" && op == ports.OpExecutionBoard && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound) {
		grant := ports.SHA256(resp.Header.Get("ATO-Board-View"))
		if !contract.ValidSHA(grant) || c.view != "" && c.view != grant {
			return failure(ports.ErrStaleRequest)
		}
		c.view = grant
	}
	const maxBytes = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	var result envelope.Result
	if err != nil || len(raw) > maxBytes || json.Unmarshal(raw, &result) != nil || result.SchemaVersion != ports.EnvelopeVersion ||
		result.OK != (result.Error == nil) || envelope.HTTPStatus(result) != resp.StatusCode {
		return failure(ports.ErrNodeUnavailable)
	}
	if result.OK && c.MCP && op == ports.OpStatus && c.Principal != "" && resp.Header.Get("ATO-Status-Format") != "mcp-v1" {
		return failure(ports.ErrUnsupportedCapability)
	}
	if !result.OK {
		return failure(code(result))
	}
	return result
}
