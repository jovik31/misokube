"""Exercise quota accounting, DNS and loopback metrics without a cluster."""

import importlib.util
import io
from pathlib import Path
import socket
import struct
import sys
import unittest
from unittest.mock import Mock, patch


SPEC = importlib.util.spec_from_file_location("quota", Path(__file__).with_name("kind-tenant-quota.py"))
quota = importlib.util.module_from_spec(SPEC)
with patch.object(sys, "path", [str(Path(__file__).parent), *sys.path]):
    SPEC.loader.exec_module(quota)

DNS, API, CLIENT = "10.96.0.10", "10.96.0.1", "10.244.1.5"


class QuotaMetricsTest(unittest.TestCase):
    worker = "misokube-lab-worker2"
    tenants = ("blue", "red")

    def setUp(self):
        self.state = {
            "tenantLimits": {"flowLimit": 64, "reservationLimit": 96},
            "tenantInfrastructureReserve": {"flowLimit": 256, "reservationLimit": 512},
            "tenantQuotas": {"blue": {"flowDrops": 2, "reservationDrops": 0},
                             "red": {"flowDrops": 0, "reservationDrops": 0}},
            "nodeQuota": {"flowLimit": 57344, "reservationLimit": 114688, "flowDrops": 0, "reservationDrops": 0},
            "nodeInfrastructureReserve": {"flowLimit": 4096, "reservationLimit": 8192},
        }
        self.samples = {
            "lease_active": 1, 'collection_success,collector="stats"': 1, 'collection_success,collector="maps"': 1,
            'map_capacity,map="tc_svc_fwd"': "6.5536e4", 'map_entries,map="tc_svc_fwd"': 85,
        }
        for resource, limit, reserve, cap, extra in (("flows", 64, 256, 57344, 4096),
                                                     ("reservations", 96, 512, 114688, 8192)):
            label = f',resource="{resource}"'
            for name, value in (("usage", 103), ("limit", cap), ("reserve", extra), ("drops_total", 0)):
                self.samples["node_" + name + label] = value
            for tenant in self.tenants:
                used, drops = (66, 2) if tenant == "blue" else (3, 0)
                for name, value in (("usage", used), ("limit", limit), ("reserve", reserve), ("drops_total", drops)):
                    self.samples[f'tenant_{name},tenant="{tenant}"{label}'] = value

    def render(self, changes=None):
        lines = ["# HELP misokube_service_lease_active Lease health"]
        for key, value in (self.samples | (changes or {})).items():
            name, *labels = key.split(",")
            labels.append(f'node="{self.worker}"')
            lines.append(f'misokube_service_{name}{{{",".join(labels)}}} {value}')
        return "\n".join(lines)

    def test_require_the_selected_kind_worker(self):
        names = ["misokube-lab-control-plane", "misokube-lab-worker", self.worker]
        nodes = [{"metadata": {"name": name}} for name in names]
        with patch.object(quota.subprocess, "check_output", return_value="\n".join(names)) as run:
            quota.verify_metrics_worker("kind-misokube-lab", self.worker, nodes)
            run.assert_called_once_with(["kind", "get", "nodes", "--name", "misokube-lab"], text=True, timeout=10)
            for context, worker, registered in (("kind-other", self.worker, nodes),
                                                 ("kind-misokube-lab", self.worker, nodes[:-1]),
                                                 ("kind-misokube-lab", "unrelated-worker", nodes)):
                with self.subTest(context=context, worker=worker), self.assertRaises(ValueError):
                    quota.verify_metrics_worker(context, worker, registered)

    def test_metrics_distinguish_pressure_and_restart(self):
        for kind, limit in (("flows", 64), ("reservations", 96)):
            for admitted in (2, 4):
                samples = {f'tenant_usage,tenant="blue",resource="{kind}"': limit + admitted}
                if kind == "flows":
                    samples['tenant_usage,tenant="blue",resource="reservations"'] = limit + admitted
                quota.check_quota_metrics(self.render(samples), self.worker, self.tenants, self.state,
                                          kind, limit + admitted, 64)

    def test_metrics_reject_stale_pressure_bad_health_and_incomplete_series(self):
        def verify(text):
            with self.assertRaises(ValueError):
                quota.check_quota_metrics(text, self.worker, self.tenants, self.state, "flows", 66, 64)

        for key, bad in {
            "lease_active": 0, 'collection_success,collector="stats"': 0, 'collection_success,collector="maps"': 0,
            'map_capacity,map="tc_svc_fwd"': 200, 'map_entries,map="tc_svc_fwd"': 0,
            'node_reserve,resource="reservations"': 0, 'node_usage,resource="flows"': 10,
            'tenant_usage,tenant="blue",resource="flows"': 68,
            'tenant_drops_total,tenant="blue",resource="flows"': 0,
            'tenant_limit,tenant="blue",resource="flows"': 8192,
            'tenant_usage,tenant="red",resource="flows"': 0,
            'tenant_reserve,tenant="red",resource="reservations"': "NaN",
        }.items():
            with self.subTest(key=key):
                self.assertIn(key, self.samples)
                verify(self.render({key: bad}))
        text = self.render()
        verify(text.replace(self.worker, "other"))
        verify(text.replace('tenant="red"', 'tenant="other"'))
        verify(text + "\n" + text)

    def test_poll_worker_loopback_until_metrics_refresh(self):
        stale = self.render({'map_entries,map="tc_svc_fwd"': 0})
        with patch.object(quota.subprocess, "check_output", side_effect=[stale, self.render()]) as run, \
                patch.object(quota.time, "sleep") as pause, patch("builtins.print"):
            quota.wait_for_metrics(self.worker, 9965, self.tenants, self.state, "flows", 66, 64)
        pause.assert_called_once()
        self.assertEqual(run.call_count, 2)
        self.assertEqual(run.call_args.args[0], ["docker", "exec", self.worker, "curl", "--noproxy", "*",
                                                "-fsS", "--max-time", "5", "http://127.0.0.1:9965/metrics"])

    def test_persistent_collector_failure_times_out(self):
        broken = self.render({'collection_success,collector="maps"': 0})
        with patch.object(quota.subprocess, "check_output", return_value=broken), \
                patch.object(quota.time, "monotonic", side_effect=[0, 46]), \
                self.assertRaisesRegex(RuntimeError, "did not converge.*collection_success"):
            quota.wait_for_metrics(self.worker, 9965, self.tenants, self.state, "flows", 66, 64)


