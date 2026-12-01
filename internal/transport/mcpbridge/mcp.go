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
	server := newServer(gw, principal)
	return server.Run(ctx, &mcpsdk.StdioTransport{})
}

func newServer(gw *gateway.Gateway, principal auth.Principal) *mcpsdk.Server {
	return newServerForTransport(gw, principal, ingress.MCPStdio)
}

func newServerForTransport(gw *gateway.Gateway, principal auth.Principal, transport string) *mcpsdk.Server {
	impl := &mcpsdk.Implementation{Name: "ato", Version: "go-transport"}
	srv := mcpsdk.NewServer(impl, &mcpsdk.ServerOptions{
		Instructions: "Validation previews effective settings and starts no worker. Poll status after submission. " +
			"Human answers require human authority. Execution uses the Observer-only policy.",
	})
	caller := auth.NetworkCaller(principal, ports.OriginMCP, principal.Authority)
	denied := make(map[string]ports.Operation)
<<<<<<< a76e21ecede43c219500009af236690055484bd0
	for op, meta := range catalog.NetworkOperations(principal.Authority) {
		if meta.MCPTool == "" {
=======
	for op, meta := range catalog.Operations(gw.Backend.Automation) {
		_, workbench := catalog.WorkbenchFields[op]
		if meta.MCPTool == "" || (workbench || catalog.Collaboration(op)) && gw.Backend.Projects == nil {
>>>>>>> 054459d4de615f0830684f77f5bb2b5ed40a081c
			continue
		}
		if !principal.HasScope(op) {
			denied[meta.MCPTool] = op
			continue
		}
		schema := operationSchema(op)
		input, err := schema.Resolve(nil)
		if err != nil {
			panic(err)
		}
		tool := &mcpsdk.Tool{
			Name:        meta.MCPTool,
			Description: meta.Description,
			InputSchema: schema,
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
		if op == ports.OpTrace || op == ports.OpEvidence {
			setEvidenceSchema(tool, principal.Authority, op)
		}
		operation := op
		srv.AddTool(tool, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			ctx = auth.WithPrincipal(ingress.WithTransport(ctx, transport), principal)
			args := map[string]any{}
<<<<<<< a76e21ecede43c219500009af236690055484bd0
			// The optional action-items filter can be omitted or sent as JSON null.
			if len(req.Params.Arguments) != 0 && !(operation == ports.OpActionItems && string(req.Params.Arguments) == "null") {
				var err error
=======
			var err error
			if len(req.Params.Arguments) != 0 {
>>>>>>> 054459d4de615f0830684f77f5bb2b5ed40a081c
				args, err = validate.StrictObject(req.Params.Arguments)
			}
			if err == nil && input.Validate(args) != nil {
				err = &ports.APIError{Code: ports.ErrUsage}
			}
			if err == nil {
				return toolResult(gw.Call(ctx, caller, operation, args)), nil
			}
			call, attempt := ingress.Start(ctx, gw.Backend.Ingress, caller, transport, operation)
			return toolResult(ingress.Finish(call, gw.Backend.Ingress, attempt, envelope.FromError(err))), nil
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

func toolResult(res envelope.Result) *mcpsdk.CallToolResult {
	raw, _ := json.Marshal(res)
	out := &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(raw)}},
		IsError: !res.OK,
	}
<<<<<<< a76e21ecede43c219500009af236690055484bd0
	out.StructuredContent = json.RawMessage(raw)
=======
	var structured map[string]any
	_ = json.Unmarshal(raw, &structured)
	out.StructuredContent = structured
>>>>>>> 054459d4de615f0830684f77f5bb2b5ed40a081c
	return out
}
