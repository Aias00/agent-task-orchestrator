import os
from pathlib import Path
import unittest
from unittest.mock import patch

from internal.testfixture.postgres import check_ipc as ipc


class PostgresFixtureCleanupTests(unittest.TestCase):
    def setUp(self):
        self.row = (991, 321, os.getuid(), 0)
        self.state = {"before": [1], "inode_key": 991, "witness": [17, 991, 321]}

    def test_only_remove_verified_new_segment(self):
        # A pre-existing segment can even have the same key as the new one.
        other = {1: self.row, 9: (992, 600, os.getuid(), 0)}
        inventory = [{**other, 17: self.row}, {**other, 17: self.row}, other]
        with patch.object(ipc, "segments", side_effect=inventory), patch.object(ipc, "creator_gone", return_value=True), \
                patch.object(ipc.subprocess, "run") as remove:
            ipc.finish(Path("/fixture/db"), self.state)
            remove.assert_called_once_with(["/usr/bin/ipcrm", "-m", "17"], check=True)

    def test_keep_ambiguous_segment_and_report(self):
        with patch.object(ipc, "segments", return_value={17: self.row}), patch.object(ipc.subprocess, "run") as remove:
            with self.assertRaisesRegex(RuntimeError, "shmid=17"):
                ipc.finish(Path("/fixture/db"), {**self.state, "witness": None})
            remove.assert_not_called()

    def test_recheck_creator_before_removal(self):
        with patch.object(ipc, "segments", return_value={17: self.row}), \
                patch.object(ipc, "creator_gone", side_effect=[True, False]), patch.object(ipc.subprocess, "run") as remove:
            with self.assertRaisesRegex(RuntimeError, "changed during cleanup"):
                ipc.finish(Path("/fixture/db"), self.state)
            remove.assert_not_called()
