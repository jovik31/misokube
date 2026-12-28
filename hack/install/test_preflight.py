"""Exercise the direct installer's proxy gate with an offline API fixture."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class ProxyModeTests(unittest.TestCase):
    def test_require_the_selected_mode(self):
        with tempfile.TemporaryDirectory() as work:
            kubectl = Path(work) / "kubectl"
            kubectl.write_text("""#!/bin/sh
case " $* " in
    *" get nodes "*) echo '{"items":[{"metadata":{"name":"node"},"status":{"nodeInfo":{"architecture":"amd64","operatingSystem":"linux"}},"spec":{"podCIDR":"10.244.1.0/24"}}]}' ;;
    *" get service kubernetes "*) echo '{"spec":{"clusterIP":"10.96.0.1"}}' ;;
    *" get servicecidr kubernetes "*) echo '{"spec":{"cidrs":["10.96.0.0/16"]}}' ;;
    *" get configmap kube-proxy "*) printf '%s' "$PROXY_CONFIG" ;;
    *" get "*) echo '{"items":[]}' ;;
    *) exit 99 ;;
esac
""")
            kubectl.chmod(0o700)
            for expected, config, observed in (
                (None, 'mode: ""', "iptables"),
                (None, "mode: iptables", "iptables"),
                (None, "mode: nftables", "nftables"),
                ("auto", "mode: iptables\nnftables:\n  masqueradeBit: null", "iptables"),
                ("auto", "mode: nftables", "nftables"),
                ("", "mode: nftables", "nftables"),
                (None, "clusterCIDR: 10.244.0.0/16", "iptables"),
                ("auto", 'mode: nftables\nclusterCIDR: "10.244.0.0/16"', "nftables"),
                ("auto", 'clusterCIDR: ""\nmode: iptables', "iptables"),
                ("auto", '{"mode":"iptables","clusterCIDR":null}', "iptables"),
                ("auto", "mode: null\nclusterCIDR: ~", "iptables"),
                ("auto", 'mode: "null"', None),
                (None, "clusterCIDR: 192.168.0.0/16", None),
                ("auto", "mode: nftables\nclusterCIDR: 192.168.0.0/16", None),
                ("iptables", '{"mode":"iptables","clusterCIDR":"192.168.0.0/16"}', None),
                ("nftables", "mode: nftables\nclusterCIDR:\n  192.168.0.0/16", None),
                ("iptables", "mode: iptables", "iptables"),
                ("nftables", 'iptables:\n  masqueradeBit: 14\nmode: "nftables" # native', "nftables"),
                ("nftables", '{"mode":"nftables"}', "nftables"),
                ("nftables", "clusterCIDR: 10.244.0.0/16", None),
                ("auto", "mode: auto", None),
                ("auto", "mode: ipvs", None),
                (None, "mode: [nftables]", None),
                ("auto", '{"mode":false}', None),
                ("auto", '{"mode":', None),
                ("auto", "{}", None),
                ("invalid", "mode: iptables", None),
                ("iptables", "mode: nftables", None),
                ("nftables", "mode: iptables", None),
                ("nftables", "mode: ''", None),
                ("ipvs", "mode: ipvs", None),
                (None, "mode: ipvs", None),
                (None, "mode: nftables\nmode: iptables", None),
                (None, "mode:\n  nftables", None),
                (None, "mode:nftables", None),
                (None, "mode: iptables#invalid", None),
                (None, '{"mode":"nftables","mode":"iptables"}', None),
                (None, "", None),
            ):
                with self.subTest(expected=expected, config=config):
                    env = {"PATH": work + os.pathsep + os.environ["PATH"],
                           "PROXY_CONFIG": json.dumps({"data": {"config.conf": config}})}
                    if expected is not None:
                        env["MISOKUBE_KUBE_PROXY_MODE"] = expected
                    result = subprocess.run(["bash", Path(__file__).with_name("preflight.sh"), "offline", "10.244.0.0/16"],
                                            text=True, capture_output=True, env=env)
                    self.assertEqual(result.returncode == 0, observed is not None, result.stderr)
                    if observed is not None:
                        self.assertIn(f"kube-proxy mode {observed}", result.stdout)
                    else:
                        self.assertRegex(result.stderr, "kube-proxy|MISOKUBE_KUBE_PROXY_MODE")
