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

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// ClusterReader is scoped to a single CLI invocation. The controller authenticates
// and authorizes each GET independently, including every continuation.
type ClusterReader struct {
	ID       ports.ClusterID
	Origin   string
	Token    string
	Client   *http.Client
	verify   sync.Once
	rejected ports.ErrorCode
}

func (c *ClusterReader) Read(ctx context.Context, op ports.Operation, args document) envelope.Result {
	switch op {
	case ports.OpList, ports.OpStatus, ports.OpInbox, ports.OpActionItems:
	default:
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
	for _, route := range catalog.LocalRoutes {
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
			values.Set(field, fmt.Sprint(v))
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
	const maxBytes = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	var result envelope.Result
	if err != nil || len(raw) > maxBytes || json.Unmarshal(raw, &result) != nil || result.SchemaVersion != ports.EnvelopeVersion ||
		result.OK != (result.Error == nil) || envelope.HTTPStatus(result) != resp.StatusCode {
		return failure(ports.ErrNodeUnavailable)
	}
	if !result.OK {
		return failure(code(result))
	}
	return result
}
