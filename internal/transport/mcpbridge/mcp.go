// Package mcpbridge adapts the shared gateway to the official MCP Go SDK.
package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/jsonschema-go/jsonschema"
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
	schemas := map[ports.Operation]json.RawMessage{}
	operations, err := contract.Operations(principal.Authority == ports.ClusterAuthority, true)
	if err != nil {
		panic(fmt.Sprintf("encode MCP operation schemas: %v", err))
	}
	for _, operation := range operations {
		schemas[operation.Operation] = json.RawMessage(operation.Schema)
	}
	for op, meta := range catalog.LocalOperations {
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
		if schema := schemas[op]; schema != nil {
			tool.InputSchema = schema
		}
		tool.OutputSchema = &jsonschema.Schema{Type: "object"}
		// The gateway applies the same argument validation and error envelope
		// as REST. Discovery schemas may contain nested, admission-only rules.
		srv.AddTool(tool, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			var args map[string]any
			if len(req.Params.Arguments) != 0 {
				var err error
				args, err = validate.StrictObject(req.Params.Arguments)
				if err != nil {
					return toolResult(envelope.FromError(err)), nil
				}
			}
			ctx = auth.WithPrincipal(ctx, principal)
			caller := auth.NetworkCaller(principal, ports.OriginMCP, principal.Authority)
			return toolResult(gw.Call(ctx, caller, op, args)), nil
		})
	}
	return srv
}

func toolResult(res envelope.Result) *mcpsdk.CallToolResult {
	raw, _ := json.Marshal(res)
	out := &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(raw)}},
		IsError: !res.OK,
	}
	if res.OK {
		out.StructuredContent = res
	}
	return out
}
