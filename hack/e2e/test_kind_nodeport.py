"""Offline checks for the release runner's external virtual API probe."""

import importlib.util
import json
from pathlib import Path
import ssl
import subprocess
import tempfile
import unittest
from unittest.mock import patch


SPEC = importlib.util.spec_from_file_location("nodeport", Path(__file__).with_name("kind-nodeport.py"))
probe = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(probe)


class NodePortTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.stage = Path(directory.name)
        self.vip = "172.18.0.4"
        self.endpoint = f"https://{self.vip}:31202"
        self.response = {"tenant": "blue", "namespace": "misokube-blue", "endpoint": self.endpoint,
                         "kubeconfig": "private kubeconfig"}
        self.cluster = {"server": self.endpoint, "certificate-authority-data": "Y2E="}
        self.user = {"client-certificate-data": "client cert", "client-key-data": "private key"}
        self.port = {"name": "https", "protocol": "TCP", "port": 443, "nodePort": 31202}
        self.config = {"clusters": [{"cluster": self.cluster}], "users": [{"user": self.user}]}

    def run_check(self, mode="nftables", status=403):
        (self.stage / "blue.json").write_text(json.dumps(self.response))
        cfg = self.stage / "blue.kubeconfig"
        cfg.unlink(missing_ok=True)
        client = ("--kubeconfig", str(cfg))
        commands = {
            ("--context", "kind-lab", "get", "node", "lab-worker", "-o", "json"):
                {"status": {"addresses": [{"type": "InternalIP", "address": self.vip}]}},
            ("--context", "kind-lab", "-n", "misokube-blue", "get", "service", "blue", "-o", "json"):
                {"spec": {"type": "NodePort", "selector": {"app": "vcluster", "release": "blue"},
                          "ports": [{"name": "kubelet", "nodePort": 31201}, self.port]}},
            (*client, "config", "view", "--minify", "--raw", "-o", "json"): self.config,
            (*client, "--request-timeout=3s", "get", "--raw=/api/v1/namespaces/kube-system"):
                {"kind": "Namespace", "metadata": {"name": "kube-system"}},
        }
        with patch.object(probe, "kubectl", side_effect=lambda *cmd: commands[cmd]) as kube, \
                patch.object(probe.ssl, "SSLContext") as tls, patch.object(probe.http.client, "HTTPSConnection") as remote:
            remote.return_value.getresponse.return_value.status = status
            result = probe.check("kind-lab", "blue", self.stage, mode)
            self.assertEqual(kube.call_count, 4)
            tls.assert_called_once_with(ssl.PROTOCOL_TLS_CLIENT)
            tls.return_value.load_verify_locations.assert_called_once_with(cadata="ca")
            tls.return_value.load_cert_chain.assert_not_called()
            remote.assert_called_once_with(self.vip, 31202, context=tls.return_value, timeout=5)
            remote.return_value.request.assert_called_once_with("GET", "/api/v1/namespaces/kube-system")
            return result

    def test_external_read_and_denial(self):
        for mode, status in (("iptables", 401), ("nftables", 403), ("none", 403)):
            self.assertEqual(self.run_check(mode, status), {
                "tenant": "blue", "proxy_mode": mode, "target": "worker-primary-ipv4",
                "https_nodeport_verified": True, "authenticated_read": True, "anonymous_status": status,
            })

    def test_require_concrete_proxy_mode(self):
        for mode in ("", "auto", "unknown"):
            with self.subTest(mode=mode), self.assertRaisesRegex(ValueError, "unknown kube-proxy mode"):
                self.run_check(mode)

    def test_reject_unsafe_or_mismatched_target(self):
        for obj, change in (
                (self.response, {"tenant": "red"}),
                (self.response, {"endpoint": "https://127.0.0.1:31202"}),
                (self.port, {"nodePort": 31203}),
                (self.cluster, {"server": "https://172.18.0.4:31201"}),
                (self.cluster, {"proxy-url": "https://other.invalid"}),
                (self.cluster, {"tls-server-name": "localhost"}),
                (self.cluster, {"insecure-skip-tls-verify": True}),
                (self.user, {"exec": {"command": "external"}}),
                (self.user, {"client-key-data": ""})):
            with self.subTest(change=change), patch.dict(obj, change), self.assertRaises(ValueError):
                self.run_check()

    def test_reject_anonymous_access_or_unrelated_failure(self):
        for status in (200, 302, 404, 503):
            with self.subTest(status=status), self.assertRaises(ValueError):
                self.run_check(status=status)

    def test_kubectl_bypasses_proxy_and_keeps_output_private(self):
        with patch.object(subprocess, "run") as run:
            run.return_value.stdout = b"{}"
            probe.kubectl("config", "view")
            args = run.call_args.kwargs
            self.assertTrue(args["capture_output"] and args["check"])
            self.assertEqual((args["env"]["NO_PROXY"], args["env"]["no_proxy"]), ("*", "*"))
