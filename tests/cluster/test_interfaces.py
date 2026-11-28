"""Real REST and MCP SDK adapters using the same shared PostgreSQL fixture."""
from contextlib import asynccontextmanager
import asyncio
import json
import os
import unittest
from unittest.mock import patch

import httpx2
from mcp import ClientSession
from mcp.client.streamable_http import streamable_http_client

from fixtures import ClusterFixture
from ato.cluster.service import ClusterService, CLUSTER_MCP_OPERATIONS
from ato.cluster.entrypoints import node_app
from ato.server.http import create_app


@asynccontextmanager
async def lifespan(app):
    incoming, outgoing = asyncio.Queue(), asyncio.Queue()
    task = asyncio.create_task(app({"type": "lifespan", "asgi": {"version": "3.0", "spec_version": "2.0"}},
                                   incoming.get, outgoing.put))
    await incoming.put({"type": "lifespan.startup"})
    assert (await asyncio.wait_for(outgoing.get(), 10))["type"] == "lifespan.startup.complete"
    try:
        yield
    finally:
        await incoming.put({"type": "lifespan.shutdown"})
        assert (await asyncio.wait_for(outgoing.get(), 10))["type"] == "lifespan.shutdown.complete"
        await asyncio.wait_for(task, 10)


class InterfaceTests(ClusterFixture, unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.apps = [create_app(self.service), create_app(ClusterService(self.cfg, client=self.transport))]
        self.clients = []
        for app in self.apps:
            await self.enterAsyncContext(lifespan(app))
            self.clients.append(await self.enterAsyncContext(httpx2.AsyncClient(transport=httpx2.ASGITransport(app=app),
                base_url="http://testserver", headers={"Authorization": "Bearer " + os.environ["ATO_SERVER_TOKEN_BOT"]})))

    @asynccontextmanager
    async def sdk(self):
        async with httpx2.AsyncClient(transport=httpx2.ASGITransport(app=self.apps[1]),
                                     headers={"Authorization": "Bearer " + os.environ["ATO_SERVER_TOKEN_BOT"]}) as client:
            async with streamable_http_client("http://testserver/mcp", http_client=client) as streams:
                async with ClientSession(*streams, read_timeout_seconds=10) as session:
                    await session.initialize()
                    yield session

    async def test_rest_mcp_share_identity_request_journal_and_node_schema(self):
        args = {"repo": "repo", "node": "node-b", "spec": self.spec()}
        response = await self.clients[0].post("/api/v1/tasks", json=args, headers={"Idempotency-Key": "cross-entry"})
        self.assertEqual(response.status_code, 202, response.text)
        receipt = response.json()["data"]
        async with self.sdk() as session:
            listing = {t.name: t for t in (await session.list_tools()).tools}
            self.assertEqual(listing["ato_submit"].input_schema, CLUSTER_MCP_OPERATIONS["submit"][1])
            self.assertIn("ato_nodes", listing)
            self.assertIn("ato_artifact_read", listing)
            self.assertNotIn("ato_answer", listing)
            self.assertNotIn("ato_accept", listing)
            self.assertIn("ato_workflow_submit", listing)
            self.assertNotIn("ato_workflow_accept", listing)
            self.assertNotIn("ato_workflow_answer", listing)
            replay = await session.call_tool("ato_submit", {**args, "request_id": "cross-entry"})
            self.assertEqual(replay.structured_content["data"], receipt)
        self.scheduler.tick()
        status = await self.clients[1].get("/api/v1/tasks/" + receipt["task_id"])
        self.assertEqual(status.json()["data"]["node_id"], "node-b")
        self.assertEqual(status.json()["data"]["remote"]["local_task_id"], receipt["local_task_id"])
        stop = await self.clients[1].post("/api/v1/tasks/" + receipt["task_id"] + "/stop", json={}, headers={"Idempotency-Key": "stop"})
        self.assertEqual(stop.status_code, 200)
        self.scheduler.tick()
        self.assertEqual(self.store.get(receipt["task_id"])["status"], "stopped")

    async def test_cluster_advertises_remote_workflows_but_never_falls_back_to_local(self):
        response = await self.clients[0].get("/api/v1/openapi.json")
        self.assertEqual(response.status_code, 200, response.text)
        self.assertTrue(any("/workflows" in path for path in response.json()["paths"]))
        denied = await self.clients[0].post("/api/v1/workflows", json={},
                                          headers={"Idempotency-Key": "no-local-fallback"})
        self.assertEqual(denied.status_code, 400)
        async with self.sdk() as session:
            denied = await session.call_tool("ato_workflow_submit", {"repo": "repo", "spec": {}, "request_id": "no-local-fallback"})
            self.assertTrue(denied.is_error)
        self.assertEqual(self.launches, [])

    async def test_workflow_rest_submit_mcp_replay_and_status_evidence_are_connected(self):
        from test_workflows import contract
        spec = {"schema_version": 1, "repo": "repo", "base_ref": self.base, "max_parallel": 2,
                "integration_node_id": "node-a", "final_node_id": "node-b", "parent": contract("parent"),
                "nodes": [{"id": "a", "depends_on": [], "node_id": "node-a", "worker_contract": contract("a")},
                          {"id": "b", "depends_on": ["a"], "node_id": "node-b", "worker_contract": contract("b")}]}
        args = {"repo": "repo", "spec": spec}
        response = await self.clients[0].post("/api/v1/workflows", json=args, headers={"Idempotency-Key": "dag-sdk"})
        self.assertEqual(response.status_code, 202, response.text)
        receipt = response.json()["data"]
        async with self.sdk() as session:
            replay = await session.call_tool("ato_workflow_submit", {**args, "request_id": "dag-sdk"})
            self.assertEqual(replay.structured_content["data"], receipt)
            ev = await session.call_tool("ato_workflow_evidence", {"workflow_id": receipt["workflow_id"], "node_id": "b"})
            self.assertEqual(ev.structured_content["data"]["execution_node_id"], "node-b")
        response = await self.clients[1].get("/api/v1/workflows/" + receipt["workflow_id"])
        self.assertEqual(response.json()["data"]["workflow_id"], receipt["workflow_id"])
        stopped = await self.clients[0].post("/api/v1/workflows/" + receipt["workflow_id"] + "/stop",
            json={}, headers={"Idempotency-Key": "dag-stop"})
        self.assertEqual(stopped.status_code, 202, stopped.text)
        self.assertEqual(self.launches, [])

    async def test_request_size_paths_and_node_peer_credential_boundary(self):
        too_large = await self.clients[0].post("/api/v1/tasks", content=b"x" * (self.cfg.max_body_bytes + 1),
                                             headers={"Content-Type": "application/json"})
        self.assertEqual(too_large.status_code, 413)
        unknown = await self.clients[0].post("/api/v1/validate", json={"repo": "/etc", "node": "node-a", "spec": self.spec()})
        self.assertEqual(unknown.status_code, 404)
        app = node_app(self.nodes["node-a"])
        async with httpx2.AsyncClient(transport=httpx2.ASGITransport(app=app), base_url="http://testserver") as node:
            message = {"protocol": 1, "cluster_id": "synthetic", "node_id": "node-a", "operation": "health", "arguments": {}}
            denied = await node.post("/node/v1/rpc", json=message, headers={"Authorization": "Bearer " + os.environ["ATO_SERVER_TOKEN_BOT"]})
            self.assertEqual(denied.status_code, 401)
            allowed = await node.post("/node/v1/rpc", json=message, headers={"Authorization": "Bearer " + os.environ["ATO_CLUSTER_NODE_A"]})
            self.assertTrue(allowed.json()["ok"], allowed.text)
            wrong = await node.post("/node/v1/rpc", json={**message, "node_id": "node-b"},
                                    headers={"Authorization": "Bearer " + os.environ["ATO_CLUSTER_NODE_A"]})
            self.assertEqual(wrong.json()["error"]["code"], "NODE_IDENTITY_MISMATCH")
            for secret in (os.environ["ATO_CLUSTER_NODE_A"], os.environ["ATO_SERVER_TOKEN_BOT"]):
                self.assertNotIn(secret, wrong.text + allowed.text + denied.text)
