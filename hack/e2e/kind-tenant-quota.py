#!/usr/bin/env python3
"""Exercise per-tenant Service limits on a disposable proxy-free kind cluster."""

import argparse
from contextlib import ExitStack
import json
import re
import select
import subprocess
import time
import uuid

from kind_echo import fixtures
from service_status import parse_status, proxy_free


# All sockets in the pressure client stay open. Each accepted datagram
# therefore uses a distinct source port. A fresh TCP SYN must also fail.
CLIENT = r'''
import os, socket, struct, sys

vip, role, dns, api = sys.argv[1:]
target = (vip, 8080)

def datagram():
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.settimeout(1)
    sock.connect(target)
    return sock

def echo(sock, token):
    data = (token + "\n").encode()
    sock.sendall(data)
    if sock.type == socket.SOCK_DGRAM:
        reply, peer = sock.recvfrom(256)
    else:
        reply, peer = sock.recv(len(data), socket.MSG_WAITALL), sock.getpeername()
    if reply != data or peer != target:
        raise RuntimeError(f"unexpected echo from {peer}: {reply!r}")

# Query the shared VIP directly. Keep each socket open so the restart
# must restore the two extra charges and the next probe uses fresh ports.
dns_sockets = []
def lookup(kind):
    sock = socket.socket(socket.AF_INET, kind)
    dns_sockets.append(sock)
    sock.settimeout(3)
    sock.connect((dns, 53))
    name = b"\x0akubernetes\x07default\x03svc\x07cluster\x05local\x00"
    question = name + struct.pack("!HH", 1, 1)
    query = os.urandom(2) + struct.pack("!5H", 0x0100, 1, 0, 0, 0) + question
    if kind == socket.SOCK_STREAM:
        sock.sendall(struct.pack("!H", len(query)) + query)
        with sock.makefile("rb") as stream:
            length, = struct.unpack("!H", stream.read(2))
            reply = stream.read(length)
            if len(reply) != length:
                raise RuntimeError("incomplete DNS response over TCP")
    else:
        sock.sendall(query)
        reply = sock.recv(4096)
    flags, questions, answers = struct.unpack_from("!HHH", reply, 2)
    end = 12 + len(question)
    if (reply[:2] != query[:2] or flags & 0xfa0f != 0x8000 or questions != 1
            or answers != 1 or reply[12:end] != question):
        raise RuntimeError(f"unexpected DNS response from {dns}: {reply!r}")
    answer = reply[end:]
    owner = b"\xc0\x0c" if answer.startswith(b"\xc0\x0c") else name
    record = answer[len(owner):]
    if (not answer.startswith(owner) or record[:4] != struct.pack("!HH", 1, 1)
            or record[8:14] != struct.pack("!H", 4) + socket.inet_aton(api)):
        raise RuntimeError(f"DNS did not return the Kubernetes A record {api}: {answer!r}")
    return sock.getsockname()[1]

udp = datagram()
echo(udp, role + "-udp")
if role == "warm":
    sys.exit(0)
tcp = socket.create_connection(target, timeout=3)
echo(tcp, role + "-tcp")
if role != "held":
    sys.exit(0)

print("ready", flush=True)
held = []
for line in sys.stdin:
    if line.strip() == "dns":
        print(lookup(socket.SOCK_DGRAM), lookup(socket.SOCK_STREAM), flush=True)
        continue
    phase, limit = line.split()
    while len(held) <= int(limit):
        sock = datagram()
        try:
            echo(sock, f"fill-{len(held)}")
        except TimeoutError:
            sock.close()
            break
        held.append(sock)
    else:
        raise RuntimeError("exceeded the UDP budget")
    try:
        socket.create_connection(target, timeout=0.8).close()
    except TimeoutError:
        pass
    else:
        raise RuntimeError("new TCP connection succeeded at the quota limit")
    echo(tcp, phase + "-tcp")
    echo(udp, phase + "-udp")
    print(len(held), flush=True)
'''


