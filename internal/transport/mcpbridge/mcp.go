// Package mcpbridge adapts the shared gateway to the official MCP Go SDK.
package mcpbridge

import (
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
func NewHTTP(gw *gateway.Gateway, cfg auth.Config, cluster bool) http.Handler {
	servers := map[ports.PrincipalID]*mcpsdk.Server{}
	for name, principal := range cfg.Principals {
		servers[name] = newServer(gw, principal, cluster)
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
func RunStdio(ctx context.Context, gw *gateway.Gateway, principal auth.Principal, cluster bool) error {
	server := newServer(gw, principal, cluster)
	return server.Run(ctx, &mcpsdk.StdioTransport{})
}

func newServer(gw *gateway.Gateway, principal auth.Principal, cluster bool) *mcpsdk.Server {
	impl := &mcpsdk.Implementation{Name: "ato", Version: "go-transport"}
	srv := mcpsdk.NewServer(impl, &mcpsdk.ServerOptions{
		Instructions: "Validation previews effective settings and starts no worker. Poll status after submission. " +
			"Human answers require human authority. Execution uses the Observer-only policy.",
	})
	operations, err := contract.Operations(cluster, true)
	if err != nil {
		panic(fmt.Errorf("encode static MCP schemas: %w", err))
	}
	schemas := make(map[ports.Operation]json.RawMessage)
	for _, op := range operations {
		switch op.Operation {
		case ports.OpValidate, ports.OpSubmit, ports.OpResume:
			schemas[op.Operation] = json.RawMessage(op.Schema)
		}
	}
	for op, meta := range catalog.LocalOperations {
		if meta.MCPTool == "" || !principal.HasScope(op) {
			continue
		}
		schema := schemas[op]
		if schema == nil {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		tool := &mcpsdk.Tool{
			Name:         meta.MCPTool,
			Description:  meta.Description,
			InputSchema:  schema,
			OutputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations: &mcpsdk.ToolAnnotations{
				ReadOnlyHint:    !meta.Mutation,
				DestructiveHint: &meta.Mutation,
				IdempotentHint:  !meta.Mutation,
				OpenWorldHint:   &meta.Mutation,
			},
		}
		// The schema is for discovery. New-intent spec validation runs in
		// the application after authorization and durable request lookup.
		srv.AddTool(tool, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			ctx = auth.WithPrincipal(ctx, principal)
			caller := auth.NetworkCaller(principal, ports.OriginMCP, principal.Authority)
			raw := req.Params.Arguments
			if len(raw) == 0 {
				raw = json.RawMessage(`{}`)
			}
			args, err := validate.StrictObject(raw)
			var res envelope.Result
			if err != nil {
				res = envelope.FromError(err)
			} else {
				res = gw.Call(ctx, caller, op, args)
			}
			payload := mustMarshal(res)
			out := &mcpsdk.CallToolResult{
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(payload)}},
				IsError: !res.OK,
			}
			if res.OK {
				out.StructuredContent = json.RawMessage(payload)
			}
			return out, nil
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
