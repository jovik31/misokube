"""Check lab isolation and native kube-proxy evidence without a cluster."""

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import yaml


SPEC = importlib.util.spec_from_file_location("proxy", Path(__file__).with_name("kind-nftables.py"))
proxy = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(proxy)
ROOT = Path(__file__).resolve().parents[2]
CONFIG = ROOT / "config" / "cluster"


class KindProvisioningTest(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.work = Path(work.name)
        self.env = {"PATH": f"{self.work}:{os.environ['PATH']}", "TMPDIR": work.name}
        # Record the rendered profile while the temporary file still exists.
        for tool in ("kind", "docker"):
            stub = self.work / tool
            stub.write_text("""#!/bin/bash
set -eu
echo "${0##*/} $*" >> "$TMPDIR/calls"
case "${0##*/} $1 $2" in
    'kind get clusters') echo "${EXISTING:-}" ;;
    'kind create cluster')
        while [[ $1 != --config ]]; do shift; done
        cp "$2" "$TMPDIR/profile" ;;
    'docker build -f') ;;
    *) exit 99 ;;
esac
""")
            stub.chmod(0o755)

    def make(self, *args, **env):
        return subprocess.run(["make", *args], env={**self.env, **env}, cwd=ROOT,
                              text=True, capture_output=True, timeout=10)

    def test_local_profiles_keep_tools_and_match_release(self):
        release = yaml.safe_load((CONFIG / "kind_cluster_release.yaml").read_text())
        image = release["nodes"][0]["image"]
        self.assertRegex(image, r"^kindest/node:v1\.36\.4@sha256:[0-9a-f]{64}$")
        dockerfile = (ROOT / "hack/e2e/kind-node/Dockerfile").read_text()
        self.assertEqual(dockerfile.splitlines()[0], f"FROM {image}")
        for tool in ("nftables", "iptables", "conntrack", "tcpdump", "bpftool"):
            self.assertIn(tool, dockerfile.split())
        for name, workers in (("deployment", 2), ("scale", 3), ("nftables", 2)):
            with self.subTest(profile=name):
                profile = yaml.safe_load((CONFIG / f"kind_cluster_{name}.yaml").read_text())
                self.assertEqual(profile["networking"], {"disableDefaultCNI": True, "kubeProxyMode": "nftables"})
                expected_image = image if name == "nftables" else "kind-node-nettool:v1.36.4"
                self.assertEqual(profile["nodes"], [
                    {"role": role, "image": expected_image} for role in ["control-plane"] + ["worker"] * workers
                ])

    def test_default_and_explicit_fallback(self):
        for args, mode in (([], "nftables"), (["MISOKUBE_KUBE_PROXY_MODE=iptables"], "iptables"),
                           (["MISOKUBE_KUBE_PROXY_MODE=none"], "none")):
            result = self.make("kind-cluster", *args)
            self.assertEqual(result.returncode, 0, result.stderr)
            profile = yaml.safe_load((self.work / "profile").read_text())
            self.assertEqual(profile["networking"]["kubeProxyMode"], mode)
            self.assertTrue(profile["networking"]["disableDefaultCNI"])
        calls = (self.work / "calls").read_text()
        self.assertIn("-t kind-node-nettool:v1.36.4 ", calls)
        self.assertNotIn("--image", calls)

    def test_custom_profile_and_image(self):
        custom = self.work / "custom cluster.yaml"
        original = "kind: Cluster\nnodes: [{role: control-plane, image: custom:v2}]\nnetworking: {kubeProxyMode: iptables}\n"
        custom.write_text(original)
        result = self.make("kind-cluster", KIND_CONFIG=str(custom))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.work / "profile").read_text(), original)
        self.assertNotIn("--image", (self.work / "calls").read_text())
        result = self.make("kind-cluster", KIND_CONFIG=str(custom), KIND_NODE_IMG="lab:override",
                           MISOKUBE_KUBE_PROXY_MODE="nftables")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(custom.read_text(), original)
        expected = yaml.safe_load(original)
        expected["networking"]["kubeProxyMode"] = "nftables"
        self.assertEqual(yaml.safe_load((self.work / "profile").read_text()), expected)
        calls = (self.work / "calls").read_text()
        self.assertIn("--image lab:override", calls)
        self.assertIn("-t lab:override ", calls)

    def test_existing_cluster_is_left_alone(self):
        result = self.make("kind-cluster", EXISTING="other\nmisokube-cluster", MISOKUBE_KUBE_PROXY_MODE="iptables")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.work / "calls").read_text(), "kind get clusters\n")

    def test_invalid_mode_never_builds_creates_or_deletes(self):
        for target in ("kind-cluster", "kind-cluster-reset", "kind-e2e-test"):
            result = self.make(target, MISOKUBE_KUBE_PROXY_MODE="ipvs")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("MISOKUBE_KUBE_PROXY_MODE", result.stderr)
        self.assertEqual((self.work / "calls").read_text(), "kind get clusters\n")

    def test_release_render_changes_only_mode(self):
        profile = CONFIG / "kind_cluster_release.yaml"
        expected = yaml.safe_load(profile.read_text())
        for mode in ("nftables", "iptables", "none"):
            result = subprocess.run(["python3", "hack/e2e/kind-proxy-config.py", profile],
                                    cwd=ROOT, env={**self.env, "MISOKUBE_KUBE_PROXY_MODE": mode},
                                    text=True, capture_output=True, check=True, timeout=10)
            expected["networking"]["kubeProxyMode"] = mode
            self.assertEqual(yaml.safe_load(result.stdout), expected)

    def test_proxy_free_apply_uses_direct_api_before_service_startup(self):
        stub = self.work / "kubectl"
        stub.write_text("""#!/bin/sh
set -eu
case " $* " in
    *" get nodes "*) echo '{"items":[{"metadata":{"name":"node"},"status":{"nodeInfo":{"architecture":"amd64","operatingSystem":"linux"}},"spec":{"podCIDR":"10.244.1.0/24"}}]}' ;;
    *" get service kubernetes "*) echo '{"spec":{"clusterIP":"10.96.0.1"}}' ;;
    *" get servicecidr kubernetes "*) echo '{"spec":{"cidrs":["10.96.0.0/16"]}}' ;;
    *" get daemonset kube-proxy "*) printf '%s' "${PROXY_DAEMONSET:-}" ;;
    *" get pods -l k8s-app=kube-proxy "*) printf '%s' "${PROXY_PODS:-}" ;;
    *" get configmap kube-proxy "*) exit 99 ;;
    *" get endpointslice kubernetes "*) echo "192.0.2.3 6443" ;;
    *" get deployment/local-path-provisioner "*) ;;
    *" get "*) echo '{"items":[]}' ;;
    *" apply -f "*) cp "$5" "$TMPDIR/applied" ;;
    *) exit 99 ;;
esac
""")
        stub.chmod(0o755)
        # Record the nested make invocation that would write the platform
        # manifests and TLS credentials, without touching a real cluster.
        install = self.work / "install"
        install.write_text('#!/bin/sh\necho "$*" > "$TMPDIR/installed"\n')
        install.chmod(0o755)
        args = ("kind-apply", "EXISTING=misokube-cluster", f"MAKE={install}", "MISOKUBE_KUBE_PROXY_MODE=none")
        applied = self.work / "applied"
        for conflict in ("PROXY_DAEMONSET", "PROXY_PODS"):
            result = self.make(*args, **{conflict: "kube-proxy"})
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("requires a cluster without kube-proxy", result.stderr)
            self.assertFalse(applied.exists())
            self.assertFalse((self.work / "installed").exists())
        result = self.make(*args)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("kind-install-manifests kind-webhook-tls", (self.work / "installed").read_text())
        objects = yaml.safe_load_all(applied.read_text())
        env = {obj["metadata"]["name"]: {e["name"]: e.get("value")
               for e in obj["spec"]["template"]["spec"]["containers"][0]["env"]}
               for obj in objects if obj["kind"] in ("DaemonSet", "Deployment")}
        self.assertEqual(env["daemon"]["MISOKUBE_KUBE_PROXY_MODE"], "none")
        for name in ("daemon", "orchestrator"):
            self.assertEqual(env[name]["KUBERNETES_SERVICE_HOST"], "192.0.2.3")
            self.assertEqual(env[name]["KUBERNETES_SERVICE_PORT"], "6443")


