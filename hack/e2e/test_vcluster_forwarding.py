"""Regression checks for the D5, L1 and L2 acceptance criteria."""

import importlib.util
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location("service", Path(__file__).with_name("vcluster-service.py"))
service = importlib.util.module_from_spec(SPEC)
with patch.object(sys, "path", [str(Path(__file__).parent), *sys.path]):
    from test_service_status import status_fixture
    SPEC.loader.exec_module(service)


class ForwardingEvidenceTest(unittest.TestCase):
    def test_backend_reuse_requires_both_policy_transitions_on_the_backend_worker(self):
        vip, ip = "10.96.0.4", "10.244.1.9"
        absent, present = (set(), set()), ({vip}, {ip})
        partial = [({vip}, set()), (set(), {ip})]
        for expected, initial, final in ((True, absent, present), (False, present, absent)):
            with (self.subTest(present=expected),
                  patch.object(service, "worker_policy_entries", side_effect=[initial, *partial, final]) as read,
                  patch.object(service.time, "sleep"),
                  patch.object(service, "app") as probe):
                service.wait_for_backend_policy("backend", vip, ip, present=expected)
                self.assertEqual([call.args for call in read.call_args_list], [("backend",)] * 4)
                probe.assert_not_called()

    def test_replacement_failure_identifies_phase_without_retry(self):
        with (patch.object(service, "RUN", "fixture", create=True),
              patch.object(service, "app", return_value="no reply") as probe,
              patch.object(service, "received", return_value=False)):
            with self.assertRaisesRegex(RuntimeError, "L1-remote-after: .*TCP reply=False delivered=False"):
                service.check_app("blue", "blue", "reused-remote", "10.96.0.4", "L1-remote-after", True)
            probe.assert_called_once()

    def test_withdrawal_requires_both_policy_objects(self):
        grants = {"map": {"name": "service_generations", "elem": [["10.96.0.4", {"goto": {"target": "generation_1"}}]]}}
        sources = {"set": {"name": "fresh_sources", "elem": [{"elem": {"val": "10.244.0.8", "expires": 41}}]}}
        with patch.object(service, "command") as read:
            read.return_value = json.dumps({"nftables": [grants, sources]})
            self.assertEqual(service.worker_policy_entries("worker"), ({"10.96.0.4"}, {"10.244.0.8"}))
            del grants["map"]["elem"]
            del sources["set"]["elem"]
            read.return_value = json.dumps({"nftables": [grants, sources]})
            self.assertEqual(service.worker_policy_entries("worker"), (set(), set()))
            for missing in ([grants], [sources], []):
                read.return_value = json.dumps({"nftables": missing})
                with self.assertRaises(KeyError):
                    service.worker_policy_entries("worker")

    def test_shared_port_requires_two_distinct_replies_and_delivery(self):
        state = {"blue": {
            "pods": {k: {"spec": {"podIP": ip}} for k, ip in (("client", "10.244.0.8"), ("local", "10.244.0.9"))},
            "local": {"service": {"spec": {"clusterIP": "10.96.0.4"}}},
        }}
        direct = "sport=41000 dport=18080 sport=18080 dport=41000"
        translated = "sport=41000 dport=8080 sport=18080 dport=50000"

        def probe():
            return service.check_shared_client_port(state, "blue", "local", "udp", "service")

        with (patch.object(service, "RUN", "fixture", create=True),
              patch.object(service, "WORKERS", ["worker"], create=True),
              patch.object(service, "exec_probe", return_value="41000"),
              patch.object(service, "received", return_value=True) as delivered,
              patch.object(service, "command", side_effect=[direct, translated]) as read):
            self.assertIn("distinct reply ports", probe())
            for call, mark in zip(read.call_args_list, ("0/0x40000000", "0x40000000/0x40000000"), strict=True):
                args = call.args[0]
                self.assertEqual(args[args.index("--orig-port-src") + 1], "41000")
                self.assertEqual(args[args.index("--mark") + 1], mark)
            for bad in ("", translated + "\n" + translated, translated.replace("50000", "41000")):
                read.side_effect = [direct, bad]
                with self.assertRaises(RuntimeError):
                    probe()
            delivered.return_value = False
            with self.assertRaisesRegex(RuntimeError, "missing direct backend delivery"):
                probe()


