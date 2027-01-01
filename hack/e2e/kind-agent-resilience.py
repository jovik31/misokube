"""Verify kubelet recovery while two tenants generate cross-worker TCP/UDP traffic."""

import argparse
from contextlib import ExitStack
import ipaddress
import json
import select
import subprocess
import time
import uuid

from kind_echo import fixtures
from service_status import agent_container, parse_status, proxy_free


# Each client keeps its original TCP socket, while creating new connections
# throughout each outage. Count timeouts separately from incorrect delivery.
CLIENT = r'''
import json, select, socket, sys, time
vip, tenant = sys.argv[1:]
target = (vip, 8080)
held = socket.create_connection(target, timeout=5)
stream = held.makefile("rb")

def control(phase):
    token = f"{tenant}-held-{phase}\n".encode()
    held.sendall(token)
    if stream.readline(128) != token:
        raise RuntimeError("lost established TCP session")

control("start")
print("ready", flush=True)
for phase in ("stall", "route"):
    counts = {"tcp": 0, "udp": 0, "timeouts": 0}
    started = time.monotonic()
    recovered = False
    for i in range(3000):
        for proto, kind in (("tcp", socket.SOCK_STREAM), ("udp", socket.SOCK_DGRAM)):
            token = f"{tenant}-{phase}-{proto}-{i}\n".encode()
            with socket.socket(socket.AF_INET, kind) as sock:
                sock.settimeout(0.5)
                try:
                    sock.connect(target)
                    sock.sendall(token)
                    if proto == "tcp":
                        with sock.makefile("rb") as reader:
                            reply = reader.readline(128)
                    else:
                        reply = sock.recv(128)
                    if sock.getpeername() != target or reply != token:
                        raise RuntimeError(f"incorrect {proto} translation for {token!r}: {reply!r}")
                    counts[proto] += 1
                except TimeoutError:
                    if recovered:
                        raise RuntimeError(f"fresh {proto} connection failed after {phase} recovery")
                    counts["timeouts"] += 1
        if recovered:
            break
        if select.select([sys.stdin], [], [], 0.05)[0]:
            if sys.stdin.readline().strip() != phase:
                raise RuntimeError("unexpected recovery phase")
            # Require both protocols on new sockets after readiness returns.
            recovered = True
    else:
        raise RuntimeError("recovery did not complete")
    control(phase)
    counts["seconds"] = round(time.monotonic() - started, 2)
    print(json.dumps(counts), flush=True)
'''


def route_to_restore(routes, node_ip):
    route, = routes
    cidr = ipaddress.IPv4Network(route["dst"])
    if (cidr.prefixlen == 0 or route.get("dev") != "lo" or route.get("prefsrc") != node_ip
            or route.get("metric") != 19787 or route.get("scope") != "link"):
        raise ValueError(f"expected the agent's Service route, got {route}")
    return str(cidr)


