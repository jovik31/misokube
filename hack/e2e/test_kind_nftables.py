"""Check lab isolation and proxy mode evidence without a cluster."""

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import yaml


SPEC = importlib.util.spec_from_file_location("proxy", Path(__file__).with_name("kind-nftables.py"))
proxy = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(proxy)
EBPF_SPEC = importlib.util.spec_from_file_location("ebpf", Path(__file__).with_name("kind-ebpf.py"))
ebpf = importlib.util.module_from_spec(EBPF_SPEC)
with patch.object(sys, "path", [str(Path(__file__).parent), *sys.path]):
    import kind_egress
    from test_service_status import status_fixture
    EBPF_SPEC.loader.exec_module(ebpf)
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

    def proxy_free_apply_args(self):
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
    *" -n default get endpointslice kubernetes "*) printf '%s' "${API_ENDPOINT-192.0.2.3 7443}" ;;
    *" get deployment/local-path-provisioner "*) touch "$TMPDIR/storage" ;;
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
        return "kind-apply", "EXISTING=misokube-cluster", f"MAKE={install}", "MISOKUBE_KUBE_PROXY_MODE=none"

    def test_proxy_free_apply_rejects_conflicting_workloads_before_bootstrap(self):
        args = self.proxy_free_apply_args()
        for conflict in ("PROXY_DAEMONSET", "PROXY_PODS"):
            with self.subTest(conflict=conflict):
                result = self.make(*args, **{conflict: "kube-proxy"})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("requires a cluster without kube-proxy", result.stderr)
                for step in ("installed", "storage", "applied"):
                    self.assertFalse((self.work / step).exists(), step)

    def test_proxy_free_apply_rejects_invalid_api_endpoints(self):
        args = self.proxy_free_apply_args()
        for endpoint in ("", "192.0.2.3", "::1 6443", "0.0.0.0 6443", "127.0.0.1 6443",
                         "169.254.1.1 6443", "224.0.0.1 6443", "255.255.255.255 6443", "192.0.2.3 0",
                         "192.0.2.3 65536", "192.0.2.3 +6443", "192.0.2.3 6443 extra"):
            with self.subTest(endpoint=endpoint):
                result = self.make(*args, API_ENDPOINT=endpoint)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertFalse((self.work / "installed").exists())
                self.assertFalse((self.work / "storage").exists())
                self.assertFalse((self.work / "applied").exists())

    def test_proxy_free_apply_uses_discovered_host_and_port(self):
        result = self.make(*self.proxy_free_apply_args())
        self.assertEqual(result.returncode, 0, result.stderr)
        applied = self.work / "applied"
        self.assertIn("kind-install-manifests kind-webhook-tls", (self.work / "installed").read_text())
        # Compare the complete runtime to catch lost readiness probes,
        # admission settings, existing env, duplicate overrides and other drift.
        original = list(yaml.safe_load_all((CONFIG / "local_daemon.yaml").read_text()))
        for obj in original:
            if obj["kind"] not in ("DaemonSet", "Deployment"):
                continue
            container = obj["spec"]["template"]["spec"]["containers"][0]
            env = container["env"]
            env.extend([{"name": "KUBERNETES_SERVICE_HOST", "value": "192.0.2.3"},
                        {"name": "KUBERNETES_SERVICE_PORT", "value": "7443"}])
            if obj["metadata"]["name"] == "daemon":
                for probe, failures in (("startupProbe", 36), ("livenessProbe", 3)):
                    self.assertNotIn(probe, container)
                    container[probe] = {
                        "exec": {"command": ["/daemon", "--check-live"]}, "periodSeconds": 5, "timeoutSeconds": 2,
                        "failureThreshold": failures, "terminationGracePeriodSeconds": 2,
                    }
                env.extend([{"name": "MISOKUBE_KUBE_PROXY_MODE", "value": "none"},
                            {"name": "MISOKUBE_SERVICE_TENANT_FLOW_LIMIT", "value": "8192"},
                            {"name": "MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT", "value": "16384"}])
        self.assertEqual(list(yaml.safe_load_all(applied.read_text())), original)

    def test_proxy_free_apply_validates_tenant_limits_before_bootstrap(self):
        args = self.proxy_free_apply_args()
        for flows, reservations in (("0", "1"), ("65536", "131071"), ("1", "131072"), ("2", "1"), ("1", "bad")):
            with self.subTest(flows=flows, reservations=reservations):
                result = self.make(*args, MISOKUBE_SERVICE_TENANT_FLOW_LIMIT=flows,
                                   MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT=reservations)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("MISOKUBE_SERVICE_TENANT_", result.stderr)
                for step in ("installed", "storage", "applied"):
                    self.assertFalse((self.work / step).exists(), step)
        result = self.make(*args, MISOKUBE_SERVICE_TENANT_FLOW_LIMIT="1", MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        daemon = next(obj for obj in yaml.safe_load_all((self.work / "applied").read_text()) if obj["kind"] == "DaemonSet")
        env = daemon["spec"]["template"]["spec"]["containers"][0]["env"]
        self.assertEqual([e["value"] for e in env if e["name"].startswith("MISOKUBE_SERVICE_TENANT_")], ["1", "1"])

    def test_proxy_free_metrics_port_is_optional_and_validated_before_bootstrap(self):
        args = self.proxy_free_apply_args()
        for port in ("-1", "1", "1023", "65536", "01024", "1234.5", "true", "bad"):
            with self.subTest(port=port):
                result = self.make(*args, MISOKUBE_SERVICE_METRICS_PORT=port)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("MISOKUBE_SERVICE_METRICS_PORT", result.stderr)
                for step in ("installed", "storage", "applied"):
                    self.assertFalse((self.work / step).exists(), step)
        for port in ("0", "1024", "65535"):
            with self.subTest(port=port):
                result = self.make(*args, MISOKUBE_SERVICE_METRICS_PORT=port)
                self.assertEqual(result.returncode, 0, result.stderr)
                items = list(yaml.safe_load_all((self.work / "applied").read_text()))
                daemon = next(item for item in items if item["kind"] == "DaemonSet")
                env = daemon["spec"]["template"]["spec"]["containers"][0]["env"]
                expected = [] if port == "0" else [port]
                self.assertEqual([e["value"] for e in env if e["name"] == "MISOKUBE_SERVICE_METRICS_PORT"], expected)

    def test_agent_restart_requires_an_explicit_proxy_free_kind_test(self):
        for context, flags in (("kind-lab", []), ("production", ["--ebpf"])):
            with self.subTest(context=context):
                result = subprocess.run(["python3", "hack/e2e/service-policy.py", "--context", context,
                                         "--restart-agents", *flags], env=self.env, cwd=ROOT,
                                        text=True, capture_output=True, timeout=10)
                self.assertEqual(result.returncode, 2)
                self.assertIn("--restart-agents requires --ebpf", result.stderr)


class EbpfLabTest(unittest.TestCase):
    def setUp(self):
        nodes = ["lab-control-plane", "lab-worker", "lab-worker2"]
        self.api = "10.96.0.1"
        self.responses = {
            "kind": "\n".join(nodes),
            "nodes": json.dumps({"items": [{"metadata": {"name": name}} for name in nodes]}),
            "daemonset": "", "pods": "", "kubernetes": self.api, "kube-dns": "10.96.0.10",
        }
        for node in nodes:
            for name in ebpf.SERVICE_MAPS:
                self.responses[node, name] = json.dumps({"id": 23, "name": name})
            for dev, name in (("lo/ingress", "misokube_svc_host"), ("eth0/ingress", "misokube_svc_edge"),
                              ("eth0/egress", "misokube_svc_masq")):
                self.responses[node, dev] = json.dumps([
                    {"protocol": "ip", "kind": "bpf", "pref": 19787},
                    {"protocol": "ip", "kind": "bpf", "pref": 19787,
                     "options": {"bpf_name": name, "direct-action": True, "handle": "0x4d4b"}}])
            for probe, output in {"tables": "table ip unrelated", "iptables-save": "",
                                  "tc_svc_select": '[{"inner_map_id": 41}]', "status": json.dumps(status_fixture()),
                                  "curl": "ok", "+tcp": self.api, "+notcp": self.api}.items():
                self.responses[node, probe] = output

    def respond(self, tool, *args):
        if tool == "kind":
            return self.responses[tool]
        if tool == "kubectl":
            if "app=daemon" in args:
                return "pod/" + args[args.index("--field-selector") + 1].split(",")[0].split("=")[1]
            if "exec" in args:
                self.assertEqual(args[-2:], ("/daemon", "--service-status"))
                return self.responses[args[args.index("exec") + 1].removeprefix("pod/"), "status"]
            return self.responses[args[4] if args[3] == "service" else args[3]]
        self.assertEqual((tool, args[0]), ("docker", "exec"))
        probe = args[2]
        if probe == "nft":
            probe = args[-1]
        if probe == "bpftool":
            probe = Path(args[-1]).name
        if probe == "tc":
            probe = "/".join(args[-2:])
        if probe == "dig":
            probe = args[6]
        return self.responses[args[1], probe]

    def test_require_proxy_absence_before_node_checks(self):
        for key in ("daemonset", "pods", "kind"):
            with self.subTest(key=key), patch.dict(self.responses, {key: "unexpected"}), \
                    patch.object(ebpf, "run", side_effect=self.respond) as run:
                with self.assertRaises(ValueError):
                    ebpf.check("lab")
                self.assertNotIn("docker", [call.args[0] for call in run.call_args_list])

    def test_require_all_node_probes(self):
        with patch.object(ebpf, "run", side_effect=self.respond), patch("builtins.print"):
            ebpf.check("lab")
            invalid = [("tables", "table ip kube-proxy"), ("tables", "table ip misokube_service"),
                       ("iptables-save", ":KUBE-SERVICES - [0:0]"), ("tc_svc_select", "[{}]"),
                       ("iptables-save", "-A POSTROUTING -m comment --comment misokube-pod-egress -j MASQUERADE"),
                       ("lo/ingress", "[]"), ("eth0/ingress", "[]"), ("eth0/egress", "[]"),
                       ("eth0/egress", self.responses["lab-worker2", "eth0/egress"].replace("0x4d4b", "0x1")),
                       ("curl", "failed"), ("+tcp", "10.1.1.1"), ("+notcp", ""),
                       *[(name, "{}") for name in ebpf.SERVICE_MAPS],
                       *[("status", json.dumps(status_fixture(**bad))) for bad in (
                           {"mapID": 42}, {"leaseActive": False}, {"hostFrontends": ["tcp/10.96.0.1:443"]})]]
            for probe, bad in invalid:
                with self.subTest(probe=probe), patch.dict(self.responses, {("lab-worker2", probe): bad}), \
                        self.assertRaises(ValueError):
                    ebpf.check("lab")

    def test_external_probe_is_opt_in_and_requires_node_checks(self):
        with patch.object(ebpf, "run", side_effect=self.respond), patch("builtins.print"), \
                patch.object(ebpf, "check_masquerade") as probe:
            ebpf.check("lab")
            with patch.dict(self.responses, {("lab-worker2", "eth0/egress"): "[]"}), self.assertRaises(ValueError):
                ebpf.check("lab", egress=True)
            probe.assert_not_called()
            ebpf.check("lab", "misokube-system", egress=True, tenant="blue")
            probe.assert_called_once_with("kind-lab", "misokube-system", "blue", json.loads(self.responses["nodes"])["items"])

    def test_external_probe_cleans_up_if_client_creation_is_interrupted(self):
        labels = {"misokube.com/tenant.blue": "true", "misokube.com/policy-ready": "true"}
        node = {"metadata": {"name": "lab-worker", "labels": labels}, "spec": {},
                "status": {"addresses": [{"type": "InternalIP", "address": "172.20.0.2"}],
                           "conditions": [{"type": "Ready", "status": "True"}]}}
        agent = {"name": "daemon", "env": [{"name": "MISOKUBE_KUBE_PROXY_MODE", "value": "none"}]}
        responses = [json.dumps({"spec": {"template": {"spec": {"containers": [agent]}}}}),
                     '{"kind":{"IPAddress":"172.20.0.2"}}', "pod/daemon", "receiver", "started",
                     '{"kind":{"IPAddress":"172.20.0.3"}}', "ready", "namespace created",
                     KeyboardInterrupt(), "namespace deleted", "receiver"]
        with patch.object(subprocess, "check_output", side_effect=responses) as run, self.assertRaises(KeyboardInterrupt):
            kind_egress.check_masquerade("kind-lab", "misokube-system", "blue", [node])
        namespace, client, delete, remove = run.call_args_list[-4:]
        labels = json.loads(namespace.kwargs["input"])["metadata"]["labels"]
        self.assertEqual(labels["misokube.com/tenant"], "blue")
        self.assertEqual(json.loads(client.kwargs["input"])["spec"]["nodeSelector"], {"kubernetes.io/hostname": "lab-worker"})
        self.assertEqual(delete.args[0][:7], ["kubectl", "--context", "kind-lab", "delete", "namespace", "-l",
                                             "misokube.com/egress-test=" + labels["misokube.com/egress-test"]])
        self.assertEqual(remove.args[0], ["docker", "rm", "-f", "receiver"])

    def test_external_peer_and_pinned_translations_must_agree(self):
        clients = {"first": "10.244.1.5", "second": "10.244.1.6"}
        node, peer = "172.20.0.2", "172.20.0.10"
        records = [(name, protocol, node, 10000 + index) for index, name in enumerate(clients)
                   for protocol in ("tcp", "udp")]

        def mappings(observations):
            return [{"protocol": protocol, "client": clients[name] + ":42001", "destination": peer + ":18080",
                     "translated": f"{ip}:{port}"} for name, protocol, ip, port in observations]

        with patch("builtins.print"):
            flows = mappings(records)
            kind_egress.verify(records, clients, node, peer, flows)
            for bad in (records[:-1], records + records[:1],
                        [("first", "tcp", clients["first"], 10000), *records[1:]],
                        [("first", "tcp", node, 30000), *records[1:]],
                        [("first", "tcp", node, 10001), *records[1:]]):
                with self.subTest(records=bad), self.assertRaises(ValueError):
                    kind_egress.verify(bad, clients, node, peer, mappings(bad))
            for bad in (flows[:-1], [{**flows[0], "translated": node + ":20000"}, *flows[1:]],
                        [{**flows[0], "destination": peer + ":18081"}, *flows[1:]]):
                with self.subTest(flows=bad), self.assertRaises(ValueError):
                    kind_egress.verify(records, clients, node, peer, bad)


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