class NftablesLabTest(unittest.TestCase):
    def setUp(self):
        self.nodes = ["lab-control-plane", "lab-worker", "lab-worker2"]
        self.commands = {
            ("kind", "get", "nodes", "--name", "lab"): "\n".join(self.nodes),
            ("kubectl", "--context", "kind-lab", "get", "nodes", "-o", "json"):
                json.dumps({"items": [{"metadata": {"name": name}} for name in self.nodes]}),
            ("kubectl", "--context", "kind-lab", "get", "configmap", "kube-proxy", "-n", "kube-system", "-o", "json"):
                json.dumps({"data": {"config.conf": 'mode: "nftables"'}}),
        }
        for node in self.nodes:
            self.fixture(node, "map", "kube-proxy", "service-ips", elem=["entry"])
            self.fixture(node, "chain", "kube-proxy", "nat-prerouting", type="nat", hook="prerouting", prio=-100)
            self.fixture(node, "chain", "misokube_service", "prerouting", type="filter", hook="prerouting", prio=-90)

    def fixture(self, node, kind, table, name, **details):
        key = ("docker", "exec", node, "nft", "-j", "list", kind, "ip", table, name)
        obj = {"family": "ip", "table": table, "name": name, **details}
        self.commands[key] = json.dumps({"nftables": [{"metainfo": {}}, {kind: obj}]})

    def test_verify_every_node(self):
        with patch.object(proxy, "run", side_effect=lambda *cmd: self.commands[cmd]), patch("builtins.print"):
            proxy.check("lab")
            for key, raw in self.commands.items():
                if key[:3] != ("docker", "exec", "lab-worker2"):
                    continue
                data = json.loads(raw)
                item = data["nftables"][1]
                if "chain" in item:
                    item["chain"]["prio"] = -110
                else:
                    item["map"]["elem"] = []
                with self.subTest(object=key[-1]), patch.dict(self.commands, {key: json.dumps(data)}):
                    with self.assertRaises(ValueError):
                        proxy.check("lab")

    def test_reject_wrong_mode_or_cluster_before_docker(self):
        def stub(*cmd):
            self.assertNotEqual(cmd[0], "docker")
            return self.commands[cmd]

        with patch.object(proxy, "run", side_effect=stub):
            for key, raw in self.commands.items():
                if key[0] != "kubectl":
                    continue
                bad = raw.replace("nftables", "iptables").replace("lab-worker2", "other")
                with self.subTest(resource=key[4]), patch.dict(self.commands, {key: bad}), self.assertRaises(ValueError):
                    proxy.check("lab")