def check_dns_admission(before, after, tenant, client, dns, ports, *, held_flows=0):
    def sockets(snapshot):
        return {(f["protocol"], f["client"]) for f in snapshot["flows"]
                if f["frontend"] == f"{dns}:53" and f["client"].split(":")[0] == client}

    udp, tcp = ports.split()
    expected = {("udp", f"{client}:{udp}"), ("tcp", f"{client}:{tcp}")}
    old, new = sockets(before), sockets(after)
    prior, current = before["tenantQuotas"][tenant], after["tenantQuotas"][tenant]
    # When testing retiring reservations, a previous fixture can still
    # have idle flows on this recycled Pod IP. Allow their collection,
    # but require every socket held by this run and both new charges.
    expired = after["counters"]["flow_expired"] - before["counters"]["flow_expired"]
    if (new - old != expected or len(old - new) > expired
            or not max(held_flows + 2, prior["flows"] + 2 - expired) <= current["flows"] <= prior["flows"] + 2
            or current["reservations"] != prior["reservations"] + 2
            or any(current[k] != prior[k] for k in ("flowDrops", "reservationDrops"))):
        raise RuntimeError(f"unexpected DNS admission for {tenant}: {old} -> {new}, {prior} -> {current}")
    # Map reads are not atomic across tenants. Only the sockets we keep
    # open are guaranteed to remain charged throughout a status read.
    node = after["nodeQuota"]
    if (node["flows"] < held_flows + 2 or node["reservations"] < held_flows + 2
            or any(node[k] != before["nodeQuota"][k] for k in ("flowDrops", "reservationDrops"))
            or after["tenantInfrastructureReserve"] != {"flowLimit": 256, "reservationLimit": 512}
            or after["nodeInfrastructureReserve"] != {"flowLimit": 4096, "reservationLimit": 8192}):
        raise RuntimeError(f"unexpected node accounting after DNS admission for {tenant}: {node}")


def verify_metrics_worker(context, worker, nodes):
    if not re.fullmatch("kind-misokube-[a-z0-9-]+", context):
        raise ValueError("metrics require a disposable misokube-* kind context")
    cluster = context.removeprefix("kind-")
    local = set(subprocess.check_output(["kind", "get", "nodes", "--name", cluster], text=True, timeout=10).split())
    if (worker not in local or local != {n["metadata"]["name"] for n in nodes}
            or any(not name.startswith(cluster + "-") for name in local)):
        raise ValueError("local kind nodes must match the selected host context")


def check_quota_metrics(text, worker, tenants, state, resource, expected, held_flows):
    # These series use only Kubernetes names and fixed resource/map labels.
    # Require exact label sets regardless of Prometheus exposition order.
    samples = {}
    for line in text.splitlines():
        match = re.fullmatch(r"misokube_service_(\w+)\{([^{}]+)\}\s+(\S+)", line)
        if match:
            name, labels, value = match.groups()
            key = name, tuple(sorted(labels.split(",")))
            if key in samples:
                raise ValueError(f"duplicate Service metric {key}")
            samples[key] = value

    def metric(name, **labels):
        labels["node"] = worker
        key = name, tuple(sorted(f'{k}="{v}"' for k, v in labels.items()))
        if key not in samples:
            raise ValueError(f"missing Service metric {key}")
        value = float(samples[key])
        if not value.is_integer() or value < 0:
            raise ValueError(f"invalid Service metric {key} = {value}")
        return int(value)

    def require(name, want, **labels):
        got = metric(name, **labels)
        if got != want:
            raise ValueError(f"{name} {labels} = {got}, expected {want}")

    require("lease_active", 1)
    for collector in ("stats", "maps"):
        require("collection_success", 1, collector=collector)
    node, reserve = state["nodeQuota"], state["nodeInfrastructureReserve"]
    capacity = metric("map_capacity", map="tc_svc_fwd")
    entries = metric("map_entries", map="tc_svc_fwd")
    if capacity < node["flowLimit"] + reserve["flowLimit"] or not held_flows <= entries <= capacity:
        raise ValueError(f"unexpected tc_svc_fwd occupancy {entries}/{capacity}, holding {held_flows} flows")

    # Stats, map counts and /daemon --service-status are separate reads.
    # Only the saturated budget is exact. Other flows may expire meanwhile.
    a, b = tenants
    for kind, limit, drops in (("flows", "flowLimit", "flowDrops"),
                               ("reservations", "reservationLimit", "reservationDrops")):
        require("node_limit", node[limit], resource=kind)
        require("node_reserve", reserve[limit], resource=kind)
        if (metric("node_usage", resource=kind) < held_flows + 2
                or metric("node_drops_total", resource=kind) < node[drops]):
            raise ValueError(f"incomplete node accounting for {kind}")
        for tenant in (a, b):
            labels = {"tenant": tenant, "resource": kind}
            require("tenant_limit", state["tenantLimits"][limit], **labels)
            require("tenant_reserve", state["tenantInfrastructureReserve"][limit], **labels)
            usage = metric("tenant_usage", **labels)
            denied = metric("tenant_drops_total", **labels)
            if usage < (held_flows + 2 if tenant == a else 1) or denied < state["tenantQuotas"][tenant][drops]:
                raise ValueError(f"incomplete accounting for {tenant} {kind}: usage={usage}, drops={denied}")
            if tenant == a and kind == resource and (usage != expected or denied == 0):
                raise ValueError(f"expected {tenant} {kind} pressure at {expected}, got {usage} and {denied} drops")


