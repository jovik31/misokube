"""Exercise the quota client's DNS exchanges and accounting without a cluster."""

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
