"""Optional real transport tests with mocked workflow driver; never a real provider."""
from contextlib import asynccontextmanager
import unittest
from unittest.mock import patch

import httpx2
from mcp import ClientSession
from mcp.client.streamable_http import streamable_http_client

from ato import executor
from ato.adapters.base import WorkerResult
from ato.server.http import create_app
from ato.server.service import MCP_OPERATIONS
from ato.spec import new_id, result_envelope
from ato.workflows import runner
from ato.workflows.engine import Engine
from ato.workflows.spec import FINAL
from server_fixtures import BOT_TOKEN, HUMAN_TOKEN, ServerFixture
from test_http_mcp import lifespan
from test_workflows import specification


synthetic_execute_run = executor.execute_run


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

    async def test_async_standalone_stop_and_boundary_error_headers(self):
        task_id = new_id("task")
        result = result_envelope(data={"task_id": task_id, "role": "standalone", "backend": "cluster",
                                       "parent_task_id": None, "dispatch": "pending"})
        with patch.object(self.service, "call", return_value=result):
            response = await self.client.post("/api/v1/tasks/" + task_id + "/stop", json={},
                                              headers={"Idempotency-Key": "cluster-stop"})
        self.assertEqual(response.status_code, 202)
        rejected = await self.client.get("/health", headers={"Host": "untrusted.invalid"})
        self.assertEqual(rejected.status_code, 403)
        self.assertEqual(rejected.headers["X-Content-Type-Options"], "nosniff")

    async def test_http_submit_mcp_replay_and_evidence(self):
        args = {"repo": "demo", "spec": specification("demo")}
        response = await self.client.post("/api/v1/tasks", json=args, headers={"Idempotency-Key": "wf"})
        self.assertEqual(response.status_code, 202)
        identity = response.json()["data"]["task_id"]
        child = response.json()["data"]["children"][0]["task_id"]
        async with self.sdk() as session:
            listing = {t.name: t for t in (await session.list_tools()).tools}
            self.assertEqual(listing["ato_submit"].input_schema, MCP_OPERATIONS["submit"][1])
            self.assertNotIn("ato_accept", listing)
            self.assertFalse(any(name.startswith("ato_workflow_") for name in listing))
            removed = await session.call_tool("ato_workflow_status", {"workflow_id": identity})
            self.assertTrue(removed.is_error)
            replay = await session.call_tool("ato_submit", {**args, "request_id": "wf"})
            self.assertEqual(replay.structured_content["data"]["task_id"], identity)
            evidence = await session.call_tool("ato_evidence", {"task_id": child, "section": "spec"})
            self.assertFalse(evidence.is_error)
        state = await self.client.get(f"/api/v1/tasks/{identity}")
        self.assertEqual(state.status_code, 200)
        self.assertEqual(state.json()["data"]["status"], "queued")
        async with self.sdk(HUMAN_TOKEN) as session:
            names = {t.name for t in (await session.list_tools()).tools}
            self.assertIn("ato_accept", names)
            self.assertNotIn("ato_submit", names)
        self.assertEqual(self.store.list_tasks(), [])

    async def test_invalid_graph_and_duplicate_authoritative_ids_rejected(self):
        spec = specification("demo"); spec["children"][0]["depends_on"] = ["join"]
        result = await self.client.post("/api/v1/tasks", json={"repo": "demo", "spec": spec},
                                        headers={"Idempotency-Key": "bad"})
        self.assertEqual(result.status_code, 400)
        retired_id = "workflow-" + "0" * 32
        result = await self.client.get("/api/v1/tasks/" + retired_id)
        self.assertEqual(result.status_code, 400)
        result = await self.client.get("/api/v1/workflows/" + retired_id)
        self.assertEqual(result.status_code, 404)
        result = await self.client.post("/api/v1/tasks/" + "task-" + "0" * 32 + "/stop",
            json={"task_id": "task-" + "0" * 32}, headers={"Idempotency-Key": "duplicate"})
        self.assertEqual(result.status_code, 400)
        self.driver.assert_not_called()

    async def test_child_and_final_trace_selectors_forward_pagination_through_rest_and_mcp(self):
        response = await self.client.post("/api/v1/tasks",
            json={"repo": "demo", "spec": specification("demo")}, headers={"Idempotency-Key": "trace-dag"})
        self.assertEqual(response.status_code, 202, response.text)
        receipt = response.json()["data"]
        parent = receipt["task_id"]
        engine = Engine(self.store)
        with patch.object(engine.backend, "launch"), patch.object(executor, "execute_run", new=synthetic_execute_run):
            for _ in range(15):
                view = engine.tick(parent)
                for name, node in view["nodes"].items():
                    if node["state"] == "launching":
                        def worker(request, member=name):
                            (request.worktree / (member + ".txt")).write_text(member)
                            return WorkerResult("completed", "Trace fixture")

                        runner.run(self.store, parent, name, node["run_id"], worker_runner=worker)
                if view["status"] == "completed":
                    break
        self.assertEqual(view["status"], "completed")

        async with self.sdk() as session:
            for name in ("a", FINAL):
                task_id = view["nodes"][name]["task_id"]
                lower = self.store.list_events(task_id)[-1]["id"]
                for index in range(3):
                    self.store.append_event(task_id, "fixture", {"index": index})
                params = {"cursor": lower, "limit": 1}
                if name != FINAL:
                    params["child_task_id"] = task_id
                response = await self.client.get(f"/api/v1/tasks/{parent}/evidence", params={"section": "trace", **params})
                self.assertEqual(response.status_code, 200, response.text)
                data = response.json()["data"]
                self.assertEqual((data["task_id"], data["child_key"]), (task_id, name))
                self.assertEqual([event["detail"] for event in data["events"]], [{"index": 0}])
                self.assertEqual(data["next_cursor"], data["events"][0]["id"])
                direct = await session.call_tool("ato_trace", {"task_id": task_id, "cursor": lower, "limit": 1})
                self.assertEqual(direct.structured_content["data"], data)
