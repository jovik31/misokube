"""Guard the narrow scope of the disposable Helm rollback rehearsal."""

import importlib.util
import json
import unittest
from pathlib import Path

SPEC = importlib.util.spec_from_file_location("rollout", Path(__file__).with_name("kind-orchestrator-rollout.py"))
rollout = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(rollout)


class TransitionTest(unittest.TestCase):
    def test_only_the_orchestrator_digest_may_change(self):
        old = "lab/orchestrator@sha256:" + "a" * 64
        new = "lab/orchestrator@sha256:" + "b" * 64
        spec = {"containers": [{"name": "orchestrator", "image": old}]}
        initial = json.dumps({"kind": "Deployment", "metadata": {"namespace": rollout.PLATFORM, "name": "orchestrator"},
                              "spec": {"template": {"spec": spec}, "replicas": 2}})
        candidate = initial.replace(old, new)
        rollout.check_transition(initial, candidate, old, new)
        for other in (initial, candidate.replace('"replicas": 2', '"replicas": 1'),
                      candidate + "\n---\n" + candidate, candidate + "\n---\nkind: Secret\nmetadata: {name: other}"):
            with self.assertRaises(ValueError):
                rollout.check_transition(initial, other, old, new)
        for ref in (old, "lab/orchestrator:latest", old.replace("lab", "other")):
            with self.assertRaises(ValueError):
                rollout.check_transition(initial, initial.replace(old, ref), old, ref)


if __name__ == "__main__":
    unittest.main()
