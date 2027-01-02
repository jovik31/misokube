"""Offline checks for continuous vCluster Service traffic and churn."""

import importlib.util
import io
import json
from pathlib import Path
from types import SimpleNamespace
import socket
import sys
import tempfile
import threading
import unittest
from unittest.mock import MagicMock, patch


SPEC = importlib.util.spec_from_file_location("scale", Path(__file__).with_name("vcluster-scale.py"))
scale = importlib.util.module_from_spec(SPEC)
with patch.object(sys, "path", [str(Path(__file__).parent), *sys.path]):
    SPEC.loader.exec_module(scale)

WORKERS = ["worker", "worker2", "worker3"]
TENANTS = [f"tenant-{i}" for i in range(10)]


def inventory(round_number=0, *, withdrawn=False, replace_pods=True):
    state = {}
    for i, tenant in enumerate(TENANTS):
        pods, services, fanout = {}, {}, []
        for j, worker in enumerate(WORKERS):
            client, name = f"client-{j}", f"backend-{j}-0"
            fanout.append(name)
            version = round_number if i % len(WORKERS) == j else 0
            pods[client] = {"worker": worker, "host_name": client, "uid": client}
            pods[name] = {"worker": worker, "host_name": name, "ip": f"10.244.{i}.{j+1}",
                          "uid": f"{name}-{version if replace_pods else 0}"}
            if not (withdrawn and i % len(WORKERS) == j):
                services[name] = {"vip": f"10.96.{i}.{j+1}", "uid": f"{name}-{version}", "backends": [name]}
        services["fanout"] = {"vip": f"10.96.{i}.4", "uid": "fanout", "backends": fanout}
        state[tenant] = {"pods": pods, "services": services, "api": f"10.96.{i}.5", "dns": f"10.96.{i}.6"}
    return state


class ScaleTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.args = SimpleNamespace(continuous_qps=3, churn_rounds=1, artifacts=Path(self.temp.name))
        for key, value in (("NS", "probe"), ("HOST_NAMESPACES", {t: t for t in TENANTS})):
            setting = patch.object(scale.review, key, value, create=True)
            setting.start()
            self.addCleanup(setting.stop)

    def test_batch_dns_uses_independent_sockets_and_distinguishes_errors_from_denial(self):
        requests = [["dns", protocol, "10.96.0.10", 53, "fanout.probe.svc.cluster.local"]
                    for protocol in ("UDP", "TCP", "UDP")]
        sockets = []

        def fake_socket(family, kind):
            sock = MagicMock()
            sock.__enter__.return_value = sock
            sockets.append(sock)
            if kind == socket.SOCK_STREAM:
                sock.connect.side_effect = TimeoutError
            elif len(sockets) == 1:
                def answer(_):
                    query = sock.send.call_args.args[0]
                    return (query[:2] + bytes.fromhex("81800001000100000000") + query[12:]
                            + bytes.fromhex("c00c000100010000000100040a600001"))

                sock.recv.side_effect = answer
            else:
                sock.recv.return_value = b"invalid"
            return sock

        # Separate batches keep the response ordering deterministic.
        payload = [[2, [q]] for q in requests]
        output = io.StringIO()
        with (patch.object(socket, "socket", side_effect=fake_socket),
              patch.object(sys, "stdin", io.StringIO(json.dumps(payload))),
              patch.object(sys, "stdout", output)):
            exec(scale.CLIENT_BATCH, {})
        results = [batch[0][0] for batch in json.loads(output.getvalue())]
        self.assertEqual(results[:2], ["10.96.0.1", "no reply"])
        self.assertTrue(results[2].startswith("DNS error:"))
        self.assertEqual(len(sockets), 3)
        for sock in sockets:
            sock.settimeout.assert_called_once_with(2)
            sock.connect.assert_called_once_with(("10.96.0.10", 53))

    def test_ten_tenants_keep_every_denial_and_both_controls(self):
        state = inventory(withdrawn=True)
        retired = {t: {"name": f"backend-{i % 3}-0", "vip": f"10.96.{i}.{i % 3 + 1}"}
                   for i, t in enumerate(TENANTS)}

        def fake_exec(*args, data, **kwargs):
            return json.dumps([[["no reply", {}] for _ in calls] for _, calls in data])

        with patch.object(scale.review, "kube", side_effect=fake_exec):
            for source in TENANTS:
                rows = scale.probe_client(source, "client-0", state, retired, "withdrawn")
                denied = [r for r in rows if r["phase"] == "deny"]
                self.assertTrue(all(r["expected"] == "no reply" and not r["backends"] for r in denied))
                for tenant in TENANTS:
                    kinds = {r["call"][0] for r in denied if r["target"] == tenant}
                    expected = {"withdrawn"} if tenant == source else {"withdrawn", "service", "pod", "api", "dns"}
                    self.assertEqual(kinds, expected)
                for phase in ("before", "after"):
                    self.assertEqual({r["target"] for r in rows if r["phase"] == phase}, {source})

    def test_default_churn_replaces_only_services(self):
        self.args.continuous_qps = 0
        with (patch.object(scale.review, "kube") as kube, patch.object(scale.review, "apply") as apply,
              patch.object(scale, "wait_for_inventory", side_effect=[inventory(withdrawn=True),
                                                                     inventory(1, replace_pods=False)]),
              patch.object(scale, "run_matrix") as matrix):
            _, lifecycle = scale.churn(self.args, TENANTS, WORKERS, {}, inventory())
        self.assertNotIn("churn", lifecycle)
        self.assertEqual(kube.call_count, len(TENANTS))
        self.assertTrue(all([obj["kind"] for obj in call.args[1]] == ["Service"] for call in apply.call_args_list))
        self.assertEqual(matrix.call_args.args[1], "withdrawn")

    def test_churn_rounds_replace_only_retired_backends_and_preserve_fanout(self):
        self.args.churn_rounds = 2
        states = [inventory(withdrawn=True), inventory(1), inventory(1, withdrawn=True), inventory(2)]
        with (patch.object(scale.review, "kube"), patch.object(scale.review, "apply") as apply,
              patch.object(scale, "wait_for_inventory", side_effect=states),
              patch.object(scale, "run_matrix") as matrix):
            _, lifecycle = scale.churn(self.args, TENANTS, WORKERS, {}, inventory())
        self.assertEqual([call.args[1] for call in matrix.call_args_list], ["withdrawn", "withdrawn-2"])
        self.assertEqual(len(lifecycle["churn"]), 2)
        for call in apply.call_args_list:
            tenant, (pod, service) = call.args
            worker = TENANTS.index(tenant) % 3
            self.assertEqual(pod["spec"]["nodeSelector"]["kubernetes.io/hostname"], WORKERS[worker])
            self.assertEqual(pod["metadata"]["labels"]["group"], "fanout")
            self.assertEqual(pod["metadata"]["name"], f"backend-{worker}-0")
            self.assertEqual(service["spec"]["selector"], {"app": pod["metadata"]["name"]})

    def test_churn_rejects_reused_or_unrelated_pods(self):
        changed = inventory(1)
        changed[TENANTS[0]]["pods"]["backend-1-0"]["uid"] = "replaced"
        for result, reason in ((inventory(1, replace_pods=False), "new Pod UID"), (changed, "unrelated pods")):
            with (self.subTest(reason=reason), patch.object(scale.review, "kube"), patch.object(scale.review, "apply"),
                  patch.object(scale, "wait_for_inventory", side_effect=[inventory(withdrawn=True), result]),
                  patch.object(scale, "run_matrix"), self.assertRaisesRegex(RuntimeError, reason)):
                scale.churn(self.args, TENANTS, WORKERS, {}, inventory())

    def test_client_samples_fresh_sockets_before_and_after_stop_and_checks_reply_peer(self):
        vip = "10.96.0.5"
        ready = threading.Event()
        endpoints = []

        def fake_socket(family, kind):
            sock = MagicMock()
            sock.__enter__.return_value = sock
            sock.getsockname.return_value = ("10.244.0.2", 15000 + len(endpoints))
            sock.getpeername.return_value = (vip, 8080)
            sock.makefile.side_effect = lambda _: io.BytesIO(sock.sendall.call_args.args[0])

            def reply(_):
                token, target = sock.sendto.call_args.args
                if token.endswith(b"-1"):
                    ready.set()
                return token, ("10.244.1.2", 18080) if token.endswith(b"-0") else target

            sock.recvfrom.side_effect = reply
            endpoints.append(sock)
            return sock

        stdin, output = MagicMock(), io.StringIO()
        stdin.readline.side_effect = lambda: "stop\n" if ready.wait(2) else ""
        with (patch.object(socket, "socket", side_effect=fake_socket),
              patch.object(sys, "argv", ["client", vip, "test", "50"]),
              patch.object(sys, "stdin", stdin), patch.object(sys, "stdout", output)):
            exec(scale.CONTINUOUS_CLIENT, {})
        marker, body = output.getvalue().splitlines()
        self.assertEqual(marker, "ready")
        streams = json.loads(body)
        self.assertEqual(sum(len(s["samples"]) for s in streams.values()), len(endpoints))
        self.assertTrue(all("connect_ms" in row and "error" not in row for row in streams["TCP"]["samples"]))
        udp = streams["UDP"]["samples"]
        self.assertGreaterEqual(len(udp), 3)
        self.assertIn("10.244.1.2:18080", udp[0]["error"])
        self.assertNotIn("error", udp[-1])
        self.assertNotIn("connect_ms", udp[-1])

    def test_report_counts_bad_delivery_and_timeouts_and_uses_actual_duration(self):
        target = ("blue", "stable")
        probes = {"backend": target[1]}
        delivered = {}
        for protocol in scale.PROTOCOLS:
            rows = [{"token": f"{protocol}-{i}", "latency_ms": i} for i in range(1, 101)]
            for row in rows:
                if protocol == "TCP":
                    row["connect_ms"] = row["latency_ms"] / 2
                delivered[row["token"]] = [target]
            probes[protocol] = {"seconds": 20, "samples": rows}
        probes["UDP"]["samples"][0]["error"] = "no reply"
        del delivered["UDP-1"]
        delivered["UDP-2"].append(("red", "other"))
        delivered["UDP-3"].append(target)
        probes["UDP"]["samples"][4]["token"] = "UDP-4"
        with patch("builtins.print"), self.assertRaisesRegex(RuntimeError, "blue UDP.*no reply"):
            scale.continuous_report(self.args, {"blue": probes}, delivered, 17)
        report = json.loads((self.args.artifacts / "continuous.json").read_text())
        self.assertEqual(report["churn_seconds"], 17)
        tcp, udp = (report["summary"][p] for p in scale.PROTOCOLS)
        self.assertEqual(tcp["request_latency_ms"], {"p50": 50, "p95": 95, "p99": 99})
        self.assertEqual(tcp["tcp_connect_ms"]["p99"], 49.5)
        self.assertEqual(udp["failed"], 4)
        self.assertEqual(udp["successful_requests_per_second"], 4.8)
        self.assertNotIn("tcp_connect_ms", udp)
        self.assertEqual(probes["UDP"]["samples"][1]["error"], "unexpected backend delivery")
        self.assertEqual(probes["UDP"]["samples"][2]["delivered"], [target, target])
        self.assertEqual(probes["UDP"]["samples"][4]["error"], "duplicate sample token")

    def test_backend_logs_keep_duplicate_deliveries_visible(self):
        state = {t: {"pods": {"backend-1-0": {"host_name": "echo"}}} for t in TENANTS[:2]}
        with patch.object(scale.review, "kube", return_value="token\ntoken\n"):
            _, hits = scale.backend_evidence(state)
        self.assertEqual(hits["token"], [(t, "backend-1-0") for t in TENANTS[:2] for _ in range(2)])

    def test_matrix_rejects_duplicate_delivery_to_same_backend(self):
        state = {"blue": {"pods": {"client-0": {}, "backend-0-0": {}}}}
        target = ("blue", "backend-0-0")
        probe = {"source": "blue", "call": ["service", "TCP", "10.96.0.2", 8080, "echo"],
                 "actual": "echo", "expected": "echo", "resource": "backend-0-0",
                 "phase": "before", "backends": [target]}
        with (patch.object(scale, "probe_client", return_value=[probe]),
              patch.object(scale, "backend_evidence", return_value=({}, {"echo": [target, target]})),
              patch("builtins.print"), self.assertRaisesRegex(RuntimeError, "1 probes failed")):
            scale.run_matrix(self.args.artifacts, "baseline", state, {})

    def test_ten_streams_bracket_churn_on_distinct_stable_workers(self):
        clients, delivered = [], {}
        state = inventory()

        def popen(cmd, **kwargs):
            i = len(clients)
            tenant, backend = TENANTS[i], f"backend-{(i+1) % 3}-0"
            self.assertIn(f"client-{i % 3}", cmd)
            self.assertEqual(cmd[-3:], (state[tenant]["services"][backend]["vip"], f"probe-load-{tenant}", "3"))
            proc = MagicMock(returncode=0)
            proc.__enter__.return_value = proc
            proc.stdout.readline.return_value = "ready\n"
            rows = {}
            for protocol in scale.PROTOCOLS:
                samples = [{"token": f"{tenant}-{protocol}-{j}", "latency_ms": 5} for j in range(3)]
                for sample in samples:
                    delivered[sample["token"]] = [(tenant, backend)]
                rows[protocol] = {"samples": samples, "seconds": 2}
            proc.communicate.return_value = (json.dumps(rows), None)
            clients.append(proc)
            return proc

        def churn(*args):
            self.assertEqual(len(clients), 10)
            for proc in clients:
                proc.stdout.readline.assert_called_once()
                proc.communicate.assert_not_called()
            return inventory(1), {}

        with (patch.object(scale.review, "CONFIGS", {"host": None}, create=True),
              patch.object(scale.review, "CONTEXT", "kind-test", create=True),
              patch.object(scale.subprocess, "Popen", side_effect=popen),
              patch.object(scale.select, "select", return_value=([1], [], [])),
              patch.object(scale, "backend_evidence", return_value=({}, delivered)),
              patch.object(scale, "churn", side_effect=churn), patch("builtins.print")):
            scale.continuous_churn(self.args, TENANTS, WORKERS, {}, state)
        for proc in clients:
            proc.communicate.assert_called_once_with("stop\n", timeout=30)
        report = json.loads((self.args.artifacts / "continuous.json").read_text())
        self.assertEqual(set(report["tenants"]), set(TENANTS))
        for item in report["summary"].values():
            self.assertEqual(item["failed"], 0)
            self.assertEqual(item["successful_requests_per_second"], 15)
