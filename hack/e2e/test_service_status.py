"""Offline tests for eBPF Service evidence in disposable kind labs."""

import importlib.util
import json
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location("recovery", Path(__file__).with_name("kind-agent-recovery.py"))
recovery = importlib.util.module_from_spec(SPEC)
RESILIENCE = importlib.util.spec_from_file_location("resilience", Path(__file__).with_name("kind-agent-resilience.py"))
resilience = importlib.util.module_from_spec(RESILIENCE)
# Match the sibling import path used when these scripts run directly.
with patch.object(sys, "path", [str(Path(__file__).parent), *sys.path]):
    from service_status import CRICTL, agent_container, parse_status, proxy_free
    SPEC.loader.exec_module(recovery)
    RESILIENCE.loader.exec_module(resilience)


def status_fixture(**changes):
    return {
        "mode": "ebpf", "mapID": 23, "leaseSeconds": 45, "leaseActive": True,
        "generations": {"10.96.0.4": 9}, "sources": ["10.244.0.8"],
        "hostFrontends": ["tcp/10.96.0.1:443", "udp/10.96.0.10:53", "tcp/10.96.0.10:53"],
        "tenantLimits": {"flowLimit": 8192, "reservationLimit": 16384}, "tenantQuotas": {},
        "counters": {"authorize_service_request": 5, "drop_tenant_mismatch": 6, "drop_unknown_vip": 0,
                     "flow_created": 3, "flow_replaced": 1, "flow_expired": 1, "flow_update_busy": 0,
                     "port_released": 1, "port_probes_exhausted": 0, "port_reservation_failed": 0},
        "flows": [], **changes,
    }


class ServiceStatusTest(unittest.TestCase):
    def test_worker_recovery_targets_one_owned_service_route(self):
        ip = "172.18.0.4"
        route = {"dst": "10.96.0.0/16", "dev": "lo", "metric": 19787, "scope": "link", "prefsrc": ip}
        self.assertEqual(resilience.route_to_restore([route], ip), route["dst"])
        for routes in ([], [route, route], [{**route, "dev": "eth0"}], [{**route, "prefsrc": "172.18.0.5"}],
                       [{**route, "metric": 12}], [{**route, "scope": "host"}], [{**route, "dst": "0.0.0.0/0"}]):
            with self.subTest(routes=routes), self.assertRaises(ValueError):
                resilience.route_to_restore(routes, ip)

    def test_tenant_quota_evidence(self):
        status = status_fixture()
        usage = {**status["tenantLimits"], "flows": 8200, "reservations": 8300,
                 "flowDrops": 1, "reservationDrops": 0}
        status["tenantQuotas"]["blue"] = usage
        self.assertEqual(parse_status(json.dumps(status)), status)
        for change in ({"flowLimit": 42}, {"flowDrops": False}, {"reservations": -1}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                parse_status(json.dumps(status_fixture(tenantQuotas={"blue": {**usage, **change}})))
        with self.assertRaises(ValueError):
            parse_status(json.dumps(status_fixture(tenantLimits={"flowLimit": 10, "reservationLimit": 9})))

    def test_flow_lifetime_evidence(self):
        snapshot = status_fixture(flows=[{"protocol": "tcp", "tcpState": "server-fin"}, {"protocol": "udp"}])
        self.assertEqual(parse_status(json.dumps(snapshot)), snapshot)
        for flow in ({"protocol": "tcp"}, {"protocol": "tcp", "tcpState": "unknown"},
                     {"protocol": "udp", "tcpState": "active"}, {}):
            with self.subTest(flow=flow), self.assertRaises(ValueError):
                parse_status(json.dumps(status_fixture(flows=[flow])))
        for name in ("flow_created", "flow_replaced", "flow_expired", "flow_update_busy",
                     "port_released", "port_probes_exhausted", "port_reservation_failed"):
            with self.subTest(counter=name), self.assertRaises(ValueError):
                parse_status(json.dumps(status_fixture(counters={**snapshot["counters"], name: False})))

    def test_select_mode_from_deployed_agent(self):
        agent = {"name": "daemon"}
        ds = {"spec": {"template": {"spec": {"containers": [agent]}}}}
        self.assertFalse(proxy_free(ds))
        for mode in ("iptables", "nftables", "auto", "none"):
            agent["env"] = [{"name": "MISOKUBE_KUBE_PROXY_MODE", "value": mode}]
            self.assertEqual(proxy_free(ds), mode == "none")
        agent["env"] *= 2
        with self.assertRaises(ValueError):
            proxy_free(ds)

    def test_incomplete_or_malformed_snapshots_never_count_as_withdrawal(self):
        withdrawn = status_fixture(leaseActive=False, generations={}, sources=[], hostFrontends=[])
        self.assertEqual(parse_status(json.dumps(withdrawn)), withdrawn)
        for key in withdrawn:
            with self.subTest(missing=key), self.assertRaises((ValueError, KeyError)):
                parse_status(json.dumps({k: v for k, v in withdrawn.items() if k != key}))
        for changes in ({"mode": "nftables"}, {"mapID": False}, {"leaseActive": "false"},
                        {"leaseSeconds": 0}, {"leaseSeconds": 91}, {"generations": []}, {"sources": None},
                        {"generations": {"10.96.0.4": 0}}, {"sources": [""]}, {"counters": {}},
                        {"counters": {**withdrawn["counters"], "authorize_service_request": -1}}):
            with self.subTest(**changes), self.assertRaises((ValueError, KeyError)):
                parse_status(json.dumps({**withdrawn, **changes}))

    def test_reader_uses_original_container_and_cleans_up_on_failure(self):
        container = "a" * 64
        agent = {"name": "daemon", "state": {"running": {}}, "containerID": f"containerd://{container}"}
        pod = {"status": {"containerStatuses": [agent]}}
        path = "/var/lib/misokube-status-ABC123"
        responses = ['{"info":{"pid":42}}', path, "", "", json.dumps(status_fixture()),
                     json.dumps(status_fixture(leaseActive=False)), ""]
        with patch.object(recovery.subprocess, "check_output", side_effect=responses) as execute:
            with self.assertRaisesRegex(RuntimeError, "admission failed"):
                with recovery.independent_reader("node", pod) as read:
                    self.assertTrue(read()["leaseActive"])
                    self.assertFalse(read()["leaseActive"])
                    raise RuntimeError("admission failed")
        self.assertEqual([call.args[0] for call in execute.call_args_list], [
            ["docker", "exec", "node", *args] for args in (
                (*CRICTL, "inspect", container), ("mktemp", "/var/lib/misokube-status-XXXXXX"),
                ("cp", "/proc/42/root/daemon", path), ("chmod", "0700", path),
                (path, "--service-status"), (path, "--service-status"), ("rm", "-f", path))])
        for bad in ({"state": {"terminated": {}}}, {"containerID": "unexpected"}):
            with self.subTest(**bad), self.assertRaises(ValueError):
                agent_container({"status": {"containerStatuses": [{**agent, **bad}]}})
