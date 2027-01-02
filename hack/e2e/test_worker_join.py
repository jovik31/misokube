"""Offline tests for the disposable kind worker bootstrap sequence."""
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

with patch.object(sys, "path", [str(Path(__file__).parent), *sys.path]):
    from test_service_status import status_fixture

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

    def test_native_mode_requires_a_matching_daemonset_before_join(self):
        with patch.dict(os.environ, MISOKUBE_KUBE_PROXY_MODE="none"), \
                patch.object(self.worker.review, "registered_workers", return_value=[]), \
                self.assertRaisesRegex(RuntimeError, "proxy-free NodeAgent"):
            self.worker.run()
        self.docker.assert_not_called()

    def test_native_worker_grants_and_optional_loopback_metrics(self):
        node = self.worker.joined
        pods = {"client-3": {"ip": "10.244.3.8"}, "backend-3-0": {"ip": "10.244.3.9"}}
        added = {"one": {"pods": pods}}
        self.kube.return_value = ""
        self.enter_mock(self.worker, "host_json").side_effect = lambda *a: {
            "spec": {"clusterIP": "10.96.0.1" if a[2] == "kubernetes" else "10.96.0.10"}}
        status = self.enter_mock(self.worker.review, "bpf_status")
        status.return_value = status_fixture(sources=[p["ip"] for p in pods.values()])
        execute = self.enter_mock(self.worker.review, "daemon_exec")
        self.wait.side_effect = lambda description, check: self.assertTrue(check(), description)
        with patch.dict(os.environ, MISOKUBE_SERVICE_METRICS_PORT="0"):
            execute.return_value = "0"
            self.worker.check_native_worker(added)
            execute.assert_called_once()
            self.wait.assert_not_called()
        with patch.dict(os.environ, MISOKUBE_SERVICE_METRICS_PORT="9965"):
            with self.assertRaisesRegex(RuntimeError, "expected 9965"):
                self.worker.check_native_worker(added)
            execute.side_effect = ["9965", "\n".join((
                f'misokube_service_lease_active{{node="{node}"}} 1',
                f'misokube_service_collection_success{{collector="stats",node="{node}"}} 1',
                f'misokube_service_collection_success{{collector="maps",node="{node}"}} 1'))]
            self.worker.check_native_worker(added)
            self.assertEqual(execute.call_args.args[-1], "http://127.0.0.1:9965/metrics")
            evidence = json.loads((self.worker.artifacts / "joined-ebpf.json").read_text())
            self.assertEqual((evidence["mapID"], evidence["metricsPort"]), (23, 9965))
            status.return_value["sources"].pop()
            with self.assertRaisesRegex(RuntimeError, "source grants"):
                self.worker.check_native_worker(added)
        self.kube.return_value = "daemonset.apps/kube-proxy"
        with self.assertRaisesRegex(RuntimeError, "kube-proxy workload"):
            self.worker.check_native_worker(added)

    def test_replacement_requires_both_protocols_to_the_current_backend(self):
        client = {"worker": "worker", "ip": "10.244.1.5"}
        endpoint = {"vip": "10.96.0.4", "address": "10.244.2.4"}
        flow = {"client": "10.244.1.5:5123", "frontend": "10.96.0.4:8080", "generation": 9,
                "backend": "10.244.2.4:18080", "protocol": "udp"}
        old = {**flow, "backend": "10.244.4.4:18080"}
        status = self.enter_mock(self.worker.review, "bpf_status")
        for change in (old, {"generation": 8}, {"client": "10.244.1.51:5123"}, {"frontend": "10.96.0.5:8080"}):
            status.return_value = status_fixture(flows=[{**flow, "protocol": "tcp"}, {**flow, **change}])
            with self.subTest(change=change), self.assertRaises(LookupError):
                self.worker.moving_generation(client, endpoint)
        status.return_value = status_fixture(flows=[old, {**flow, "protocol": "tcp"}, flow])
        self.assertEqual(self.worker.moving_generation(client, endpoint), 9)

    def test_only_native_abrupt_loss_adds_a_fresh_replacement(self):
        lab = self.worker
        self.enter_mock(lab.review, "registered_workers").return_value = ["a", "b", "c"]
        self.enter_mock(lab, "host_json").return_value = {"spec": {"zones": 3}}
        self.enter_mock(lab, "check_assignment")
        managed = self.enter_mock(lab, "disposable_worker")
        self.enter_mock(lab.scale, "create_fixtures")
        self.enter_mock(lab.scale, "wait_for_inventory")
        self.enter_mock(lab, "measure_stage")
        self.enter_mock(lab, "lifecycle").return_value = ({"node": lab.joined}, {})
        replace = self.enter_mock(lab, "replace_worker")
        for proxy, mode in (("none", "abrupt"), ("none", "graceful"), ("nftables", "abrupt"), ("iptables", "abrupt")):
            with self.subTest(proxy=proxy, mode=mode), patch.dict(os.environ, MISOKUBE_KUBE_PROXY_MODE=proxy):
                lab.review.BPF_SERVICES = proxy == "none"
                lab.args.mode = mode
                replace.reset_mock()
                managed.reset_mock()
                lab.run()
                managed.return_value.__exit__.assert_called_once()
                self.assertEqual(replace.called, proxy == "none" and mode == "abrupt")

    def test_native_replacement_repeats_matrix_and_restores_three_workers(self):
        lab = self.worker
        lab.review.BPF_SERVICES = True
        original = ["a", "b", "c"]
        worker = f"{lab.cluster}-replacement-{lab.test_id}"
        previous = {"node": lab.joined, "uid": "lost"}
        node = {"metadata": {"uid": "new"}, "spec": {"podCIDR": "10.244.5.0/24"},
                "status": {"addresses": [{"type": "InternalIP", "address": "172.18.0.5"}]}}
        self.enter_mock(lab, "host_json").return_value = node
        self.enter_mock(lab, "disposable_worker")
        join = self.enter_mock(lab, "join_worker")
        self.enter_mock(lab.review, "apply")
        self.wait.side_effect = lambda reason, check: check()
        self.enter_mock(lab, "peers").return_value = {"a": {}}
        zones = self.enter_mock(lab, "set_zones")
        zones.side_effect = lambda workers: dict(assignedNodes=workers)
        native = self.enter_mock(lab, "check_native_worker")
        inventory = self.enter_mock(lab.scale, "wait_for_inventory")
        matrix = self.enter_mock(lab.scale, "run_matrix")

        def fixtures(tag):
            return {tenant: {"pods": {name: {"uid": tag + name, "ip": f"10.244.5.{index}"}
                                      for index, name in enumerate(("client-3", "backend-3-0"), start=1)},
                             "services": {"backend-3-0": {"uid": tag + "svc", "vip": "10.96.0.4"}}}
                    for tenant in lab.tenants}

        replacement = fixtures("new")
        expected = {tenant: {lab.scale.FANOUT: []} for tenant in lab.tenants}
        inventory.side_effect = [replacement, {}]
        lab.replace_worker(original, expected, [], previous, fixtures("old"))
        join.assert_called_once_with(worker)
        self.assertEqual([c.args[0] for c in zones.call_args_list], [[*original, worker], original])
        matrix.assert_called_once_with(lab.artifacts, "replacement", replacement, {})
        native.assert_called_once_with(replacement, worker, "replacement")
        self.assertEqual(inventory.call_args.args[1], original)
        self.assertEqual(set(inventory.call_args.args[3]), set(lab.tenants))
        self.assertEqual(expected, {tenant: {lab.scale.FANOUT: []} for tenant in lab.tenants})
        self.assertEqual(self.kube.call_args.args[:3], ("host", "drain", worker))
        self.assertEqual(json.loads((lab.artifacts / "replacement-node.json").read_text())["uid"], "new")
        self.assertEqual(json.loads((lab.artifacts / "final-assignments.json").read_text())["assignedNodes"], original)
        for stale in (dict(previous, node=worker), dict(previous, uid="new")):
            with self.assertRaisesRegex(RuntimeError, "fresh node name and UID"):
                lab.replace_worker(original, expected, [], stale, fixtures("old"))
        inventory.side_effect = [replacement]
        with self.assertRaisesRegex(RuntimeError, "not recreated"):
            lab.replace_worker(original, expected, [], previous, replacement)

    def test_disposable_cleanup_never_removes_an_existing_worker(self):
        self.kube.return_value = "node/existing"
        with self.assertRaisesRegex(RuntimeError, "existing node"), self.worker.disposable_worker("existing", "a"):
            self.fail("worker setup must fail before entering the lifecycle")
        self.docker.assert_not_called()
        self.kube.assert_called_once()


if __name__ == "__main__":
    unittest.main()
