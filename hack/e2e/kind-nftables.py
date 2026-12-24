"""Verify the native kube-proxy and MisoKube hooks in a named kind lab."""

import argparse
import json
import subprocess

import yaml


def run(*args):
    return subprocess.check_output(args, text=True, timeout=30)


def nft_object(node, kind, table, name):
    raw = run("docker", "exec", node, "nft", "-j", "list", kind, "ip", table, name)
    for entry in json.loads(raw)["nftables"]:
        obj = entry.get(kind, {})
        if (obj.get("family"), obj.get("table"), obj.get("name")) == ("ip", table, name):
            return obj
    raise ValueError(f"{node} is missing {kind} ip {table} {name}")


def check(cluster):
    def get(*args):
        return json.loads(run("kubectl", "--context", f"kind-{cluster}", "get", *args, "-o", "json"))

    nodes = set(run("kind", "get", "nodes", "--name", cluster).split())
    if not nodes or nodes != {item["metadata"]["name"] for item in get("nodes")["items"]}:
        raise ValueError(f"kind nodes and Kubernetes nodes differ for {cluster}")
    proxy = get("configmap", "kube-proxy", "-n", "kube-system")
    config = yaml.safe_load(proxy["data"]["config.conf"])
    if not isinstance(config, dict) or config.get("mode") != "nftables":
        raise ValueError(f"{cluster} needs kube-proxy mode nftables")

    for node in sorted(nodes):
        services = nft_object(node, "map", "kube-proxy", "service-ips")
        if not services.get("elem"):
            raise ValueError(f"{node} has no entries in the kube-proxy service-ips map")
        for table, name, chain_type, priority in (
            ("kube-proxy", "nat-prerouting", "nat", -100),
            ("misokube_service", "prerouting", "filter", -90),
        ):
            chain = nft_object(node, "chain", table, name)
            if (chain.get("type"), chain.get("hook"), chain.get("prio")) != (chain_type, "prerouting", priority):
                raise ValueError(f"{node} expected {table} {name} at {chain_type} prerouting priority {priority}")
        print(f"{node} has native kube-proxy Service entries, DNAT at -100 and MisoKube at -90")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--name", required=True, help="Name of the disposable kind cluster")
    try:
        check(parser.parse_args().name)
    except (ValueError, KeyError, subprocess.SubprocessError, yaml.YAMLError) as error:
        raise SystemExit(str(error))
