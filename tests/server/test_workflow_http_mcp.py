"""Optional real transport tests with mocked workflow driver; never a real provider."""
from contextlib import asynccontextmanager
import unittest
from unittest.mock import patch

import httpx2
from mcp import ClientSession
from mcp.client.streamable_http import streamable_http_client

from ato.server.http import create_app
from ato.server.service import MCP_OPERATIONS
from server_fixtures import BOT_TOKEN, HUMAN_TOKEN, ServerFixture
from test_http_mcp import lifespan
from test_workflows import specification


class WorkflowTransportTests(ServerFixture, unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.driver = self.enterContext(patch("ato.workflows.daemon.start"))
        self.app = create_app(self.service)
        await self.enterAsyncContext(lifespan(self.app))
        self.client = await self.enterAsyncContext(httpx2.AsyncClient(
            transport=httpx2.ASGITransport(app=self.app), base_url="http://testserver",
            headers={"Authorization": "Bearer " + BOT_TOKEN}))

    @asynccontextmanager
    async def sdk(self, token=BOT_TOKEN):
        async with httpx2.AsyncClient(transport=httpx2.ASGITransport(app=self.app),
                                      headers={"Authorization": "Bearer " + token}) as client:
            async with streamable_http_client("http://testserver/mcp", http_client=client) as streams:
                async with ClientSession(*streams, read_timeout_seconds=10) as session:
                    await session.initialize()
                    yield session

    async def test_http_submit_mcp_replay_and_evidence(self):
        args = {"repo": "demo", "spec": specification("demo")}
        response = await self.client.post("/api/v1/workflows", json=args, headers={"Idempotency-Key": "wf"})
        self.assertEqual(response.status_code, 202)
        identity = response.json()["data"]["workflow_id"]
        async with self.sdk() as session:
            listing = {t.name: t for t in (await session.list_tools()).tools}
            self.assertEqual(listing["ato_workflow_submit"].input_schema, MCP_OPERATIONS["workflow_submit"][1])
            self.assertNotIn("ato_workflow_accept", listing)
            replay = await session.call_tool("ato_workflow_submit", {**args, "request_id": "wf"})
            self.assertEqual(replay.structured_content["data"]["workflow_id"], identity)
            evidence = await session.call_tool("ato_workflow_evidence", {"workflow_id": identity,
                                                                         "node_id": "a", "section": "spec"})
            self.assertFalse(evidence.is_error)
        state = await self.client.get(f"/api/v1/workflows/{identity}")
        self.assertEqual(state.status_code, 200)
        self.assertEqual(state.json()["data"]["status"], "queued")
        async with self.sdk(HUMAN_TOKEN) as session:
            names = {t.name for t in (await session.list_tools()).tools}
            self.assertIn("ato_workflow_accept", names)
            self.assertNotIn("ato_workflow_submit", names)
        self.assertEqual(self.store.list_tasks(), [])

    async def test_invalid_graph_and_duplicate_authoritative_ids_rejected(self):
        spec = specification("demo"); spec["nodes"][0]["depends_on"] = ["join"]
        result = await self.client.post("/api/v1/workflows", json={"repo": "demo", "spec": spec},
                                        headers={"Idempotency-Key": "bad"})
        self.assertEqual(result.status_code, 400)
        result = await self.client.post("/api/v1/workflows/" + "workflow-" + "0" * 32 + "/stop",
            json={"workflow_id": "workflow-" + "0" * 32}, headers={"Idempotency-Key": "duplicate"})
        self.assertEqual(result.status_code, 400)
        self.driver.assert_not_called()
