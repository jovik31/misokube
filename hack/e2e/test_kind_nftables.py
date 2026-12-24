"""Check lab isolation and native kube-proxy evidence without a cluster."""

import importlib.util
import json
from pathlib import Path
import unittest
from unittest.mock import patch

import yaml


SPEC = importlib.util.spec_from_file_location("proxy", Path(__file__).with_name("kind-nftables.py"))
proxy = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(proxy)


class NftablesLabTest(unittest.TestCase):
    def test_nftables_uses_release_image_with_local_topology(self):
        config = Path(__file__).resolve().parents[2] / "config" / "cluster"
        baseline = yaml.safe_load((config / "kind_cluster_deployment.yaml").read_text())
        lab = yaml.safe_load((config / "kind_cluster_nftables.yaml").read_text())
        self.assertEqual(baseline["networking"]["kubeProxyMode"], "iptables")
        release = yaml.safe_load((config / "kind_cluster_release.yaml").read_text())
        for node in baseline["nodes"]:
            node["image"] = release["nodes"][0]["image"]
        baseline["name"] = "misokube-nftables"
        baseline["networking"]["kubeProxyMode"] = "nftables"
        self.assertEqual(lab, baseline)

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
