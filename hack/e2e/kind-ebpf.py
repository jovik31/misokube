"""Verify the proxy-free kind datapath from every node, including the control plane."""

import argparse
import json
import subprocess

from service_status import parse_status


MAP_ROOT = "/sys/fs/bpf/misokube/tc"
SERVICE_MAPS = ("tc_svc_affinity", "tc_svc_fwd", "tc_svc_rev", "tc_svc_stats", "tc_svc_lease", "tc_svc_return",
                "tc_svc_ports", "tc_svc_busy", "tc_svc_life", "tc_svc_limits", "tc_svc_quota", "tc_svc_charge")


def run(*args):
    return subprocess.check_output(args, text=True, timeout=30).strip()


def check(cluster, platform="default"):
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
        if ({"table ip kube-proxy", "table ip misokube_service"}.intersection(tables)
                or "KUBE-SERVICES" in execute("iptables-save", "-t", "nat")):
            raise ValueError(f"{node} still has netfilter Service rules")
        pin = f"{MAP_ROOT}/tc_svc_select"
        slots = json.loads(execute("bpftool", "-j", "map", "dump", "pinned", pin))
        if len(slots) != 1 or not slots[0].get("inner_map_id"):
            raise ValueError(f"{node} has no active TC selector snapshot")
        ids = {}
        for name in SERVICE_MAPS:
            info = json.loads(execute("bpftool", "-j", "map", "show", "pinned", f"{MAP_ROOT}/{name}"))
            if isinstance(info, list):
                info, = info
            if info.get("name") != name or not info.get("id"):
                raise ValueError(f"{node} has no valid {name} pin")
            ids[name] = info["id"]
        for dev, name in (("lo", "misokube_svc_host"), ("eth0", "misokube_svc_edge")):
            filters = json.loads(execute("tc", "-j", "filter", "show", "dev", dev, "ingress"))
            attached = [f for f in filters if f.get("options", {}).get("bpf_name") == name]
            if (len(attached) != 1 or attached[0]["kind"] != "bpf" or attached[0]["protocol"] != "ip"
                    or attached[0]["pref"] != 19787 or not attached[0]["options"].get("direct-action")):
                raise ValueError(f"{node} expected {name} direct-action ingress on {dev}")
        agent, = kube("pods", "-n", platform, "-l", "app=daemon", "--field-selector",
                      f"spec.nodeName={node},status.phase=Running", "-o", "name").splitlines()
        status = parse_status(run("kubectl", "--context", f"kind-{cluster}", "-n", platform,
                                  "exec", agent, "-c", "daemon", "--", "/daemon", "--service-status"))
        required = {f"tcp/{api}:443", f"tcp/{dns}:53", f"udp/{dns}:53"}
        if (status["mapID"] != ids["tc_svc_stats"] or not status["leaseActive"]
                or not required.issubset(status["hostFrontends"])):
            raise ValueError(f"{node} has no active host API and DNS policy on the pinned Service maps")

        if execute("curl", "--noproxy", "*", "-fsS", "--max-time", "5", "--cacert",
                   "/etc/kubernetes/pki/ca.crt", f"https://{api}/livez") != "ok":
            raise ValueError(f"{node} could not reach the Kubernetes API via {api}")
        for transport in ("+notcp", "+tcp"):
            result = execute("dig", f"@{dns}", "kubernetes.default.svc.cluster.local.", "A",
                             transport, "+time=3", "+tries=1", "+short")
            if result != api:
                raise ValueError(f"{node} DNS {transport} returned {result!r}, want {api}")
        print(f"{node} passed proxy absence, pinned TC maps, host lease, API TLS and UDP/TCP DNS", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--name", required=True, help="Name of the disposable kind cluster")
    parser.add_argument("--platform-namespace", default="default", help="namespace of the NodeAgent DaemonSet")
    args = parser.parse_args()
    try:
        check(args.name, args.platform_namespace)
    except (ValueError, KeyError, subprocess.SubprocessError) as error:
        raise SystemExit(str(error))
