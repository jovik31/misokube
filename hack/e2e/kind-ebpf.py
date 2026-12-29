"""Verify the proxy-free kind datapath from every node, including the control plane."""

import argparse
import json
import subprocess


def run(*args):
    return subprocess.check_output(args, text=True, timeout=30).strip()


def check(cluster):
    def kube(*args):
        return run("kubectl", "--context", f"kind-{cluster}", "get", *args)

    nodes = set(run("kind", "get", "nodes", "--name", cluster).split())
    registered = json.loads(kube("nodes", "-o", "json"))["items"]
    if not nodes or nodes != {item["metadata"]["name"] for item in registered}:
        raise ValueError(f"kind nodes and Kubernetes nodes differ for {cluster}")
    if (kube("daemonset", "kube-proxy", "-n", "kube-system", "--ignore-not-found", "-o", "name")
            or kube("pods", "-A", "-l", "k8s-app=kube-proxy", "-o", "name")):
        raise ValueError(f"{cluster} has a kube-proxy workload")

    api = kube("service", "kubernetes", "-n", "default", "-o", "jsonpath={.spec.clusterIP}")
    dns = kube("service", "kube-dns", "-n", "kube-system", "-o", "jsonpath={.spec.clusterIP}")
    for node in sorted(nodes):
        def execute(*args):
            return run("docker", "exec", node, *args)

        tables = execute("nft", "list", "tables").splitlines()
        if "table ip kube-proxy" in tables or "KUBE-SERVICES" in execute("iptables-save", "-t", "nat"):
            raise ValueError(f"{node} still has kube-proxy Service rules")
        pin = "/sys/fs/bpf/misokube/tc/tc_svc_select"
        slots = json.loads(execute("bpftool", "-j", "map", "dump", "pinned", pin))
        if len(slots) != 1 or not slots[0].get("inner_map_id"):
            raise ValueError(f"{node} has no active TC selector snapshot")
        # Skip set elements. Some versions of nft fail sorting concatenated keys.
        rules = json.loads(execute("nft", "-j", "-t", "list", "table", "ip", "misokube_service"))
        chains = {c["name"]: (c["type"], c["hook"], c["prio"]) for entry in rules["nftables"]
                  if (c := entry.get("chain")) and "hook" in c}
        for name, hooks in (("pod_dnat", ("nat", "prerouting", -100)),
                            ("prerouting", ("filter", "prerouting", -90)),
                            ("host_dnat", ("nat", "output", -100)),
                            ("host_output", ("filter", "output", -95))):
            if chains.get(name) != hooks:
                raise ValueError(f"{node} expected {name} at {hooks}, got {chains.get(name)}")

        if execute("curl", "--noproxy", "*", "-fsS", "--max-time", "5", "--cacert",
                   "/etc/kubernetes/pki/ca.crt", f"https://{api}/livez") != "ok":
            raise ValueError(f"{node} could not reach the Kubernetes API via {api}")
        for transport in ("+notcp", "+tcp"):
            result = execute("dig", f"@{dns}", "kubernetes.default.svc.cluster.local.", "A",
                             transport, "+time=3", "+tries=1", "+short")
            if result != api:
                raise ValueError(f"{node} DNS {transport} returned {result!r}, want {api}")
        print(f"{node} passed proxy absence, TC snapshot, hook order, API TLS and UDP/TCP DNS", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--name", required=True, help="Name of the disposable kind cluster")
    try:
        check(parser.parse_args().name)
    except (ValueError, KeyError, subprocess.SubprocessError) as error:
        raise SystemExit(str(error))
