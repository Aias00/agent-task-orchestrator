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
            self.assertFalse(any(name.startswith("ato_workflow_") for name in listing))
            replay = await session.call_tool("ato_submit", {**args, "request_id": "cross-entry"})
            self.assertEqual(replay.structured_content["data"], receipt)
        self.scheduler.tick()
        status = await self.clients[1].get("/api/v1/tasks/" + receipt["task_id"])
        self.assertEqual(status.json()["data"]["node_id"], "node-b")
        self.assertEqual(status.json()["data"]["remote"]["local_task_id"], receipt["local_task_id"])
        stop = await self.clients[1].post("/api/v1/tasks/" + receipt["task_id"] + "/stop", json={}, headers={"Idempotency-Key": "stop"})
        self.assertEqual(stop.status_code, 202)
        self.scheduler.tick()
        self.assertEqual(self.store.get(receipt["task_id"])["status"], "stopped")

    async def test_standalone_trace_parameters_reach_node_through_cluster_cli_rest_and_mcp(self):
        from test_execution_and_cli import run_cli

        receipt = self.submit()
        self.scheduler.tick()
        tid, local_id = receipt["task_id"], receipt["local_task_id"]
        store = self.nodes["node-a"].local
        lower = store.list_events(local_id)[-1]["id"]
        for index in range(207):
            store.append_event(local_id, "fixture", {"index": index})
        legacy = self.call("trace", {"task_id": tid})["data"]
        self.assertEqual(set(legacy), {"task_id", "events"})
        self.assertEqual(len(legacy["events"]), 200)
        params = {"cursor": lower, "limit": 2}
        response = await self.clients[0].get(f"/api/v1/tasks/{tid}/evidence",
                                             params={**params, "section": "trace"})
        self.assertEqual(response.status_code, 200, response.text)
        expected = response.json()
        events = expected["data"]["events"]
        self.assertEqual([event["detail"]["index"] for event in events], [0, 1])
        self.assertEqual(expected["data"]["next_cursor"], events[-1]["id"])
        self.assertEqual(expected["data"]["task_id"], tid)
        direct = await self.clients[1].get(f"/api/v1/tasks/{tid}/trace", params=params)
        self.assertEqual(direct.json(), expected)
        async with self.sdk() as session:
            for name, args in (("ato_evidence", {**params, "section": "trace"}), ("ato_trace", params)):
                result = await session.call_tool(name, {"task_id": tid, **args})
                self.assertEqual(result.structured_content, expected)
        for operation, args in (("trace", params), ("evidence", {**params, "section": "trace"})):
            self.assertEqual(self.transport.call("node-a", "evidence",
                {"task_id": tid, "operation": operation, "arguments": args}), expected["data"])
        with patch("ato.cluster.service.NodeClient", return_value=self.transport):
            flags = ["--config", str(self.config_path), "--task-id", tid, "--cursor", str(lower), "--limit", "2"]
            for op, section in (("trace", []), ("evidence", ["--section", "trace"])):
                code, result = run_cli(["cluster", op, *flags, *section], store=None)
                self.assertEqual(code, 0, result)
                self.assertEqual(result, expected)
        denied = self.call("trace", {"task_id": tid, **params}, principal=self.cfg.principals["reader"])
        self.assertEqual(denied["error"]["code"], "NOT_FOUND")

    async def test_retired_cluster_surfaces_and_missing_placement_are_rejected(self):
        response = await self.clients[0].get("/api/v1/openapi.json")
        self.assertEqual(response.status_code, 200, response.text)
        self.assertFalse(any("/workflows" in path for path in response.json()["paths"]))
        retired = await self.clients[0].post("/api/v1/workflows", json={},
                                            headers={"Idempotency-Key": "removed"})
        self.assertEqual(retired.status_code, 404)
        args = {"repo": "repo", "spec": {**self.spec(), "children": [], "max_parallel": 1}}
        denied = await self.clients[0].post("/api/v1/tasks", json=args,
                                          headers={"Idempotency-Key": "no-local-fallback"})
        self.assertEqual(denied.status_code, 400)
        async with self.sdk() as session:
            denied = await session.call_tool("ato_workflow_submit", {**args, "request_id": "removed"})
            self.assertTrue(denied.is_error)
        self.assertEqual(self.launches, [])

    async def test_parent_rest_submit_mcp_replay_and_status_evidence_are_connected(self):
        from test_workflows import contract
        spec = {"schema_version": 1, "repo": "repo", "base_ref": self.base, "max_parallel": 2,
                "integration_node_id": "node-a", "final_node_id": "node-b", "worker_contract": contract("parent"),
                "children": [
                    {"child_key": "a", "depends_on": [], "execution_node_id": "node-a", "worker_contract": contract("a")},
                    {"child_key": "b", "depends_on": ["a"], "execution_node_id": "node-b",
                     "worker_contract": contract("b")}]}
        args = {"repo": "repo", "spec": spec}
        response = await self.clients[0].post("/api/v1/tasks", json=args, headers={"Idempotency-Key": "dag-sdk"})
        self.assertEqual(response.status_code, 202, response.text)
        receipt = response.json()["data"]
        parent_id = receipt["task_id"]
        child = next(entry for entry in receipt["children"] if entry["child_key"] == "b")
        async with self.sdk() as session:
            replay = await session.call_tool("ato_submit", {**args, "request_id": "dag-sdk"})
            self.assertEqual(replay.structured_content["data"], receipt)
            evidence = await session.call_tool("ato_evidence", {"task_id": child["task_id"]})
            self.assertEqual(evidence.structured_content["data"]["execution_node_id"], "node-b")
        response = await self.clients[1].get("/api/v1/tasks/" + parent_id)
        self.assertEqual(response.json()["data"]["task_id"], parent_id)
        selected = await self.clients[1].get("/api/v1/tasks", params={"parent_task_id": parent_id, "limit": 1})
        self.assertEqual(selected.json()["data"]["tasks"][0]["parent_task_id"], parent_id)
        stopped = await self.clients[0].post("/api/v1/tasks/" + parent_id + "/stop",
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
