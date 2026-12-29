"""Offline tests for the disposable kind worker bootstrap sequence."""
import importlib.util
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

NO_CONFIG = ('[ERROR SystemVerification]: failed to parse kernel config: unable to load kernel module: '
             '"configs", output: "modprobe: FATAL: Module configs not found in directory /lib/modules/7.0-aws"\n')


class WorkerJoin(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = Path(__file__).with_name("kind-worker-lifecycle.py")
        spec = importlib.util.spec_from_file_location("worker_lifecycle", path)
        self.worker = importlib.util.module_from_spec(spec)
        with (patch.object(sys, "path", [str(path.parent), *sys.path]),
              patch("sys.argv", [str(path), "--context", "kind-test", "--tenant", "one=a",
                                 "--tenant", "two=b", "--artifacts", str(Path(tmp.name) / "results")])):
            spec.loader.exec_module(self.worker)
        self.docker = self.enter_mock(self.worker, "docker")
        self.docker.return_value = "kubeadm join host:6443 --token test.secret"
        self.run_join = self.enter_mock(subprocess, "run")
        self.kube = self.enter_mock(self.worker, "kube")
        self.wait = self.enter_mock(self.worker.review, "wait_for")

    def enter_mock(self, obj, name):
        mock = patch.object(obj, name)
        self.addCleanup(mock.stop)
        return mock.start()

    def test_registration_must_precede_readiness(self):
        self.run_join.return_value = subprocess.CompletedProcess([], 0, "joined", "")
        self.worker.join_worker()
        node = f"node/{self.worker.joined}"
        self.assertEqual(self.kube.call_args_list[0].args[2:4], ("--for=create", node))
        self.assertEqual(self.kube.call_args_list[1].args[2:4], ("--for=condition=Ready", node))
        self.assertIn("app=daemon", self.kube.call_args_list[2].args)
        self.assertEqual(self.wait.call_count, 2)

    def test_timeout_keeps_diagnostics_and_revokes_token(self):
        self.run_join.side_effect = subprocess.TimeoutExpired(
            ["docker"], 200, output=b"bootstrap test.secret", stderr=b" timed out")
        with self.assertRaisesRegex(RuntimeError, "timed out"):
            self.worker.join_worker()
        output = (self.worker.artifacts / "kubeadm-join.log").read_text()
        self.assertEqual(output, "bootstrap [redacted] timed out")
        self.assertEqual(self.docker.call_args.args[-3:], ("token", "delete", "test"))
        self.kube.assert_not_called()

    def test_only_retry_an_unavailable_kernel_config(self):
        self.run_join.side_effect = [subprocess.CompletedProcess([], 1, "test.secret", NO_CONFIG),
                                     subprocess.CompletedProcess([], 0, "joined", "")]
        self.worker.join_worker()
        first, retry = self.run_join.call_args_list
        self.assertNotIn("--ignore-preflight-errors", first.kwargs["input"])
        self.assertIn("--ignore-preflight-errors=SystemVerification", retry.kwargs["input"])
        output = (self.worker.artifacts / "kubeadm-join.log").read_text()
        self.assertEqual(output, "[redacted]" + NO_CONFIG + "joined")
        self.assertEqual(self.docker.call_args.args[-3:], ("token", "delete", "test"))

    def test_other_preflight_errors_are_fatal(self):
        for error in (NO_CONFIG + "[ERROR Port-10250]: in use", "[ERROR SystemVerification]: missing cgroup"):
            self.run_join.reset_mock()
            self.run_join.return_value = subprocess.CompletedProcess([], 1, "", error)
            with self.assertRaisesRegex(RuntimeError, "join failed"):
                self.worker.join_worker()
            self.run_join.assert_called_once()
            self.kube.assert_not_called()


if __name__ == "__main__":
    unittest.main()