class QuotaDNSTest(unittest.TestCase):
    def probe(self, udp_ip=API, tcp_ip=API):
        target = ("10.96.0.20", 8080)
        echo_udp = Mock(type=socket.SOCK_DGRAM)
        echo_udp.recvfrom.return_value = (b"held-udp\n", target)
        echo_tcp = Mock(type=socket.SOCK_STREAM)
        echo_tcp.recv.return_value = b"held-tcp\n"
        echo_tcp.getpeername.return_value = target

        def resolver(port, ip, tcp):
            sock = Mock()
            sock.getsockname.return_value = (CLIENT, port)

            def answer(query):
                sock.connect.assert_called_once_with((DNS, 53))
                if tcp:
                    self.assertEqual(struct.unpack_from("!H", query)[0], len(query) - 2)
                    query = query[2:]
                name = b"".join(bytes([len(label)]) + label for label in b"kubernetes.default.svc.cluster.local.".split(b"."))
                self.assertEqual(query[12:], name + struct.pack("!HH", 1, 1))
                response = query[:2] + struct.pack("!5H", 0x8580, 1, 1, 0, 0) + query[12:]
                response += (b"\xc0\x0c" if tcp else name) + struct.pack("!HHIH", 1, 1, 5, 4) + socket.inet_aton(ip)
                if tcp:
                    sock.makefile.return_value = io.BytesIO(struct.pack("!H", len(response)) + response)
                else:
                    sock.recv.return_value = response

            sock.sendall.side_effect = answer
            return sock

        sockets = [echo_udp, resolver(40001, udp_ip, False), resolver(40002, tcp_ip, True)]
        with patch.object(socket, "socket", side_effect=sockets), patch.object(socket, "create_connection", return_value=echo_tcp), \
                patch.object(sys, "argv", ["probe", target[0], "held", DNS, API]), \
                patch.object(sys, "stdin", io.StringIO("dns\n")), patch.object(sys, "stdout", io.StringIO()) as output:
            exec(quota.CLIENT, {})
        self.assertEqual(output.getvalue().splitlines(), ["ready", "40001 40002"])

    def test_require_kubernetes_answer_on_both_transports(self):
        self.probe()
        for transport in ("udp_ip", "tcp_ip"):
            with self.subTest(transport=transport), self.assertRaisesRegex(RuntimeError, "Kubernetes A record"):
                self.probe(**{transport: "10.96.0.2"})

    def test_fresh_mappings_and_charges_above_either_limit(self):
        flows = [{"protocol": proto, "client": f"{CLIENT}:{port}", "frontend": f"{DNS}:53"}
                 for port, proto in enumerate(("udp", "tcp", "udp", "tcp"), start=40001)]
        for active, reserved in ((64, 64), (30, 96)):
            def state(n, **changes):
                usage = {"flows": active + n, "reservations": reserved + n, "flowDrops": 5, "reservationDrops": 3}
                return {"tenantQuotas": {"blue": {**usage, **changes}}, "flows": flows[:n],
                        "nodeQuota": {**usage, "flowDrops": 0, "reservationDrops": 0},
                        "tenantInfrastructureReserve": {"flowLimit": 256, "reservationLimit": 512},
                        "nodeInfrastructureReserve": {"flowLimit": 4096, "reservationLimit": 8192},
                        "counters": {"flow_expired": 0}}

            quota.check_dns_admission(state(0), state(2), "blue", CLIENT, DNS, "40001 40002")
            quota.check_dns_admission(state(2), state(4), "blue", CLIENT, DNS, "40003 40004")
            # One stale DNS mapping and another unrelated flow were
            # collected between samples. Both reservations remain held.
            cleaned = {**state(4, flows=active + 2), "flows": flows[1:], "counters": {"flow_expired": 2}}
            quota.check_dns_admission(state(2), cleaned, "blue", CLIENT, DNS, "40003 40004", held_flows=active)
            with self.assertRaises(RuntimeError):
                quota.check_dns_admission(state(2), cleaned, "blue", CLIENT, DNS, "40003 40004", held_flows=active + 1)
            for key, value in (("flows", active + 1), ("reservations", active + 1), ("flowDrops", 1), ("reservationDrops", 1)):
                broken = state(4)
                broken["nodeQuota"][key] = value
                with self.subTest(key=key), self.assertRaisesRegex(RuntimeError, "node accounting"):
                    quota.check_dns_admission(state(2), broken, "blue", CLIENT, DNS, "40003 40004", held_flows=active)
            for bad in (state(3), state(4, flows=active + 2), state(4, reservations=reserved + 2),
                        state(4, flowDrops=6), state(4, reservationDrops=4), {**state(4), "flows": flows[:2]}):
                with self.subTest(bad=bad), self.assertRaises(RuntimeError):
                    quota.check_dns_admission(state(2), bad, "blue", CLIENT, DNS, "40003 40004")
