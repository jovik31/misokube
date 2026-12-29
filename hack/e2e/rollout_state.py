"""Check durable CNI allocations and the live Service generation across a kind rollout."""

import argparse
import json
import os
import re
import subprocess
import sys
import time
from ipaddress import IPv4Address

from service_status import parse_status, proxy_free


def require(condition, message):
    if not condition:
        raise ValueError(message)


def run(*args, body=None):
    return subprocess.check_output(args, input=body, text=True, timeout=20)


def record(node, key):
    path = "/var/lib/cni/tenantcni/ipam/k-" + key.hex()
    return json.loads(run("docker", "exec", node, "cat", path))


def allocation(pod):
    return record(pod["node"], b"\x01" + IPv4Address(pod["ip"]).packed)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("capture", "verify"))
    parser.add_argument("cluster")
    parser.add_argument("namespace")
    args = parser.parse_args()
    cluster, ns = args.cluster, args.namespace
    require(os.getenv("KUBECONFIG") and re.fullmatch(r"misokube-[a-z0-9-]+", cluster)
            and re.fullmatch(r"mk-rollout-[a-z0-9-]+", ns), "expected an isolated kind rehearsal")
    kube = ["kubectl", "--context", f"kind-{cluster}", "--request-timeout=12s"]

    def get(resource):
        obj = json.loads(run(*kube, "-n", ns, "get", resource, "-o", "json"))
        require(not obj["metadata"].get("deletionTimestamp"), f"{resource} is terminating")
        return obj

    def active(name):
        obj = get(f"pod/{name}")
        node = obj["spec"]["nodeName"]
        require(re.fullmatch(re.escape(cluster) + r"-worker[0-9]*", node), f"unexpected worker {node}")
        pod = {"node": node, "ip": obj["status"]["podIP"]}
        row = pod["allocation"] = allocation(pod)
        require(row["version"] == 1 and row["pod_uid"] == obj["metadata"]["uid"]
                and row["tenant_id"] == ns and row["container_id"] and row["if_name"] == "eth0"
                and not row.get("retired"), f"invalid live IP allocation for {name}")
        return pod

    client = active("client")
    node = client["node"]
    if args.mode == "verify":
        saved = json.load(sys.stdin)
        retired = saved["retired"]
        require(saved["cluster"] == cluster and saved["namespace"] == ns
                and retired["node"] == node and retired["allocation"]["retired"] is True,
                "wrong rollout state or retirement record")
        elapsed = time.monotonic() - saved["delete_started"]
        require(elapsed >= 0, "invalid retirement clock")
        if elapsed < 52:
            require(allocation(retired) == retired["allocation"], "retired allocation changed too soon")

    echo = active("echo")
    require(echo["node"] != node, "expected a cross-worker backend")
    service = get("service/echo")
    vip = str(IPv4Address(service["spec"]["clusterIP"]))
    history = record(node, f"service-vip/{vip}".encode())
    owner, generation = history["allocation"], history["generation"]
    if owner["AddressUID"]:
        require(owner["AddressUID"] == get(f"ipaddresses.networking.k8s.io/{vip}")["metadata"]["uid"],
                "durable VIP history belongs to another IPAddress allocation")
    require(owner["ServiceUID"] == service["metadata"]["uid"] and owner["Tenant"] == ns
            and owner["TenantUID"] == get(f"tenant/{ns}")["metadata"]["uid"]
            and history["backends"] == {echo["ip"]: echo["allocation"]["pod_uid"]}
            and 0 < generation < 1 << 14 and not history.get("exhausted"), "invalid durable VIP history")
    daemon = [*kube, "-n", "misokube-system"]
    agents = run(*daemon, "get", "pods", "-l", "app=daemon", "--field-selector",
                 f"spec.nodeName={node},status.phase=Running", "-o", "name").splitlines()
    require(len(agents) == 1, f"expected one running NodeAgent on {node}")
    agent = [*daemon, "exec", agents[0], "-c", "daemon", "--"]
    if proxy_free(json.loads(run(*daemon, "get", "daemonset", "daemon", "-o", "json"))):
        status = parse_status(run(*agent, "/daemon", "--service-status"))
        matched = status["leaseActive"] and status["generations"].get(vip) == generation
    else:
        rules = run(*agent, "nft", "list", "map", "ip", "misokube_service", "service_generations")
        matched = re.search(rf"\b{re.escape(vip)}\s*:\s*goto generation_{generation}\b", rules)
    require(matched, "live VIP generation does not match the durable record")
    live = {"client": client, "echo": echo, "vip": vip, "history": history}
    if args.mode == "verify":
        require(saved["live"] == live, "live CNI allocations or VIP history changed during rollout")
        status = "retirement preserved" if elapsed < 52 else "retirement window elapsed, check skipped"
        print(f"Verified live allocations and {vip} generation {generation}, {status} ({elapsed:.1f}s)")
        return

    retired = active("retire")
    require(retired["node"] == node, "expected retire on the client worker")
    original = retired["allocation"]
    options = {"apiVersion": "v1", "kind": "DeleteOptions", "gracePeriodSeconds": 1,
               "preconditions": {"uid": original["pod_uid"]}}
    started = time.monotonic()
    run(*kube, "delete", "--raw", f"/api/v1/namespaces/{ns}/pods/retire", "-f", "-",
        body=json.dumps(options))
    retired["allocation"] = dict(original, retired=True)
    while True:
        row = allocation(retired)
        if row == retired["allocation"]:
            break
        require(row == original and time.monotonic() - started < 25, "failed to retire original allocation")
        time.sleep(0.3)
    print(json.dumps({"cluster": cluster, "namespace": ns, "live": live,
                      "retired": retired, "delete_started": started}, sort_keys=True))


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as error:
        sys.exit(f"rollout state check failed: {error}")
