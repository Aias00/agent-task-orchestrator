// Package mcpbridge adapts the shared gateway to the official MCP Go SDK.
package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

var describeOperations = contract.Operations

func serverOperations(gw *gateway.Gateway, cluster bool) ([]contract.OperationDescription, error) {
	if gw.Backend.OpenTasks != nil {
		return contract.DeploymentOperations(true)
	}
	return describeOperations(cluster, true)
}

// NewHTTP returns a Streamable HTTP handler with per-principal server instances.
func NewHTTP(gw *gateway.Gateway, cfg auth.Config, cluster bool) (http.Handler, error) {
	servers := map[ports.PrincipalID]*mcpsdk.Server{}
	descriptionsCache := map[bool][]contract.OperationDescription{}
	for name, principal := range cfg.Principals {
		effectiveCluster := cluster || principal.Authority == ports.ClusterAuthority
		descriptions, ok := descriptionsCache[effectiveCluster]
		if !ok {
			var err error
			descriptions, err = serverOperations(gw, effectiveCluster)
			if err != nil {
				return nil, fmt.Errorf("build MCP HTTP server for %q: load MCP operation schemas: %w", name, err)
			}
			descriptionsCache[effectiveCluster] = descriptions
		}
		server, err := configuredServerWithDescriptions(gw, principal, ingress.MCPHTTP, effectiveCluster, cfg.ExecutionBoardEnabled, descriptions, nil)
		if err != nil {
			return nil, fmt.Errorf("build MCP HTTP server for %q: %w", name, err)
		}
		servers[name] = server
	}
	handler := mcpsdk.NewStreamableHTTPHandler(func(r *http.Request) *mcpsdk.Server {
		p, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			return nil
		}
		return servers[p.Name]
	}, &mcpsdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: cfg.MaxBodyBytes})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extend := http.NewResponseController(w).SetWriteDeadline
		ctx := context.WithValue(r.Context(), toolWriteDeadline{}, extend)
		if opts := discoveryOptionsFromHTTP(r); opts.Phase != "" || opts.Role != "" || opts.Detail != "" || len(opts.Tools) > 0 {
			ctx = WithDiscoveryOptions(ctx, opts)
		}
		handler.ServeHTTP(w, r.WithContext(ctx))
	}), nil
}

type toolWriteDeadline struct{}

// RunStdio serves MCP over stdio for one configured principal.
func RunStdio(ctx context.Context, gw *gateway.Gateway, principal auth.Principal, cluster bool) error {
	server, err := NewStdioServer(ctx, gw, principal, cluster)
	if err != nil {
		return err
	}
	return server.Run(ctx, &mcpsdk.StdioTransport{})
}

// NewStdioServer pins the local configuration for the lifetime of a stdio connection.
func NewStdioServer(ctx context.Context, gw *gateway.Gateway, principal auth.Principal, cluster bool) (*mcpsdk.Server, error) {
	cfg, _ := auth.ConfigFromContext(ctx)
	return configuredServer(gw, principal, ingress.MCPStdio, cluster, cfg.ExecutionBoardEnabled, &cfg)
}
func newServerForTransport(gw *gateway.Gateway, principal auth.Principal, transport string, cluster bool) (*mcpsdk.Server, error) {
	return configuredServer(gw, principal, transport, cluster, false, nil)
}

func configuredServer(gw *gateway.Gateway, principal auth.Principal, transport string, cluster, board bool, pinned *auth.Config) (*mcpsdk.Server, error) {
	cluster = cluster || principal.Authority == ports.ClusterAuthority
	descriptions, err := serverOperations(gw, cluster)
	if err != nil {
		return nil, fmt.Errorf("load MCP operation schemas: %w", err)
	}
	return configuredServerWithDescriptions(gw, principal, transport, cluster, board, descriptions, pinned)
}

