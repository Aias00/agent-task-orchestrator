// Package mcpbridge adapts the shared gateway to the official MCP Go SDK.
package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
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
	schemas, err := contract.Operations(principal.Authority == ports.ClusterAuthority, true)
	if err != nil {
		panic(fmt.Sprintf("build MCP schemas: %v", err))
	}
	reviewSchemas := make(map[ports.Operation]json.RawMessage)
	for _, schema := range schemas {
		switch schema.Operation {
		case ports.OpValidate, ports.OpSubmit, ports.OpReviews:
			reviewSchemas[schema.Operation] = schema.Schema
		}
	}
	for op, meta := range catalog.LocalOperations {
		if meta.MCPTool == "" || !principal.HasScope(op) {
			continue
		}
		tool := &mcpsdk.Tool{
			Name:        meta.MCPTool,
			Description: meta.Description,
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations: &mcpsdk.ToolAnnotations{
				ReadOnlyHint:    !meta.Mutation,
				DestructiveHint: &meta.Mutation,
				IdempotentHint:  !meta.Mutation,
				OpenWorldHint:   &meta.Mutation,
			},
		}
		call := func(ctx context.Context, args map[string]any) envelope.Result {
			ctx = auth.WithPrincipal(ctx, principal)
			caller := auth.NetworkCaller(principal, ports.OriginMCP, principal.Authority)
			return gw.Call(ctx, caller, op, args)
		}
		if schema, ok := reviewSchemas[op]; ok {
			tool.InputSchema = schema
			// Keep nested submission validation in the gateway so an admitted
			// intent can replay with its historical spec. Preserve JSON numbers.
			srv.AddTool(tool, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
				raw := req.Params.Arguments
				if len(raw) == 0 {
					raw = json.RawMessage(`{}`)
				}
				if op == ports.OpReviews {
					if _, err := contract.ValidateArguments(op, raw, principal.Authority == ports.ClusterAuthority); err != nil {
						out, _ := toolResult(envelope.FromError(err))
						return out, nil
					}
				}
				args, err := validate.StrictObject(raw)
				if err != nil {
					out, _ := toolResult(envelope.FromError(err))
					return out, nil
				}
				out, _ := toolResult(call(ctx, args))
				return out, nil
			})
			continue
		}
		mcpsdk.AddTool(srv, tool, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args map[string]any) (*mcpsdk.CallToolResult, map[string]any, error) {
			out, payload := toolResult(call(ctx, args))
			return out, payload, nil
		})
	}
	return srv
}

func toolResult(res envelope.Result) (*mcpsdk.CallToolResult, map[string]any) {
	var payload map[string]any
	raw := mustMarshal(res)
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	_ = decoder.Decode(&payload)
	out := &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(raw)}},
		IsError: !res.OK,
	}
	if res.OK {
		out.StructuredContent = payload
	}
	return out, payload
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("marshal: %v", err))
	}
	return b
}