def wait_for_metrics(worker, port, tenants, state, resource, expected, held_flows):
    # Stats update every five seconds and map occupancy every thirty.
    deadline = time.monotonic() + 45
    while True:
        try:
            text = subprocess.check_output(["docker", "exec", worker, "curl", "--noproxy", "*", "-fsS",
                                            "--max-time", "5", f"http://127.0.0.1:{port}/metrics"],
                                           text=True, timeout=10)
            check_quota_metrics(text, worker, tenants, state, resource, expected, held_flows)
            print(f"{worker} metrics confirmed {tenants[0]} usage of {expected} {resource} and admission drops", flush=True)
            return
        except (ValueError, subprocess.SubprocessError) as err:
            if time.monotonic() >= deadline:
                raise RuntimeError(f"quota metrics did not converge on {worker}: {err}") from err
            time.sleep(1)


def check(args, cleanup):
    host = ["kubectl", "--context", args.context]
    platform = args.platform_namespace
    a, b = args.tenants
    run = uuid.uuid4().hex[:10]
    first, second = (f"quota-{run}-{suffix}" for suffix in ("a", "b"))

    def kube(*cmd, timeout=15, data=None):
        return subprocess.check_output([*host, *cmd], text=True, input=data, timeout=timeout).strip()

    def get(*cmd):
        return json.loads(kube("get", *cmd, "-o", "json"))

    ds = get("daemonset", "daemon", "-n", platform)
    if not proxy_free(ds):
        raise RuntimeError("requires a proxy-free NodeAgent")
    nodes = get("nodes", "-l", f"misokube.com/tenant.{a}=true,misokube.com/tenant.{b}=true")
    workers = sorted(n["metadata"]["name"] for n in nodes["items"]
                     if n["metadata"]["labels"].get("misokube.com/policy-ready") == "true"
                     and "node-role.kubernetes.io/control-plane" not in n["metadata"]["labels"]
                     and any(c["type"] == "Ready" and c["status"] == "True" for c in n["status"]["conditions"]))
    if len(workers) < 2:
        raise RuntimeError("need two Ready workers assigned to both tenants")
    # Keep pressure off the first worker, used for the lab's external vCluster APIs.
    worker, backend = workers[-1], workers[0]
    if args.metrics_port is not None:
        verify_metrics_worker(args.context, worker, get("nodes")["items"])
    dns = get("service", "kube-dns", "-n", "kube-system")["spec"]["clusterIP"]
    api = get("service", "kubernetes", "-n", "default")["spec"]["clusterIP"]

    def agent(previous=None):
        deadline = time.monotonic() + 75
        while time.monotonic() < deadline:
            pods = get("pods", "-n", platform, "-l", "app=daemon", "--field-selector", f"spec.nodeName={worker}")
            for pod in pods["items"]:
                meta = pod["metadata"]
                if (meta["name"] != previous and not meta.get("deletionTimestamp") and pod["spec"].get("hostNetwork")
                        and any(o.get("controller") and o["uid"] == ds["metadata"]["uid"] for o in meta["ownerReferences"])
                        and any(c["type"] == "Ready" and c["status"] == "True" for c in pod["status"].get("conditions", []))):
                    return meta["name"]
            time.sleep(1)
        raise RuntimeError(f"no ready NodeAgent on {worker}")

    daemon = agent()

    def on_host(*cmd):
        return kube("-n", platform, "exec", daemon, "-c", "daemon", "--", *cmd)

    def status():
        state = parse_status(on_host("/daemon", "--service-status"))
        if not state["leaseActive"]:
            raise RuntimeError(f"inactive Service lease on {worker}")
        return state

    limits = status()["tenantLimits"]
    if not 4 <= limits["flowLimit"] <= 256:
        raise RuntimeError(f"use small test limits such as 64 flows and 96 reservations, got {limits}")
    print(f"Testing {a} and {b} on {worker}, backends on {backend}, limits {limits}", flush=True)
    cleanup.callback(kube, "delete", "namespace", "-l", f"misokube.com/quota-test={run}",
                     "--ignore-not-found", "--wait=false")
    items = [obj for ns, tenant in ((first, a), (second, b)) for obj in fixtures(ns, tenant, worker, backend, run)]
    kube("create", "-f", "-", data=json.dumps({"apiVersion": "v1", "kind": "List", "items": items}))
    vips, clients = {}, {}
    for ns, tenant in ((first, a), (second, b)):
        kube("-n", ns, "wait", "--for=condition=Ready", "pods", "--all", "--timeout=90s", timeout=95)
        if get("namespace", ns)["metadata"]["labels"]["misokube.com/tenant"] != tenant:
            raise RuntimeError(f"unexpected tenant binding for {ns}")
        vips[ns] = get("service", "echo", "-n", ns)["spec"]["clusterIP"]
        clients[ns] = get("pod", "client", "-n", ns)["status"]["podIP"]
    for _ in range(30):
        state = status()
        if set(vips.values()) <= state["generations"].keys() and set(clients.values()) <= set(state["sources"]):
            break
        time.sleep(1)
    else:
        raise RuntimeError("fixture clients and VIPs did not appear in the worker policy")

    def probe(ns, role):
        return ("-n", ns, "exec", "-i", "client", "--", "python", "-u", "-c", CLIENT, vips[ns], role, dns, api)

    # Seed both accounts before reading the baseline. Do not assume unused
    # budgets: vCluster NodePorts and Pod DNS can already consume capacity.
    kube(*probe(second, "warm"), data="")
    client = cleanup.enter_context(subprocess.Popen([*host, *probe(first, "held")], text=True,
                                                   stdin=subprocess.PIPE, stdout=subprocess.PIPE))
    cleanup.callback(client.kill)

    def response():
        if not select.select([client.stdout], [], [], 12)[0] or not (line := client.stdout.readline().strip()):
            raise RuntimeError("quota probe failed or timed out")
        return line

    if response() != "ready":
        raise RuntimeError("could not establish TCP and UDP controls")
    expected = {first: ["held-tcp", "held-udp"], second: ["warm-udp"]}
    before = status()
    resource, drops, other = ("reservations", "reservationDrops", "flowDrops") if args.expect_reservation_limit else (
        "flows", "flowDrops", "reservationDrops")
    ceiling = limits["reservationLimit" if args.expect_reservation_limit else "flowLimit"]

    def mappings(snapshot, frontend=f"{vips[first]}:8080"):
        return {(f["protocol"], f["client"], f["backend"], f["translated"], f["generation"])
                for f in snapshot["flows"] if f["frontend"] == frontend
                and f["client"].split(":")[0] == clients[first]}

    old_dns = mappings(before, f"{dns}:53")
    for phase in (("full", "restarted") if args.restart_agent else ("full",)):
        if phase == "restarted":
            kube("-n", platform, "delete", "pod", daemon, "--wait=false")
            daemon = agent(daemon)
            restored = status()
            if (mappings(restored) != mappings(before) or restored["mapID"] != before["mapID"]
                    or mappings(restored, f"{dns}:53") - old_dns != mappings(before, f"{dns}:53") - old_dns
                    or restored["tenantQuotas"][a]["flows"] < len(mappings(before)) + 2
                    or restored["tenantQuotas"][a][resource] != ceiling + 2
                    or restored["tenantQuotas"][a][drops] < before["tenantQuotas"][a][drops]):
                raise RuntimeError("worker restart lost pinned mappings or tenant charges")
            before = restored

        client.stdin.write(f"{phase} {limits['flowLimit']}\n")
        client.stdin.flush()
        count = int(response())
        kube(*probe(second, phase), data="")
        after = status()
        prior, current = before["tenantQuotas"], after["tenantQuotas"]
        # After restart the first two DNS sockets are still charged above
        # the ordinary ceiling. Fresh non-DNS admissions must still fail.
        used = ceiling + (2 if phase == "restarted" else 0)
        if (count < 1 or len(mappings(after)) != count + 2 or after["tenantLimits"] != limits
                or current[a][resource] != used or current[a]["flows"] > current[a]["reservations"]
                or current[a][drops] < prior[a][drops] + 2 or current[a][other] != prior[a][other]
                or any(current[b][k] != prior[b][k] for k in ("flowDrops", "reservationDrops"))):
            raise RuntimeError(f"unexpected quota accounting after {phase}: {prior} -> {current}, admitted {count}")
        for ns in expected:
            expected[ns].extend([f"{phase}-tcp", f"{phase}-udp"])
            wanted = expected[ns] + ([f"fill-{i}" for i in range(count)] if ns == first else [])
            actual = kube("-n", ns, "logs", "echo").splitlines()
            if sorted(actual) != sorted(wanted):
                raise RuntimeError(f"unexpected backend deliveries for {ns}: {actual}, expected {wanted}")
        client.stdin.write("dns\n")
        client.stdin.flush()
        ports = response()
        with_dns = status()
        held_flows = len(mappings(after)) + (2 if phase == "restarted" else 0)
        check_dns_admission(after, with_dns, a, clients[first], dns, ports, held_flows=held_flows)
        if mappings(with_dns) != mappings(after):
            raise RuntimeError("DNS pressure displaced an admitted connection")
        answer = on_host("nslookup", "-type=A", "kubernetes.default.svc.cluster.local.", dns)
        if api not in answer.split():
            raise RuntimeError(f"host DNS did not return {api}: {answer}")
        if args.metrics_port is not None:
            wait_for_metrics(worker, args.metrics_port, args.tenants, with_dns, resource, used + 2, held_flows)
        print(f"{phase}: {a} saturated {resource} at {used}, fresh UDP/TCP DNS via {dns} returned {api}, "
              f"usage {with_dns['tenantQuotas'][a]}, established TCP/UDP survived, {b} accepted fresh TCP/UDP, "
              f"host DNS and lease healthy", flush=True)
        before = with_dns


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--context", required=True, help="disposable kind host context")
    parser.add_argument("--platform-namespace", default="default")
    parser.add_argument("--tenants", nargs=2, default=("tenant-a", "tenant-b"))
    parser.add_argument("--restart-agent", action="store_true", help="replace only the pressure worker's NodeAgent")
    parser.add_argument("--metrics-port", type=int, help="check the pressure worker's loopback Service metrics")
    parser.add_argument("--expect-reservation-limit", action="store_true",
                        help="rerun after UDP expiry while the previous run's ports are still reserved")
    args = parser.parse_args()
    if not args.context.startswith("kind-") or args.tenants[0] == args.tenants[1]:
        parser.error("use a disposable kind context and two distinct tenants")
    if args.metrics_port is not None and not 1024 <= args.metrics_port <= 65535:
        parser.error("--metrics-port must be between 1024 and 65535")
    with ExitStack() as stack:
        check(args, stack)