class BPFForwardingEvidenceTest(unittest.TestCase):
    def setUp(self):
        mode = patch.object(service, "BPF_SERVICES", True)
        mode.start()
        self.addCleanup(mode.stop)

    def test_worker_withdrawal_uses_running_container_while_partitioned(self):
        container = "a" * 64
        withdrawn = json.dumps(status_fixture(leaseActive=False, generations={}, sources=[], hostFrontends=[]))
        with (patch.object(service, "daemon_kube", return_value=json.dumps(status_fixture())) as live,
              patch.object(service, "command", return_value=withdrawn) as local):
            self.assertEqual(service.service_generation("worker", "10.96.0.4"), 9)
            self.assertFalse(service.has_grant("worker", "10.96.0.5"))
            self.assertEqual(service.worker_policy_entries("worker"), ({"10.96.0.4"}, {"10.244.0.8"}))
            live.assert_called_with("worker", "exec", "--", "/daemon", "--service-status")
            self.assertEqual(service.worker_policy_entries("worker", container), (set(), set()))
            local.assert_called_once_with(("docker", "exec", "worker", *service.CRICTL, "exec", container,
                                           "/daemon", "--service-status"), timeout=4)
            live.return_value = withdrawn
            with self.assertRaisesRegex(RuntimeError, "inactive"):
                service.has_grant("worker", "10.96.0.4")
            local.return_value = "{}"
            with self.assertRaises(KeyError):
                service.worker_policy_entries("worker", container)

    def test_counters_require_positive_deltas_on_the_same_bpf_map(self):
        allow = "authorize_service_request"
        for case, drop in (("S3", "drop_tenant_mismatch"), ("S4", "drop_unknown_vip")):
            baseline = status_fixture()
            counts = baseline["counters"]
            after = status_fixture(counters={**counts, allow: counts[allow] + 1, drop: counts[drop] + 2})
            with (self.subTest(case=case), tempfile.TemporaryDirectory() as work,
                  patch.object(service, "WORKERS", ["worker"], create=True),
                  patch.object(service, "ROOT", Path(work), create=True),
                  patch.object(service, "bpf_status") as read):
                read.side_effect = [status_fixture(mapID=1), after, baseline, after]
                service.measure_service_counters(case, lambda: [], allow, drop)
                self.assertEqual(read.call_count, 4)
                evidence = (Path(work) / f"{case}-service-counters.json").read_text()
                self.assertEqual(json.loads(evidence), {allow: 1, drop: 2})
                read.side_effect = [baseline, status_fixture(counters={**counts, allow: counts[allow] + 1})]
                with self.assertRaisesRegex(RuntimeError, "expected Service counters to increase"):
                    service.measure_service_counters(case, lambda: [], allow, drop)

    def test_restart_requires_unchanged_generations_in_saved_snapshots(self):
        addresses = {"local": "10.96.0.4", "remote": "10.96.0.5"}
        state = {"blue": {"pods": {name: {"uid": name} for name in ("local", "remote", "client")}}}
        for backend, vip in addresses.items():
            state["blue"][backend] = {"service": {"spec": {"clusterIP": vip}}}
        before = status_fixture(generations={"10.96.0.4": 9, "10.96.0.5": 3})
        with (tempfile.TemporaryDirectory() as work,
              patch.object(service, "ROOT", Path(work), create=True),
              patch.object(service, "WORKERS", ["worker"], create=True),
              patch.object(service, "COLORS", ("blue",)),
              patch.object(service, "snapshot", return_value=state),
              patch.object(service, "describe", side_effect=lambda color, kind, name: {"uid": name}),
              patch.object(service, "kube"), patch.object(service, "wait_for"),
              patch.object(service, "vip", side_effect=lambda color, backend: addresses[backend]),
              patch.object(service, "check_app", return_value=["ok"]),
              patch.object(service, "bpf_status") as read):
            read.side_effect = [before, before]
            self.assertEqual(service.restart_agents(), ["ok", "ok"])
            for phase in ("before", "after"):
                self.assertEqual(json.loads((Path(work) / f"S9-{phase}-bpf.json").read_text()), before)
            for remote in ({"10.96.0.5": 4}, {}):
                read.side_effect = [before, status_fixture(generations={"10.96.0.4": 9, **remote})]
                with self.assertRaisesRegex(RuntimeError, "generation changed"):
                    service.restart_agents()

    def test_shared_port_matches_service_nat_and_both_observed_backend_peers(self):
        flow = {"protocol": "udp", "client": "10.244.0.8:41000", "frontend": "10.96.0.4:8080",
                "backend": "10.244.0.9:18080", "translated": "10.244.0.8:50000", "generation": 9}
        logs = ["probe-direct", "probe-direct from 10.244.0.8:41000",
                "probe-service", "probe-service from 10.244.0.8:50000"]

        def verify(flows, lines):
            return service.bpf_reply_ports(status_fixture(flows=flows), lines, "probe", "udp",
                                           "10.244.0.8", "41000", "10.96.0.4", "10.244.0.9")

        self.assertEqual(verify([flow], logs), {"41000", "50000"})
        for bad in ([], [flow, flow], [flow, {**flow, "frontend": flow["backend"]}],
                    [{**flow, "generation": 8}], [{**flow, "protocol": "tcp"}],
                    [{**flow, "client": "10.244.0.8:41001"}], [{**flow, "backend": "10.244.0.5:18080"}],
                    [{**flow, "translated": flow["client"]}], [{**flow, "translated": "10.244.0.7:50000"}]):
            with self.subTest(flows=bad), self.assertRaises(RuntimeError):
                verify(bad, logs)
        for bad in (logs[1:], logs[:-1], [logs[0], *logs[2:]], [*logs[:-1], "probe-service from 10.244.0.8:50001"]):
            with self.subTest(logs=bad), self.assertRaises(RuntimeError):
                verify([flow], bad)
