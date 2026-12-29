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


class ProxyFreePreflightTests(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.calls = Path(work.name) / "calls"
        self.env = {"PATH": work.name + os.pathsep + os.environ["PATH"], "CALLS": str(self.calls),
                    "MISOKUBE_KUBE_PROXY_MODE": "none"}
        kubectl = Path(work.name) / "kubectl"
        kubectl.write_text("""#!/bin/sh
set -eu
echo "$*" >> "$CALLS"
case "$*" in
    "kustomize "*) exit 0 ;; # Offline render. test-chart.sh exercises the actual renderer.
    "--context offline -n default get daemonset daemon "*) exit 0 ;;
    "--context offline --request-timeout=15s "*) shift 3 ;;
    *) exit 99 ;;
esac
case "$*" in
    "get nodes -o json") echo '{"items":[{"metadata":{"name":"node"},"status":{"nodeInfo":{"architecture":"amd64","operatingSystem":"linux"}},"spec":{"podCIDR":"10.244.1.0/24"}}]}' ;;
    "-n default get service kubernetes -o json") echo '{"spec":{"clusterIP":"10.96.0.1"}}' ;;
    "get servicecidr kubernetes -o json") echo '{"spec":{"cidrs":["10.96.0.0/16"]}}' ;;
    "-n kube-system get daemonset kube-proxy --ignore-not-found -o name")
        printf '%s' "${DAEMONSET:-}"
        exit "${DAEMONSET_STATUS:-0}" ;;
    "-n kube-system get pods -l k8s-app=kube-proxy -o name")
        printf '%s' "${PODS:-}"
        exit "${PODS_STATUS:-0}" ;;
    "-n kube-system get configmap kube-proxy -o json") exit 42 ;;
    "get "*) echo '{"items":[]}' ;;
    *) exit 99 ;;
esac
""")
        kubectl.chmod(0o700)

    def preflight(self, cidr="10.244.0.0/16", **env):
        return subprocess.run(["bash", Path(__file__).with_name("preflight.sh"), "offline", cidr],
                              text=True, capture_output=True, env={**self.env, **env}, timeout=10)

    def test_only_explicit_none_allows_missing_proxy_config(self):
        result = self.preflight()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("kube-proxy mode none", result.stdout)
        calls = self.calls.read_text()
        self.assertIn("-n kube-system get daemonset kube-proxy", calls)
        self.assertIn("-n kube-system get pods -l k8s-app=kube-proxy", calls)
        self.assertNotIn("configmap", calls)
        for mode in ("", "auto", "iptables", "nftables"):
            with self.subTest(mode=mode):
                result = self.preflight(MISOKUBE_KUBE_PROXY_MODE=mode)
                self.assertEqual(result.returncode, 42, result.stderr)

    def test_proxy_check_api_errors_never_mean_absent(self):
        for failure in ("DAEMONSET_STATUS", "PODS_STATUS"):
            with self.subTest(failure=failure):
                result = self.preflight(**{failure: "43"})
                self.assertEqual(result.returncode, 43, result.stderr)
                self.assertNotIn("preflight passed", result.stdout)

    def test_proxy_free_mode_still_validates_networks(self):
        for cidr, message in (("10.0.0.0/8", "Service CIDR"), ("10.245.0.0/16", "outside")):
            with self.subTest(cidr=cidr):
                result = self.preflight(cidr)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(message, result.stderr)

    def test_production_apply_stops_before_bootstrap_on_proxy_conflict(self):
        env = dict(self.env, MISOKUBE_POD_CIDR="10.244.0.0/16", VCLUSTER_HOST_API_IP="192.0.2.3",
                   VCLUSTER_EXTERNAL_HOST="tenants.example.org")
        for index, name in enumerate(("DAEMON", "ORCHESTRATOR", "CNI", "TENANT_API"), 1):
            env[f"MISOKUBE_{name}_IMAGE"] = f"example/misokube@sha256:{index:064x}"
        for resource in ("DAEMONSET", "PODS"):
            with self.subTest(resource=resource):
                result = subprocess.run(["bash", Path(__file__).with_name("production.sh"), "apply", "offline"],
                                        env={**env, resource: "kube-proxy"}, text=True, capture_output=True, timeout=10)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("requires a cluster without kube-proxy", result.stderr)
                calls = self.calls.read_text()
                self.assertNotIn("get secret", calls)
                self.assertNotIn(" apply ", calls)
