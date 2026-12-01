// Package mcpbridge adapts the shared gateway to the official MCP Go SDK.
package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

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
	for op, meta := range catalog.Operations(gw.Backend.Projects != nil) {
		if meta.MCPTool == "" || !principal.HasScope(op) || catalog.WorkbenchOperation(op) && gw.Backend.Projects == nil && !catalog.IsResourceOperation(op) ||
			catalog.IsResourceOperation(op) && gw.Backend.Resources == nil {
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

var collaborationToolFields = map[ports.Operation]string{
	catalog.TeamResources:          "project_id kind name revision",
	catalog.TeamResourceSave:       "project_id kind name expected_revision body request_id",
	catalog.TeamAgentPreview:       "project_id agent repo",
	catalog.TeamWorkflowGet:        "issue_id",
	catalog.TeamWorkflowAction:     "issue_id action expected_revision template to reason target product_id repair request_id",
	catalog.TeamTaskFacts:          "issue_id target",
	catalog.OpTriggerList:          "project_id cursor",
	catalog.OpTriggerPut:           "project_id expected_version rule run_as request_id",
	catalog.OpTriggerGet:           "project_id rule_id version",
	catalog.OpTriggerFire:          "project_id rule_id delivery request_id",
	catalog.OpTriggerReceipts:      "project_id rule_id",
	catalog.OpVCSCreate:            "subject title body request_id",
	catalog.OpVCSBind:              "subject number request_id",
	catalog.OpVCSRefresh:           "receipt_id",
	catalog.OpVCSReconcile:         "receipt_id",
	catalog.OpVCSTimeline:          "issue_id",
	catalog.OpWakeupInbox:          "",
	catalog.OpTaskVCS:              "task_id",
	ports.OpProjectResourceNodes:   "project_id repo",
	ports.OpProjectResourceList:    "project_id cursor limit",
	ports.OpProjectResourceCapture: "project_id repo paths nodes preview request_id",
	ports.OpProjectResourceRevoke:  "project_id resource_id request_id",
	ports.OpProjectResourceStatus:  "project_id resource_id task_id child_task_id node",
	ports.OpProjectResourceAction:  "project_id resource_id task_id child_task_id node action request_id",
	ports.OpProjectResourceContent: "project_id resource_id task_id child_task_id node path",
}

func operationSchema(op ports.Operation) *jsonschema.Schema {
	schema := &jsonschema.Schema{Type: "object"}
	fields, ok := catalog.WorkbenchFields[op]
	if !ok {
		fields, ok = collaborationToolFields[op]
		if !ok {
			return schema
		}
	}
	schema.Properties = map[string]*jsonschema.Schema{}
	for _, field := range strings.Fields(fields) {
		kind := "string"
		switch field {
		case "items", "mentions", "attachments", "repositories", "selected", "agents", "paths", "nodes":
			kind = "array"
		case "active", "primary", "share", "dispatch", "include_snoozed":
			kind = "boolean"
		case "revision", "expected_revision", "limit", "expected_version", "version", "number":
			kind = "integer"
		case "arguments", "patch", "draft", "template", "view", "spec", "plan", "continuation", "target", "repair", "rule", "delivery", "subject":
			kind = "object"
		case "agent":
			if op == catalog.TeamAgentPreview {
				kind = "object"
			}
		case "body":
			if op == catalog.TeamResourceSave {
				kind = "object"
			}
		}
		schema.Properties[field] = &jsonschema.Schema{Type: kind}
	}
	return schema
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("marshal: %v", err))
	}
	return b
}
