"""Verify the controlled benchmark's lightweight readiness predicate."""
import copy
import importlib.util
from pathlib import Path
import unittest

SPEC = importlib.util.spec_from_file_location(
    "controlled", Path(__file__).with_name("094-json-decode-controlled.py"))
controlled = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(controlled)


class FollowerReadinessTests(unittest.TestCase):
    def setUp(self):
        self.file = Path("/tmp/fixture.log")
        self.good = {"sources": [{
            "path": str(self.file), "state": "following", "lag": 0,
            "generations": [{"state": "active", "offset": 99, "size": 99}]
        }]}

    def test_exact_checkpoint(self):
        self.assertTrue(controlled.follower_complete(self.good, self.file, 99))

    def test_initial_snapshot_and_partial_checkpoint(self):
        for offset, size in [(0, 0), (42, 99), (100, 100)]:
            bad = copy.deepcopy(self.good)
            generation = bad["sources"][0]["generations"][0]
            generation["offset"], generation["size"] = offset, size
            self.assertFalse(controlled.follower_complete(bad, self.file, 99))

    def test_wrong_source_or_lag(self):
        for key, value in [("path", "/tmp/wrong.log"), ("lag", 1),
                           ("state", "retrying"), ("generations", [])]:
            bad = copy.deepcopy(self.good)
            bad["sources"][0][key] = value
            self.assertFalse(controlled.follower_complete(bad, self.file, 99))
        self.assertFalse(controlled.follower_complete({"sources": []}, self.file, 99))

    def test_restart_requires_appended_offset(self):
        self.assertFalse(controlled.follower_complete(self.good, self.file, 123))


if __name__ == "__main__":
    unittest.main()
