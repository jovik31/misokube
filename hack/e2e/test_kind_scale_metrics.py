"""Offline tests for the kind scale and recovery resource sampler."""

import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, Mock, patch


SPEC = importlib.util.spec_from_file_location("metrics", Path(__file__).with_name("kind-scale-metrics.py"))
metrics = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(metrics)
CLUSTER = "misokube-scale"
NODE = CLUSTER + "-worker"
ID = "a" * 64
IDENTITY = json.dumps({"name": "/" + NODE, "id": ID, "cluster": CLUSTER})


def exposition(start=123, maps_ok=1, stats_ok=1, live=1):
    lines = ["# HELP misokube_service_agent_live Agent state", "unrelated 1"]

    def metric(name, value, **labels):
        labels["node"] = NODE
        parts = [f"{k}={json.dumps(v)}" for k, v in labels.items()]
        if len(lines) % 2:
            parts.reverse()
        lines.append("misokube_service_" + name + "{" + ", ".join(parts) + "} " + str(value))

    metric("agent_live", live)
    metric("agent_start_time_seconds", start)
    metric("lease_active", live)
    for collector, ok in (("stats", stats_ok), ("maps", maps_ok)):
        metric("collection_success", ok, collector=collector)
        metric("collection_last_success_timestamp_seconds", "1.7e+09", collector=collector)
    for name in metrics.MAPS:
        metric("map_entries", 50, map=name)
        metric("map_capacity", "1e2", map=name)
    for resource in metrics.RESOURCES:
        for field, value in (("usage", 30), ("limit", 100), ("reserve", 5), ("drops_total", 2)):
            metric("node_" + field, value, resource=resource)
        for tenant, usage in (('secret,quoted"label\\and\nnewline', 11), ("other", 2)):
            for field, value in (("usage", usage), ("limit", 10), ("reserve", 2), ("drops_total", 3)):
                metric("tenant_" + field, value, tenant=tenant, resource=resource)
    return "\n".join(lines)


class KindScaleMetricsTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name) / "nested" / "metrics.json"
        self.args = SimpleNamespace(name=CLUSTER, metrics_port=9965, output=self.path, interval=5,
                                    phase="restart", command=[])

    def test_runner_memory_is_optional_and_records_pressure_separately(self):
        proc = self.path.parent
        self.assertEqual(metrics.runner_memory(proc), {})
        (proc / "pressure").mkdir(parents=True)
        (proc / "meminfo").write_text("MemAvailable:   42 kB\nSwapFree:   9 kB\nOther: 123 kB\n")
        expected = {"memAvailableBytes": 42 * 1024, "swapFreeBytes": 9 * 1024}
        self.assertEqual(metrics.runner_memory(proc), expected)
        (proc / "pressure/memory").write_text("some avg10=51.29 avg60=2.30\nfull avg10=5.28 avg60=0.07\n")
        self.assertEqual(metrics.runner_memory(proc), {**expected, "someStallPercent10s": 51.29,
                                                       "fullStallPercent10s": 5.28})

    def test_require_matching_cluster_and_docker_identity(self):
        with patch.object(metrics, "read", side_effect=[NODE, NODE, IDENTITY]) as read:
            self.assertEqual(metrics.verified_nodes(CLUSTER), {NODE: ID})
            self.assertIn("kind-" + CLUSTER, read.call_args_list[1].args)
            self.assertIn("io.x-k8s.kind.cluster", read.call_args.args[-2])
        for outputs in ([NODE, NODE + " another"], ["", ""], [NODE, NODE, IDENTITY.replace(ID, "bad")],
                        [NODE, NODE, IDENTITY.replace(CLUSTER, "another")],
                        [NODE, NODE, IDENTITY.replace("/" + NODE, "/misokube-scale-other")]):
            with self.subTest(outputs=outputs), patch.object(metrics, "read", side_effect=outputs), \
                    self.assertRaises(ValueError):
                metrics.verified_nodes(CLUSTER)
        with patch.object(metrics, "read") as read, self.assertRaises(ValueError):
            metrics.verified_nodes("production")
        read.assert_not_called()

    def test_scale_summary_uses_measured_values_without_raw_samples(self):
        samples = []
        prior = {}
        for i in range(2):
            with patch.object(metrics, "read", side_effect=[f"us {i * 500000} 2097152 max", exposition()]), \
                    patch.object(metrics.time, "monotonic_ns", return_value=i * 10**9):
                samples.append({"nodes": {NODE: metrics.sample_node(NODE, ID, 9965, prior)}})
        root = self.path.parent
        samples[-1]["runnerMemory"] = {"fullStallPercent10s": 7.24}
        metrics.save(root / "traffic-metrics.json", {"phase": "traffic", "cluster": CLUSTER,
                                                     "timeline": samples,
                                                     "summary": metrics.summarize(samples)})
        for i, stage in enumerate(("before", "after")):
            (root / f"pods-{stage}.txt").write_text("NS POD UID READY RESTARTS LAST\n"
                f"misokube-release-a release-a-0 uid true {i} <none>\n"
                f"misokube-release-b release-b-0 same true 0 <none>\n"
                f"misokube-release-a client-0 fixture true {i} <none>\n")
        (root / "traffic").mkdir()
        latency = {"p50": 1.23, "p95": 4.56, "p99": 7.89}
        row = {"succeeded": 19, "failed": 0, "successful_requests_per_second": 2.98, "request_latency_ms": latency}
        report = {"tenants": {"a": {}, "b": {}, "c": {}}, "churn_rounds": 2, "churn_seconds": 6.2,
                  "target_requests_per_second_per_tenant_per_protocol": 3,
                  "summary": {"TCP": {**row, "tcp_connect_ms": latency}, "UDP": row}}
        metrics.save(root / "traffic" / "continuous.json", report)
        script = Path(__file__).with_name("kind-scale-report.py")
        text = subprocess.check_output([sys.executable, script, root], text=True)
        self.assertIn("3 vClusters", text)
        self.assertIn("1 virtual control-plane Pod changed", text)
        self.assertIn("7.24%", text)
        self.assertIn("| worker | 0.50 | 2 | 50 | 50 | 0 | 0 |", text)
        self.assertIn("| UDP | 19 | 0 | 2.98 | 1.230 | 4.560 | 7.890 |", text)
        self.assertNotIn("secret", text)

    def test_interrupted_run_can_report_without_a_complete_sample_or_traffic(self):
        root = self.path.parent
        samples = [{"nodes": {NODE: {"errors": ["metrics_unreachable"]}}}]
        metrics.save(root / "traffic-metrics.json", {"phase": "traffic", "cluster": CLUSTER,
            "commandExitCode": 1, "summary": metrics.summarize(samples)})
        (root / "traffic").mkdir()
        script = Path(__file__).with_name("kind-scale-report.py")
        text = subprocess.check_output([sys.executable, script, root], text=True)
        self.assertIn("Workload failed", text)
        self.assertIn("| worker | — | — | — | — | 1 | 0 |", text)
        self.assertNotIn("replacement rounds", text)

    def test_node_cgroup_units_and_counter_resets(self):
        first = metrics.resources("us 500000\n4096\nmax", 900, None)
        self.assertEqual(first, {"cpuUsageNs": 500000000, "memoryBytes": 4096})
        prior = (900, first["cpuUsageNs"])
        second = metrics.resources("ns 3500000000 4096 8192", 2000000900, prior)
        self.assertEqual(second["memoryLimitBytes"], 8192)
        self.assertEqual(second["cpuCores"], 1.5)
        self.assertNotIn("memoryLimitBytes", metrics.resources("ns 0 42 9223372036854771712", 1, None))
        for raw in ("us 1234 100 max", "ms 500000 200 max", "not a cgroup", "us 500000 1 0"):
            with self.subTest(raw=raw), self.assertRaises(ValueError):
                metrics.resources(raw, 1000, prior)

    def test_cgroup_reader_against_private_fixture_files(self):
        base = self.path.parent
        script = metrics.CGROUP.replace("/sys/fs/cgroup", f'"{base}"').replace("/proc/1/cgroup", "membership")

        def fixture(path, data):
            target = base / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(data + "\n")

        fixture("membership", "0::/init.scope")
        fixture("cgroup.controllers", "cpu memory")
        fixture("cpu.stat", "user_usec 1\nusage_usec 10\nsystem_usec 9")
        fixture("memory.current", "150")
        fixture("memory.max", "max")
        self.assertEqual(subprocess.check_output(["sh", "-ec", script], text=True).split(),
                         ["us", "10", "150", "max"])

        (base / "cgroup.controllers").unlink()
        fixture("membership", "1:cpu,cpuacct:/node/init.scope\n2:memory:/node/init.scope")
        fixture("cpuacct/node/cpuacct.usage", "100")
        fixture("memory/node/memory.usage_in_bytes", "500")
        fixture("memory/node/memory.limit_in_bytes", "900")
        self.assertEqual(subprocess.check_output(["sh", "-ec", script], text=True).split(),
                         ["ns", "100", "500", "900"])

    def test_metric_labels_and_utilization(self):
        sample, errors = metrics.service_sample(exposition(), NODE)
        self.assertFalse(errors)
        self.assertEqual(sample["tenantCount"], 2)
        self.assertEqual(sample["maps"]["tc_svc_ports"], {"ratio": .5, "capacity": 100, "entries": 50})
        self.assertEqual(sample["nodeQuota"]["reservations"]["ratio"], .3)
        self.assertEqual(sample["tenantQuota"]["flows"]["highestRatio"]["ratio"], 1.1)
        self.assertEqual(sample["tenantQuota"]["reservations"]["dropsTotal"], 6)
        self.assertNotIn("secret", json.dumps(sample))
        empty = "\n".join(line for line in exposition().splitlines() if not line.startswith("misokube_service_tenant"))
        self.assertEqual(metrics.service_sample(empty, NODE)[0]["tenantCount"], 0)
        partial, errors = metrics.service_sample(exposition(maps_ok=0), NODE)
        self.assertEqual(errors, ["maps_unavailable"])
        self.assertIn("nodeQuota", partial)
        self.assertNotIn("maps", partial)

    def test_unhealthy_incomplete_and_duplicate_samples(self):
        text = exposition()
        for bad in (text.replace(NODE, "other"), text.replace(" 1e2", " NaN"),
                    text.replace(" 1e2", " 12"), text + "\n" + text, text.replace("agent_live", "omitted"),
                    text.replace("lease_active", "omitted"), text.replace("node=", "node=\"a\",node=")):
            with patch.object(metrics, "read", side_effect=["us 20 100 max", bad]):
                sample = metrics.sample_node(NODE, ID, 9965, {})
                self.assertEqual(sample["errors"], ["metrics_invalid"])
                self.assertEqual(sample["memoryBytes"], 100)
        with patch.object(metrics, "read", side_effect=["malformed", exposition()]):
            sample = metrics.sample_node(NODE, ID, 9965, {})
            self.assertEqual(sample["errors"], ["resources_unavailable"])
            self.assertIn("maps", sample)

    def test_wrapper_records_outage_and_recovery_without_command_or_secrets(self):
        self.args.command = ["workload", "secret-argument"]
        proc = MagicMock()
        proc.poll.side_effect = [None, 7]
        proc.wait.side_effect = [subprocess.TimeoutExpired("secret-command", 5), 7]
        unavailable = subprocess.CalledProcessError(1, ["secret-command"], stderr="secret-output")
        responses = [NODE, NODE, IDENTITY, "us 0 12 max", exposition(), "us 15 42 max", unavailable,
                     "us 25 39 max", exposition(start=151, live=0)]
        with patch.object(metrics, "read", side_effect=responses) as read, \
                patch.object(metrics.subprocess, "Popen", return_value=proc), \
                patch.object(metrics.time, "monotonic_ns", side_effect=[0, 10000, 25000]):
            self.assertEqual(metrics.run(self.args, Mock(is_set=lambda: False)), 7)
        for call in read.call_args_list[3:]:
            self.assertEqual(call.args[:3], ("docker", "exec", ID))
            if call.args[3] == "curl":
                self.assertEqual(call.args[-1], "http://127.0.0.1:9965/metrics")
        text = self.path.read_text()
        self.assertNotIn("secret", text)
        self.assertNotIn(ID, text)
        report = json.loads(text)
        self.assertEqual([tick["stage"] for tick in report["timeline"]], ["start", "during", "finish"])
        self.assertEqual(report["commandExitCode"], 7)
        node = report["summary"]["nodes"][NODE]
        self.assertEqual(node["observedAgentRestarts"], 1)
        self.assertEqual(node["unhealthySamples"], 1)
        self.assertEqual(node["completeSamples"], 2)
        self.assertEqual(node["incompleteSamples"], 1)
        self.assertEqual(node["errors"], {"metrics_unreachable": 1})
        self.assertEqual(node["memoryBytes"]["peak"], 42)
        self.assertEqual(node["cpuCores"], {"mean": 1, "peak": 1.5, "samples": 2})

    def test_finish_even_if_command_exits_immediately(self):
        self.args.command = ["workload"]
        proc = MagicMock()
        proc.poll.return_value = proc.wait.return_value = 0
        with patch.object(metrics, "read", side_effect=[NODE, NODE, IDENTITY, "ns 0 1 max", exposition(),
                                                        "ns 2 4 max", exposition()]), \
                patch.object(metrics.subprocess, "Popen", return_value=proc):
            self.assertEqual(metrics.run(self.args, Mock(is_set=lambda: False)), 0)
        summary = json.loads(self.path.read_text())["summary"]
        self.assertEqual(summary["samples"], 2)
        self.assertEqual(summary["nodes"][NODE]["cpuCores"]["samples"], 1)

    def test_background_shutdown_and_missing_health_failures(self):
        stop = Mock()
        stop.wait.side_effect = [False, True]
        with patch.object(metrics, "read", side_effect=[NODE, NODE, IDENTITY] +
                          ["us 20 1 max", exposition(stats_ok=0)] * 3):
            self.assertEqual(metrics.run(self.args, stop), 1)
        report = json.loads(self.path.read_text())
        self.assertEqual(report["summary"]["nodes"][NODE]["incompleteSamples"], 3)
        self.assertEqual(report["summary"]["nodes"][NODE]["errors"], {"stats_unavailable": 3})
        self.assertEqual(report["timeline"][-1]["stage"], "finish")
        self.assertNotIn("commandExitCode", report)

    def test_verification_failure_never_launches_workload(self):
        self.args.command = ["workload"]
        with patch.object(metrics, "read", side_effect=[NODE, "wrong"]), \
                patch.object(metrics.subprocess, "Popen") as popen:
            self.assertEqual(metrics.run(self.args, Mock()), 1)
        popen.assert_not_called()
        self.assertEqual(json.loads(self.path.read_text())["error"], "node_verification_failed")

    def test_cli_preserves_arguments_after_separator(self):
        argv = ["sampler", "--name", CLUSTER, "--output", str(self.path), "--metrics-port", "9965",
                "--phase", "recovery", "--", "python3", "--help"]
        with patch.object(sys, "argv", argv), patch.object(metrics.signal, "signal"), \
                patch.object(metrics, "run", return_value=0) as run:
            self.assertEqual(metrics.main(), 0)
            args = run.call_args.args[0]
            self.assertEqual(args.command, ["python3", "--help"])
            self.assertEqual(args.phase, "recovery")


if __name__ == "__main__":
    unittest.main()
