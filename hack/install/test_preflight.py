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
            for expected, config, allow in (
                (None, 'mode: ""', True),
                (None, "clusterCIDR: 10.244.0.0/16", True),
                ("iptables", "mode: iptables", True),
                ("nftables", 'iptables:\n  masqueradeBit: 14\nmode: "nftables" # native', True),
                ("nftables", '{"mode":"nftables"}', True),
                (None, "mode: nftables", False),
                ("iptables", "mode: nftables", False),
                ("nftables", "mode: iptables", False),
                ("nftables", "mode: ''", False),
                ("ipvs", "mode: ipvs", False),
                (None, "mode: ipvs", False),
                (None, "mode: nftables\nmode: iptables", False),
                (None, "mode:\n  nftables", False),
                (None, "mode: iptables#invalid", False),
                (None, '{"mode":"nftables","mode":"iptables"}', False),
                (None, "", False),
            ):
                with self.subTest(expected=expected, config=config):
                    env = {"PATH": work + os.pathsep + os.environ["PATH"],
                           "PROXY_CONFIG": json.dumps({"data": {"config.conf": config}})}
                    if expected is not None:
                        env["MISOKUBE_KUBE_PROXY_MODE"] = expected
                    result = subprocess.run(["bash", Path(__file__).with_name("preflight.sh"), "offline", "10.244.0.0/16"],
                                            text=True, capture_output=True, env=env)
                    self.assertEqual(result.returncode == 0, allow, result.stderr)
                    if not allow:
                        self.assertRegex(result.stderr, "kube-proxy|MISOKUBE_KUBE_PROXY_MODE")