func configuredServerWithDescriptions(gw *gateway.Gateway, principal auth.Principal, transport string, cluster, board bool, descriptions []contract.OperationDescription, pinned *auth.Config) (*mcpsdk.Server, error) {
	var err error
	impl := &mcpsdk.Implementation{Name: "ato", Version: "go-transport"}
	srv := mcpsdk.NewServer(impl, &mcpsdk.ServerOptions{
		Instructions: "Validation previews effective settings and starts no worker. Poll status after submission. " +
			"Human answers require human authority. Execution uses the Observer-only policy.",
	})
	caller := auth.NetworkCaller(principal, ports.OriginMCP, principal.Authority)
	schemas := make(map[ports.Operation]json.RawMessage, len(descriptions))
	for _, description := range descriptions {
		schemas[description.Operation] = description.Schema
		if principal.TaskSources != nil {
			schemas[description.Operation] = catalog.SourceSchema(description.Operation, description.Schema)
		}
	}
	denied := make(map[string]ports.Operation)
	allowedTools := make(map[string]ports.Operation)
	hasResources := gw.ProjectResourceBackend() != nil
	operations := catalog.ServerOperations(principal.Authority, gw.Backend.Automation != nil)
	if board {
		meta := operations[ports.OpExecutionBoard]
		meta.MCPTool = "ato_execution_board"
		operations[ports.OpExecutionBoard] = meta
		schemas[ports.OpExecutionBoard] = catalog.ExecutionBoardSchema(principal.TaskSources != nil)
	}
	for op, meta := range operations {
		_, workbench := catalog.WorkbenchFields[op]
		_, historical := catalog.HistoricalOperations[op]
		if meta.MCPTool == "" || (workbench || historical || catalog.Collaboration(op)) && !gw.Backend.WorkbenchConfigured() ||
			catalog.IsResourceOperation(op) && !hasResources {
			continue
		}
		if !principal.HasScope(op) {
			denied[meta.MCPTool] = op
			continue
		}
		openWorld := meta.Mutation || op == ports.OpGithubPREvidence
		tool := &mcpsdk.Tool{
			Name:         meta.MCPTool,
			Description:  meta.Description,
			OutputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations: &mcpsdk.ToolAnnotations{
				ReadOnlyHint:    !meta.Mutation && op != ports.OpGithubPREvidence,
				DestructiveHint: &meta.Mutation,
				IdempotentHint:  !meta.Mutation && op != ports.OpGithubPREvidence,
				OpenWorldHint:   &openWorld,
			},
		}
		var input *jsonschema.Resolved
		validateFilters := op == ports.OpActionItems || op == ports.OpExecutionBoard
		if schema := schemas[op]; schema != nil && !validateFilters {
			// Publish the shared schema for discovery. Nested validation of
			// stored requests belongs after replay checks in the backend.
			tool.InputSchema = schema
		} else {
			var schema *jsonschema.Schema
			if validateFilters {
				schema = new(jsonschema.Schema)
				if err := json.Unmarshal(schemas[op], schema); err != nil {
					return nil, fmt.Errorf("load %s input schema: %w", meta.MCPTool, err)
				}
			} else {
				schema = operationSchema(op)
			}
			tool.InputSchema = schema
			input, err = schema.Resolve(nil)
			if err != nil {
				return nil, fmt.Errorf("resolve %s input schema: %w", meta.MCPTool, err)
			}
		}
		operation := op
		allowedTools[meta.MCPTool] = op
		srv.AddTool(tool, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			if pinned != nil {
				ctx = auth.WithConfig(ctx, *pinned)
			}
			ctx = auth.WithPrincipal(ingress.WithTransport(ctx, transport), principal)
			args := map[string]any{}
			var err error
			raw := req.Params.Arguments
			// The optional action-items filter can be omitted or sent as JSON null.
			if len(raw) != 0 && !(operation == ports.OpActionItems && string(raw) == "null") {
				args, err = validate.StrictObject(raw)
			}
			if err == nil && input != nil && input.Validate(schemaValue(args)) != nil {
				err = &ports.APIError{Code: ports.ErrUsage}
			}
			if err == nil {
				deadline := time.Duration(0)
				if timeout := catalog.WorkerVersionTimeout(operation, args["refresh"] == true); timeout > 0 {
					deadline = timeout + 10*time.Second
				} else if operation == ports.OpGithubSync {
					deadline = 95 * time.Second
				}
				if deadline > 0 {
					if extend, ok := ctx.Value(toolWriteDeadline{}).(func(time.Time) error); ok {
						_ = extend(time.Now().Add(deadline))
					}
				}
				result := gw.Call(ctx, caller, operation, args)
				if !gw.ResponseCurrent(ctx) {
					result = gateway.RevokedResponse(operation, args)
				}
				return toolResult(result), nil
			}
			ctx = ingress.WithEvidenceSection(ctx, operation, args["section"])
			call, attempt := ingress.Start(ctx, gw.Backend.Ingress, caller, transport, operation)
			return toolResult(ingress.Finish(call, gw.Backend.Ingress, attempt, envelope.FromError(err))), nil
		})
	}
	srv.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, request mcpsdk.Request) (mcpsdk.Result, error) {
			if listReq, ok := request.(*mcpsdk.ListToolsRequest); ok {
				res, err := next(ctx, method, request)
				if err != nil {
					return res, err
				}
				var reqMeta mcpsdk.Meta
				if listReq.Params != nil {
					reqMeta = listReq.Params.Meta
				}
				opts, active := resolveDiscoveryOptions(ctx, reqMeta)
				if !active {
					return res, nil
				}
				listRes, ok := res.(*mcpsdk.ListToolsResult)
				if !ok || listRes == nil {
					return res, nil
				}
				filtered, discoveryMeta := applyToolDiscovery(listRes.Tools, allowedTools, opts)
				cp := *listRes
				cp.Tools = filtered
				meta := mcpsdk.Meta{}
				for k, v := range listRes.Meta {
					meta[k] = v
				}
				meta["ato_discovery"] = discoveryMeta
				cp.Meta = meta
				return &cp, nil
			}
			req, ok := request.(*mcpsdk.CallToolRequest)
			if !ok || req.Params == nil {
				return next(ctx, method, request)
			}
			op, hidden := denied[req.Params.Name]
			if !hidden {
				return next(ctx, method, request)
			}
			if op == ports.OpEvidence || op == catalog.IssueTaskRead {
				if args, e := validate.StrictObject(req.Params.Arguments); e == nil {
					ctx = ingress.WithEvidenceSection(ctx, op, args["section"])
				}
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
	return srv, nil
}

var collaborationToolFields = map[ports.Operation]string{
	catalog.TeamResources:          "project_id kind name revision",
	catalog.TeamResourceSave:       "project_id kind name expected_revision body request_id",
	catalog.TeamAgentPreview:       "project_id agent repo",
	catalog.TeamWorkflowGet:        "issue_id",
	catalog.TeamWorkflowAction:     "issue_id action expected_revision template to reason target product_id repair impact_sha256 request_id",
	catalog.TeamTaskFacts:          "issue_id target",
	catalog.OpTriggerGet:           "project_id rule_id version",
	catalog.OpTriggerList:          "project_id cursor",
	catalog.OpTriggerReceipts:      "project_id rule_id",
	catalog.OpTriggerReconcile:     "project_id rule_id receipt_id request_id",
	catalog.OpVCSSettle:            "receipt_id url error request_id",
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
		case "revision", "expected_revision", "limit", "version":
			kind = "integer"
		case "arguments", "patch", "draft", "template", "view", "spec", "plan", "continuation", "target", "repair":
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
		property := &jsonschema.Schema{Type: kind}
		// The gateway accepts numeric strings for these existing selectors.
		if op == catalog.TeamResources && field == "revision" || op == catalog.OpTriggerGet && field == "version" {
			property = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{{Type: "integer"}, {Type: "string"}}}
		}
		schema.Properties[field] = property
	}
	return schema
}

func schemaValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = schemaValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = schemaValue(val)
		}
		return out
	default:
		return v
	}
}

func toolResult(res envelope.Result) *mcpsdk.CallToolResult {
	raw, _ := json.Marshal(res)
	out := &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(raw)}},
		IsError: !res.OK,
	}
	out.StructuredContent = json.RawMessage(raw)
	return out
}
