"""Official MCP Python SDK 2.3 adapter; no protocol implementation lives here."""
from __future__ import annotations

import json

from ato import __version__
from ato.server.service import MUTATIONS, MCP_OPERATIONS


def create_server(service, principal):
    import anyio
    from mcp import types
    from mcp.server.lowlevel import Server

    async def list_tools(context, params):
        return types.ListToolsResult(tools=[
            types.Tool(name="ato_" + name, description=description, inputSchema=shape,
                       annotations=types.ToolAnnotations(readOnlyHint=name not in getattr(service, "mutations", MUTATIONS),
                                                         destructiveHint=name in getattr(service, "mutations", MUTATIONS),
                                                         idempotentHint=name not in getattr(service, "mutations", MUTATIONS),
                                                         openWorldHint=name in getattr(service, "mutations", MUTATIONS)))
            for name, (scope, shape, description) in getattr(service, "mcp_operations", MCP_OPERATIONS).items() if scope in principal.scopes
        ])

    async def call_tool(context, params):
        name = params.name.removeprefix("ato_") if params.name.startswith("ato_") else ""
        # Use a fixed, authenticated principal for this server instance. Session-manager tasks
        # cannot accidentally inherit another request's ContextVar or mutable global identity.
        # Do not prevalidate against tools/list here: exact historical submit
        # replays must reach the journal before new-intent schema requirements.
        result = await anyio.to_thread.run_sync(
            lambda: service.call(principal, name, params.arguments or {}, origin="mcp"))
        return types.CallToolResult(content=[types.TextContent(type="text", text=json.dumps(result, ensure_ascii=False))],
                                    structuredContent=result, isError=not result["ok"])

    workflow_instructions = (
        " Use ato_workflow_* for frozen parallel DAGs with separate worktrees and final product acceptance. "
        "All workflow execution timeouts are explicit. "
        "Use workflow controls for children; child completion never proves parent completion."
        if "workflow_submit" in getattr(service, "mcp_operations", MCP_OPERATIONS)
        else " Cluster tasks require an explicit execution node and fixed commit."
    )
    if "workflow_submit" in getattr(service, "mcp_operations", MCP_OPERATIONS):
        shape = getattr(service, "mcp_operations", MCP_OPERATIONS)["workflow_submit"][1]["properties"]["spec"]
        workflow_instructions += (
            " Cluster DAG nodes require node_id; integration_node_id and final_node_id are explicit. "
            "Human acceptance binds product, run, generation and input_sha256. Poll durable commands and paginated evidence."
            if "integration_node_id" in shape["properties"] else
            " This local workflow service rejects remote nodes; use a configured cluster entrypoint for cross-device DAGs."
        )
    return Server("ato", version=__version__, on_list_tools=list_tools, on_call_tool=call_tool,
                  instructions="Set explicit worker and configured reviewer execution timeouts before validate/submit; panels require a timeout for every member. "
                  "Validation previews effective settings and starts no worker. Inspect receipt timeout/source and poll status. "
                  "Use ato_reviews pagination for complete panel/member evidence; a partial group is not approval. "
                  "Worker file contents cannot change the outer execution deadline. Reconnect/rediscover tools after schema changes. "
                  "A submitted task is not a completed task. Human answers require human authority." + workflow_instructions)


async def run_stdio(service, principal):
    from mcp.server.stdio import stdio_server

    server = create_server(service, principal)
    async with stdio_server() as (reader, writer):
        await server.run(reader, writer, server.create_initialization_options())
