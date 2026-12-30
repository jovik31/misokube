#!/usr/bin/env python3
"""Exercise per-tenant Service limits on a disposable proxy-free kind cluster."""

import argparse
from contextlib import ExitStack
import json
import select
import subprocess
import time
import uuid

from service_status import parse_status, proxy_free


SERVER = r'''
import os, socketserver, threading

def echo(handler):
    for line in handler.rfile:
        os.write(1, line)
        handler.wfile.write(line)

class TCP(socketserver.StreamRequestHandler):
    handle = echo

class UDP(socketserver.DatagramRequestHandler):
    handle = echo

with socketserver.UDPServer(("0.0.0.0", 18080), UDP) as udp:
    threading.Thread(target=udp.serve_forever, daemon=True).start()
    with socketserver.ThreadingTCPServer(("0.0.0.0", 18080), TCP) as tcp:
        tcp.serve_forever()
'''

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


def fixtures(namespace, tenant, worker, backend, run):
    labels = {"misokube.com/tenant": tenant, "misokube.com/managed": "true",
              "misokube.com/quota-test": run, "pod-security.kubernetes.io/enforce": "baseline"}
    yield {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": namespace, "labels": labels}}
    for name, node, program in (("client", worker, "import time; time.sleep(600)"), ("echo", backend, SERVER)):
        yield {"apiVersion": "v1", "kind": "Pod",
               "metadata": {"namespace": namespace, "name": name, "labels": {"app": name}},
               "spec": {"nodeSelector": {"kubernetes.io/hostname": node}, "automountServiceAccountToken": False,
                        "terminationGracePeriodSeconds": 1, "containers": [
                            {"name": "probe", "image": "python:3.12-alpine", "command": ["python", "-u", "-c", program]}]}}
    yield {"apiVersion": "v1", "kind": "Service", "metadata": {"namespace": namespace, "name": "echo"},
           "spec": {"selector": {"app": "echo"}, "ports": [
               {"name": p.lower(), "protocol": p, "port": 8080, "targetPort": 18080} for p in ("UDP", "TCP")]}}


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
    parser.add_argument("--expect-reservation-limit", action="store_true",
                        help="rerun after UDP expiry while the previous run's ports are still reserved")
    args = parser.parse_args()
    if not args.context.startswith("kind-") or args.tenants[0] == args.tenants[1]:
        parser.error("use a disposable kind context and two distinct tenants")
    with ExitStack() as stack:
        check(args, stack)