def check(name, cleanup):
    context = f"kind-{name}"
    host = ["kubectl", "--context", context]
    run = uuid.uuid4().hex[:10]

    def kube(*args, data=None, timeout=18):
        return subprocess.check_output([*host, *args], input=data, text=True, timeout=timeout).strip()

    def get(*args):
        return json.loads(kube("get", *args, "-o", "json"))

    nodes = get("nodes")["items"]
    kind = subprocess.check_output(["kind", "get", "nodes", "--name", name], text=True, timeout=10)
    if (set(kind.split()) != {n["metadata"]["name"] for n in nodes}
            or any(not node.startswith(name + "-") for node in kind.split())):
        raise ValueError("the kind nodes must match the selected host context")
    tenants = ("tenant-a", "tenant-b")
    worker, backend = sorted(n["metadata"]["name"] for n in nodes
                             if "node-role.kubernetes.io/control-plane" not in n["metadata"]["labels"]
                             and all(n["metadata"]["labels"].get("misokube.com/tenant." + t) == "true" for t in tenants))
    ds = get("-n", "default", "ds", "daemon")
    spec, = (c for c in ds["spec"]["template"]["spec"]["containers"] if c["name"] == "daemon")
    if not proxy_free(ds) or spec["livenessProbe"]["exec"]["command"] != ["/daemon", "--check-live"]:
        raise ValueError("requires a native daemon with the local liveness probe")

    def execute(*args):
        return subprocess.check_output(["docker", "exec", worker, *args], text=True, timeout=12).strip()

    def agent():
        pod, = get("-n", "default", "pod", "-l", "app=daemon", "--field-selector", "spec.nodeName=" + worker)["items"]
        if not any(r.get("controller") and r["uid"] == ds["metadata"]["uid"] for r in pod["metadata"]["ownerReferences"]):
            raise RuntimeError("unexpected agent owner")
        return pod

    original = agent()
    pod_name = original["metadata"]["name"]
    node_ip = original["status"]["hostIP"]

    def route():
        return route_to_restore(json.loads(execute("ip", "-j", "-4", "route", "show", "table", "main", "proto", "197")), node_ip)

    def status():
        data = parse_status(kube("-n", "default", "exec", pod_name, "-c", "daemon", "--", "/daemon", "--service-status"))
        if not data["leaseActive"]:
            raise RuntimeError("inactive Service lease")
        return data

    cidr = route()
    namespaces = {t: f"recover-{run}-{t}" for t in tenants}
    items = [obj for t, ns in namespaces.items() for obj in fixtures(ns, t, worker, backend, run)]
    cleanup.callback(kube, "delete", "namespace", "-l", f"misokube.com/quota-test={run}", "--wait=false")
    kube("create", "-f", "-", data=json.dumps({"apiVersion": "v1", "kind": "List", "items": items}))
    vips, ips = {}, {}
    for t, ns in namespaces.items():
        kube("-n", ns, "wait", "--for=condition=Ready", "pods", "--all", "--timeout=90s", timeout=95)
        vips[t] = get("-n", ns, "service", "echo")["spec"]["clusterIP"]
        ips[t] = get("-n", ns, "pod", "client")["status"]["podIP"]
    for _ in range(30):
        before = status()
        if set(vips.values()) <= before["generations"].keys() and set(ips.values()) <= set(before["sources"]):
            break
        time.sleep(1)
    else:
        raise RuntimeError("echo fixtures did not enter the worker policy")

    def response(client):
        if not select.select([client.stdout], [], [], 12)[0] or not (line := client.stdout.readline().strip()):
            raise RuntimeError("traffic client did not respond")
        return line

    clients = {}
    for t, ns in namespaces.items():
        cmd = [*host, "-n", ns, "exec", "-i", "client", "--", "python", "-u", "-c", CLIENT, vips[t], t]
        client = cleanup.enter_context(subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True))
        cleanup.callback(client.kill)
        if response(client) != "ready":
            raise RuntimeError("missing held TCP socket")
        clients[t] = client

    for phase in ("stall", "route"):
        current = agent()
        if current["metadata"]["uid"] != original["metadata"]["uid"]:
            raise RuntimeError("worker agent changed during setup")
        old = agent_container(current)
        signal = ("ctr", "-n", "k8s.io", "tasks", "kill", "--signal")
        print(f"Testing {phase} recovery on {worker} with remote backends on {backend}", flush=True)
        started = time.monotonic()
        try:
            if phase == "stall":
                # Signal only the verified disposable worker container, never a host PID.
                execute(*signal, "SIGSTOP", old)
            else:
                if route() != cidr:
                    raise RuntimeError("Service route changed before the recovery test")
                execute("ip", "-4", "route", "del", cidr, "dev", "lo", "proto", "197", "metric", "19787", "table", "main")
            while time.monotonic() - started < 90:
                pod = agent()
                if pod["metadata"]["uid"] != original["metadata"]["uid"]:
                    raise RuntimeError("expected kubelet to restart the container in the same Pod")
                if (any(c["type"] == "Ready" and c["status"] == "True" for c in pod["status"]["conditions"])
                        and agent_container(pod) != old):
                    break
                time.sleep(1)
            else:
                raise RuntimeError(f"agent did not recover from {phase}")
        finally:
            if phase == "stall":
                # A failed test must not leave the original process stopped.
                subprocess.run(["docker", "exec", worker, *signal, "SIGCONT", old], capture_output=True, timeout=12)
        restored = status()
        if (route() != cidr or restored["mapID"] != before["mapID"]
                or not set(vips.values()) <= restored["generations"].keys()):
            raise RuntimeError("lost Service state after recovery")
        for t, client in clients.items():
            client.stdin.write(phase + "\n")
            client.stdin.flush()
            counts = json.loads(response(client))
            if min(counts["tcp"], counts["udp"]) < 20:
                raise RuntimeError(f"insufficient traffic during {phase}: {counts}")
            print(f"{phase} {t} preserved TCP and completed {counts}", flush=True)

    for t, ns in namespaces.items():
        lines = kube("-n", ns, "logs", "echo").splitlines()
        if not lines or any(not line.startswith(t + "-") for line in lines):
            raise RuntimeError(f"wrong tenant at {ns}/echo")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--disposable", required=True, metavar="CLUSTER")
    args = parser.parse_args()
    if not args.disposable.startswith("misokube-"):
        parser.error("use a disposable misokube-* kind cluster")
    with ExitStack() as stack:
        check(args.disposable, stack)
