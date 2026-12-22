"""Regression checks for the D5 and L2 acceptance criteria."""

import importlib.util
import json
import unittest
from pathlib import Path
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location("service", Path(__file__).with_name("vcluster-service.py"))
service = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(service)


class ForwardingEvidenceTest(unittest.TestCase):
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
