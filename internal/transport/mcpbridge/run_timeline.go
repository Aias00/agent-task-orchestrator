package mcpbridge

import (
	"context"
	"encoding/json"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func addEvidenceTool(srv *mcpsdk.Server, tool *mcpsdk.Tool, gw *gateway.Gateway, principal auth.Principal, op ports.Operation) {
	operations, err := contract.Operations(principal.Authority == ports.ClusterAuthority, true)
	if err == nil {
		for _, entry := range operations {
			if entry.Operation == op {
				tool.InputSchema = json.RawMessage(entry.Schema)
				break
			}
		}
	}
	// Decode the original JSON and forward the original envelope bytes.
	// SQLite event IDs can exceed the exact integer range of float64.
	srv.AddTool(tool, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		args := map[string]any{}
		var err error
		if len(req.Params.Arguments) > 0 {
			args, err = validate.StrictObject(req.Params.Arguments)
		}
		var res envelope.Result
		if err != nil {
			res = envelope.FromError(err)
		} else {
			ctx = auth.WithPrincipal(ctx, principal)
			caller := auth.NetworkCaller(principal, ports.OriginMCP, principal.Authority)
			res = gw.Call(ctx, caller, op, args)
		}
		raw := mustMarshal(res)
		out := &mcpsdk.CallToolResult{IsError: !res.OK,
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(raw)}},
		}
		if res.OK {
			out.StructuredContent = json.RawMessage(raw)
		}
		return out, nil
	})
}
