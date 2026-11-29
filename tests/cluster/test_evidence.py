"""Evidence, human authority and complete artifact integrity against synthetic repositories."""
import base64
import json
from pathlib import Path
import unittest
from unittest.mock import patch

from fixtures import ClusterFixture
from ato import inbox
from ato.spec import canonical_json, sha256_bytes
from ato.worktree import git_run, git_text, tree_fingerprint


class EvidenceTests(ClusterFixture, unittest.TestCase):
    def test_complete_patch_includes_binary_and_untracked_without_changing_index(self):
        receipt = self.submit()
        self.scheduler.tick()
        local_store = self.nodes["node-a"].local
        local = local_store.get_task(receipt["local_task_id"])
        root = Path(local["worktree_path"])
        old_product = "product-" + tree_fingerprint(root)
        local_store.update_task(local["id"], product={"product_id": old_product},
                                acceptance={"disposition": "accepted", "product_id": old_product, "criteria": ["manual"]})
        (root / "app.py").write_text("# changed\n")
        (root / "binary.bin").write_bytes(bytes(range(256)) * 20)
        (root / "extra.txt").write_text("untracked fixture\n")
        before = git_text(root, "write-tree")
        result = self.call("artifact", {"task_id": receipt["task_id"]})
        self.assertTrue(result["ok"], result)
        info = result["data"]
        self.assertEqual(git_text(root, "write-tree"), before)
        self.assertFalse(info["manifest"]["recorded_product_matches"])
        self.assertEqual(info["manifest"]["acceptance"]["disposition"], "not_recorded")
        self.assertEqual(sha256_bytes(canonical_json(info["manifest"])), info["artifact_id"])
        chunks, offset = [], 0
        while offset is not None:
            chunk = self.call("artifact_read", {"task_id": receipt["task_id"], "artifact_id": info["artifact_id"], "offset": offset})
            self.assertTrue(chunk["ok"], chunk)
            data = base64.b64decode(chunk["data"]["data_base64"], validate=True)
            self.assertEqual(sha256_bytes(data), chunk["data"]["chunk_sha256"])
            chunks.append(data)
            offset = chunk["data"]["next_offset"]
        patch_data = b"".join(chunks)
        self.assertEqual(sha256_bytes(patch_data), info["manifest"]["patch_sha256"])
        self.assertIn(b"GIT binary patch", patch_data)
        self.assertIn(b"extra.txt", patch_data)
        # Apply only to the second synthetic repository at the exact baseline.
        git_run(self.repo_b, "apply", "--index", "--binary", "-", input_data=patch_data)
        self.assertEqual(git_text(self.repo_b, "write-tree"), info["manifest"]["target_tree"])
        self.assertEqual((self.repo_b / "binary.bin").read_bytes(), (root / "binary.bin").read_bytes())
        artifact_dir = self.nodes["node-a"].artifacts.directory / receipt["task_id"]
        (artifact_dir / (info["artifact_id"] + ".patch")).write_bytes(b"tampered")
        bad = self.call("artifact_read", {"task_id": receipt["task_id"], "artifact_id": info["artifact_id"]})
        self.assertEqual(bad["error"]["code"], "INVALID_EVIDENCE")

    def test_artifact_path_and_cross_task_reads_are_refused(self):
        one = self.submit()
        self.scheduler.tick()
        exported = self.call("artifact", {"task_id": one["task_id"]})["data"]
        two = self.submit("two")
        self.scheduler.tick()
        bad = self.call("artifact_read", {"task_id": two["task_id"], "artifact_id": exported["artifact_id"]})
        self.assertFalse(bad["ok"])
        bad = self.call("artifact_read", {"task_id": one["task_id"], "artifact_id": "../node-journal.db"})
        self.assertEqual(bad["error"]["code"], "USAGE")
        bad = self.call("artifact", {"task_id": one["task_id"]}, principal=self.cfg.principals["reader"])
        self.assertEqual(bad["error"]["code"], "NOT_FOUND")

    def test_human_answer_survives_receipt_loss_and_controller_cannot_answer(self):
        receipt = self.submit()
        self.scheduler.tick()
        store = self.nodes["node-a"].local
        q = inbox.ask_question(store, receipt["local_task_id"], kind="decision", question="Synthetic choice?",
                               reason="Fixture", continuation="resume")
        args = {"task_id": receipt["task_id"], "question_id": q["id"], "answer": "synthetic answer", "request_id": "human-answer"}
        denied = self.call("answer", args)
        self.assertEqual(denied["error"]["code"], "FORBIDDEN")
        admitted = self.call("answer", args, principal=self.human)
        self.assertTrue(admitted["ok"], admitted)
        self.transport.fail_after = "apply"
        self.scheduler.tick()
        self.transport.fail_after = None
        self.assertEqual(self.call("answer", args, principal=self.human, origin="mcp"), admitted)
        self.assertEqual(store.get_question(q["id"])["answer"], "synthetic answer")
        self.assertEqual(len(self.launches), 1)

    def test_human_acceptance_pins_product_and_cannot_be_recorded_by_controller(self):
        receipt = self.submit()
        self.scheduler.tick()
        store = self.nodes["node-a"].local
        store.update_task(receipt["local_task_id"], status="completed", reason=None,
                          product={"product_id": "product-synthetic", "base": self.base})
        args = {"task_id": receipt["task_id"], "request_id": "accept", "evidence": "Synthetic explicit acceptance"}
        self.assertEqual(self.call("accept", args)["error"]["code"], "FORBIDDEN")
        result = self.call("accept", args, principal=self.human)
        self.assertTrue(result["ok"], result)
        self.scheduler.tick()
        acceptance = store.get_task(receipt["local_task_id"])["acceptance"]
        self.assertEqual(acceptance["product_id"], "product-synthetic")
        self.assertEqual(acceptance["attachment_sha256"], sha256_bytes(args["evidence"].encode()))

    def test_panel_legacy_value_is_optional_over_cluster(self):
        spec = self.spec()
        spec["reviewer"] = {"members": [{"id": "a", "agent": {"kind": "codex"}, "timeout_seconds": 60},
                                         {"id": "b", "agent": {"kind": "codex"}}]}
        args = {"node": "node-a", "repo": "repo", "spec": spec}
        partial = self.call("validate", args, origin="mcp")
        self.assertTrue(partial["ok"], partial)
        self.assertNotIn("timeout_seconds", partial["data"]["reviewer"]["members"][1])
        self.assertIsNone(partial["data"]["execution_deadline"])
        spec["reviewer"]["members"][1]["timeout_seconds"] = 75
        good = self.call("validate", args, origin="mcp")
        self.assertTrue(good["ok"], good)
        self.assertEqual([m["timeout_seconds"] for m in good["data"]["reviewer"]["members"]], [60, 75])

    def test_oversized_export_fails_without_publishing_a_truncated_manifest(self):
        receipt = self.submit()
        self.scheduler.tick()
        local = self.nodes["node-a"].local.get_task(receipt["local_task_id"])
        (Path(local["worktree_path"]) / "app.py").write_text("# changed synthetic content\n" * 30)
        with patch("ato.cluster.artifacts.MAX_ARTIFACT", 32):
            result = self.call("artifact", {"task_id": receipt["task_id"]})
        self.assertEqual(result["error"]["code"], "ARTIFACT_TOO_LARGE")
        folder = self.nodes["node-a"].artifacts.directory / receipt["task_id"]
        self.assertFalse(folder.exists())
