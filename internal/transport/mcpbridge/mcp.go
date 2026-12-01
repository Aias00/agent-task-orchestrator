// Package mcpbridge adapts the shared gateway to the official MCP Go SDK.
package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// NewHTTP returns a Streamable HTTP handler with per-principal server instances.
func NewHTTP(gw *gateway.Gateway, cfg auth.Config) http.Handler {
	servers := map[ports.PrincipalID]*mcpsdk.Server{}
	for name, principal := range cfg.Principals {
		servers[name] = newServerForTransport(gw, principal, ingress.MCPHTTP)
	}
	handler := mcpsdk.NewStreamableHTTPHandler(func(r *http.Request) *mcpsdk.Server {
		p, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			return nil
		}
		return servers[p.Name]
	}, &mcpsdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: cfg.MaxBodyBytes})
	return handler
}

// RunStdio serves MCP over stdio for one configured principal.
func RunStdio(ctx context.Context, gw *gateway.Gateway, principal auth.Principal) error {
	server := newServerForTransport(gw, principal, ingress.MCPStdio)
	return server.Run(ctx, &mcpsdk.StdioTransport{})
}

func newServerForTransport(gw *gateway.Gateway, principal auth.Principal, transport string) *mcpsdk.Server {
	impl := &mcpsdk.Implementation{Name: "ato", Version: "go-transport"}
	srv := mcpsdk.NewServer(impl, &mcpsdk.ServerOptions{
		Instructions: "Validation previews effective settings and starts no worker. Poll status after submission. " +
			"Human answers require human authority. Execution uses the Observer-only policy.",
	})
<<<<<<< 2e2f96535e8e5ff64d89cb67b45626a3fa203cab
	caller := auth.NetworkCaller(principal, ports.OriginMCP, principal.Authority)
	denied := make(map[string]ports.Operation)
	for op, meta := range catalog.LocalOperations {
		if meta.MCPTool == "" {
			continue
		}
		if !principal.HasScope(op) {
			denied[meta.MCPTool] = op
=======
	for op, meta := range catalog.Operations(gw.Backend.Automation) {
		_, workbench := catalog.WorkbenchFields[op]
		if meta.MCPTool == "" || !principal.HasScope(op) || (workbench || catalog.Collaboration(op)) && gw.Backend.Projects == nil {
>>>>>>> 0363ceb489871a48bc2d8baad69310e283350553
			continue
		}
		tool := &mcpsdk.Tool{
			Name:        meta.MCPTool,
			Description: meta.Description,
			InputSchema: operationSchema(op),
			Annotations: &mcpsdk.ToolAnnotations{
				ReadOnlyHint:    !meta.Mutation,
				DestructiveHint: &meta.Mutation,
				IdempotentHint:  !meta.Mutation,
				OpenWorldHint:   &meta.Mutation,
			},
		}
		operation := op
		srv.AddTool(tool, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			ctx = auth.WithPrincipal(ingress.WithTransport(ctx, transport), principal)
			args := map[string]any{}
			if len(req.Params.Arguments) != 0 {
				var err error
				args, err = validate.StrictObject(req.Params.Arguments)
				if err != nil {
					call, attempt := ingress.Start(ctx, gw.Backend.Ingress, caller, transport, operation)
					return toolResult(ingress.Finish(call, gw.Backend.Ingress, attempt, envelope.FromError(err))), nil
				}
			}
			return toolResult(gw.Call(ctx, caller, operation, args)), nil
		})
	}
	srv.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, request mcpsdk.Request) (mcpsdk.Result, error) {
			req, ok := request.(*mcpsdk.CallToolRequest)
			if !ok || req.Params == nil {
				return next(ctx, method, request)
			}
			op, hidden := denied[req.Params.Name]
			if !hidden {
				return next(ctx, method, request)
			}
			call, attempt := ingress.Start(ctx, gw.Backend.Ingress, caller, transport, op)
			res := ingress.Finish(call, gw.Backend.Ingress, attempt, envelope.Fail(ports.ErrForbidden, "", nil))
			out, err := next(ctx, method, request)
			var wire *jsonrpc.Error
			if res.IngressID != "" && errors.As(err, &wire) {
				reject := *wire
				reject.Data, _ = json.Marshal(map[string]string{"ingress_id": res.IngressID})
				return out, &reject
			}
			return out, err
		}
	})
	return srv
}

<<<<<<< 2e2f96535e8e5ff64d89cb67b45626a3fa203cab
func toolResult(res envelope.Result) *mcpsdk.CallToolResult {
	raw, _ := json.Marshal(res)
	out := &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(raw)}},
		IsError: !res.OK,
=======
func operationSchema(op ports.Operation) *jsonschema.Schema {
	schema := &jsonschema.Schema{Type: "object"}
	fields, ok := catalog.WorkbenchFields[op]
	if !ok {
		return schema
	}
	schema.Properties = map[string]*jsonschema.Schema{}
	for _, field := range strings.Fields(fields) {
		kind := "string"
		switch field {
		case "items", "mentions", "attachments", "repositories", "selected", "agents":
			kind = "array"
		case "active", "primary", "share", "dispatch", "include_snoozed":
			kind = "boolean"
		case "revision", "expected_revision", "limit":
			kind = "integer"
		case "arguments", "patch", "draft", "template", "view", "spec":
			kind = "object"
		}
		schema.Properties[field] = &jsonschema.Schema{Type: kind}
	}
	return schema
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("marshal: %v", err))
>>>>>>> 0363ceb489871a48bc2d8baad69310e283350553
	}
	if res.OK {
		var structured map[string]any
		_ = json.Unmarshal(raw, &structured)
		out.StructuredContent = structured
	}
	return out
}
