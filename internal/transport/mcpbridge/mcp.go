// Package mcpbridge adapts the shared gateway to the official MCP Go SDK.
package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/jsonschema-go/jsonschema"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

// NewHTTP returns a Streamable HTTP handler with per-principal server instances.
func NewHTTP(gw *gateway.Gateway, cfg auth.Config) http.Handler {
	servers := map[ports.PrincipalID]*mcpsdk.Server{}
	for name, principal := range cfg.Principals {
		servers[name] = newServer(gw, principal)
	}
	handler := mcpsdk.NewStreamableHTTPHandler(func(r *http.Request) *mcpsdk.Server {
		p, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			return nil
		}
		return servers[p.Name]
	}, &mcpsdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return handler
}

// RunStdio serves MCP over stdio for one configured principal.
func RunStdio(ctx context.Context, gw *gateway.Gateway, principal auth.Principal) error {
	server := newServer(gw, principal)
	return server.Run(ctx, &mcpsdk.StdioTransport{})
}

func newServer(gw *gateway.Gateway, principal auth.Principal) *mcpsdk.Server {
	impl := &mcpsdk.Implementation{Name: "ato", Version: "go-transport"}
	srv := mcpsdk.NewServer(impl, &mcpsdk.ServerOptions{
		Instructions: "Validation previews effective settings and starts no worker. Poll status after submission. " +
			"Human answers require human authority. Execution uses the Observer-only policy.",
	})
	for op, meta := range catalog.NetworkOperations(principal.Authority) {
		if meta.MCPTool == "" || !principal.HasScope(op) {
			continue
		}
		tool := &mcpsdk.Tool{
			Name:        meta.MCPTool,
			Description: meta.Description,
			InputSchema: &jsonschema.Schema{Type: "object"},
			Annotations: &mcpsdk.ToolAnnotations{
				ReadOnlyHint:    !meta.Mutation,
				DestructiveHint: &meta.Mutation,
				IdempotentHint:  !meta.Mutation,
				OpenWorldHint:   &meta.Mutation,
			},
		}
		if op == ports.OpActionItems {
			tool.InputSchema = actionItemsSchema(principal.Authority)
		}
		operation := op
		if operation == ports.OpTrace || operation == ports.OpEvidence {
			addEvidenceTool(srv, tool, gw, principal, operation)
			continue
		}
		mcpsdk.AddTool(srv, tool, func(ctx context.Context, req *mcpsdk.CallToolRequest, args map[string]any) (*mcpsdk.CallToolResult, map[string]any, error) {
			ctx = auth.WithPrincipal(ctx, principal)
			caller := auth.NetworkCaller(principal, ports.OriginMCP, principal.Authority)
			res := gw.Call(ctx, caller, operation, args)
			var payload map[string]any
			_ = json.Unmarshal(mustMarshal(res), &payload)
			text, _ := json.Marshal(payload)
			out := &mcpsdk.CallToolResult{
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(text)}},
				IsError: !res.OK,
			}
			if res.OK {
				out.StructuredContent = payload
			}
			return out, payload, nil
		})
	}
	return srv
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("marshal: %v", err))
	}
	return b
}
