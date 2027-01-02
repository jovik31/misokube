#!/usr/bin/env python3

import argparse
from contextlib import ExitStack
import importlib.util
import ipaddress
import json
import re
import select
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import uuid

from service_status import CRICTL, agent_container, parse_status, proxy_free


COLORS = ("blue", "red")
PLATFORM_NAMESPACE = "default"
BPF_SERVICES = False
TENANT = "misokube.com/tenant"
OBJECT_NAME = "vcluster.loft.sh/object-name"
OBJECT_NAMESPACE = "vcluster.loft.sh/object-namespace"
LABEL_SERVICE = "kubernetes.io/service-name"
LABEL_MANAGER = "endpointslice.kubernetes.io/managed-by"
BASE_CASES = tuple(f"S{number}" for number in range(1, 13)) + ("D1", "D2", "D3", "D4", "D5")
LIFECYCLE_CASES = ("L1", "L2", "L3", "L4")
PROBE_IMAGE = "python:3.12-alpine"
STREAM_ECHO = """
import os
import socketserver
import threading

def record(data, peer):
    line = data + b"\\n"
    if b"-D5-" in data:
        line += data + f" from {peer[0]}:{peer[1]}\\n".encode()
    os.write(1, line)

class Datagram(socketserver.BaseRequestHandler):
    def handle(self):
        data, server = self.request
        record(data, self.client_address)
        server.sendto(data, self.client_address)

class Stream(socketserver.BaseRequestHandler):
    def handle(self):
        while data := self.request.recv(256):
            record(data, self.client_address)
            self.request.sendall(data)

with socketserver.ThreadingUDPServer(("0.0.0.0", 18080), Datagram) as udp:
    threading.Thread(target=udp.serve_forever, daemon=True).start()
    with socketserver.ThreadingTCPServer(("0.0.0.0", 18080), Stream) as tcp:
        tcp.serve_forever()
"""
# Connect both sockets before either can finish. One request addresses the
# Pod, the other its ClusterIP. After DNAT both reach the same server port.
PAIRED_CLIENT = """
import socket
import sys
from contextlib import ExitStack

client, protocol, pod, vip, first, token = sys.argv[1:]
targets = {"direct": (pod, 18080), "service": (vip, 8080)}
order = (first, "service" if first == "direct" else "direct")
kind = socket.SOCK_STREAM if protocol == "tcp" else socket.SOCK_DGRAM
with ExitStack() as stack:
    source_port = 0
    pending = []
    for path in order:
        sock = stack.enter_context(socket.socket(socket.AF_INET, kind))
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        sock.settimeout(3)
        sock.bind((client, source_port))
        source_port = sock.getsockname()[1]
        sock.connect(targets[path])
        payload = (token + "-" + path).encode()
        pending.append((sock, path, payload))
    for sock, path, payload in pending:
        if sock.getsockname() != (client, source_port):
            raise SystemExit("source port changed")
        sock.sendall(payload)
    for sock, path, payload in pending:
        if protocol == "tcp":
            peer = sock.getpeername()
            with sock.makefile("rb") as stream:
                reply = stream.read(len(payload))
        else:
            try:
                reply, peer = sock.recvfrom(256)
            except TimeoutError:
                reason = f"UDP {path} timed out on client port {source_port}, {first} first"
                if path == "direct" and first == "service":
                    reason += ". Check worker kernel support for Linux NAT fix 50d9ce9679dd"
                raise SystemExit(reason)
        if peer != targets[path] or reply != payload:
            raise SystemExit(f"{path} reply mismatch from {peer}: {reply!r}")
    print(source_port)
"""
KEEP_TCP = """
import socket
import sys

address, token = sys.argv[1:]
with socket.create_connection((address, 8080), timeout=3) as sock:
    before = ("before-" + token).encode()
    sock.sendall(before)
    if sock.recv(256) != before:
        raise SystemExit("stream did not echo before replacement")
    print("established", flush=True)
    if not sys.stdin.readline():
        raise SystemExit("test ended before replacement")
    try:
        sock.sendall(("after-" + token).encode())
        print("unexpected data" if sock.recv(256) else "closed")
    except (TimeoutError, ConnectionError):
        print("closed")
"""
DNS_CLIENT = """
import os, socket, struct

def dns_query(address, protocol, name):
    query_id = os.urandom(2)
    question = b""
    for label in name.strip(".").split("."):
        question += bytes([len(label)]) + label.encode()
    question += bytes.fromhex("0000010001")
    payload = query_id + bytes.fromhex("01000001000000000000") + question
    timeout_result = "no reply"
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM if protocol == "tcp" else socket.SOCK_DGRAM) as sock:
            sock.settimeout(2)
            sock.connect((address, 53))
            if protocol == "tcp":
                timeout_result = "connected without DNS reply"
                with sock.makefile("rb") as stream:
                    sock.sendall(struct.pack("!H", len(payload)) + payload)
                    length, = struct.unpack("!H", stream.read(2))
                    reply = stream.read(length)
                    if len(reply) != length:
                        raise ValueError("incomplete TCP DNS response")
            else:
                sock.send(payload)
                reply = sock.recv(4096)
    except TimeoutError:
        return timeout_result

    flags, questions, answers = struct.unpack_from("!HHH", reply, 2)
    end_question = 12 + len(question)
    if (reply[:2] != query_id or not flags & 0x8000 or flags & 0x7a0f
            or questions != 1 or reply[12:end_question] != question):
        raise ValueError(f"unexpected DNS response flags=0x{flags:04x} questions={questions}")

    def skip_name(offset):
        while size := reply[offset]:
            if size & 0xc0 == 0xc0 and offset + 1 < len(reply):
                return offset + 2
            if size > 63:
                raise ValueError("invalid DNS name")
            offset += size + 1
        return offset + 1

    offset = end_question
    addresses = set()
    for _ in range(answers):
        offset = skip_name(offset)
        rtype, rclass, _, size = struct.unpack_from("!HHIH", reply, offset)
        offset += 10
        data = reply[offset:offset + size]
        if len(data) != size:
            raise ValueError("incomplete DNS answer")
        if (rtype, rclass) == (1, 1):
            addresses.add(socket.inet_ntoa(data))
        offset += size
    if not addresses:
        raise ValueError("DNS response has no IPv4 answers")
    return " ".join(sorted(addresses))
"""
DNS_QUERY = DNS_CLIENT + """
import sys
print(dns_query(*sys.argv[1:]))
"""
TCP_CONNECT = """
import socket
import sys

try:
    with socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=2):
        print("connected")
except TimeoutError:
    print("connect timed out")
"""

spec = importlib.util.spec_from_file_location(
    "service_policy_fixture", Path(__file__).with_name("service-policy.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)


def command(args, *, data=None, timeout=30, check=True):
    result = subprocess.run(
        list(map(str, args)), text=True, capture_output=True, timeout=timeout,
        input=None if data is None else json.dumps(data), check=False)
    if check and result.returncode:
        raise RuntimeError(f"{' '.join(map(str, args))}: {result.stderr or result.stdout}")
    return result.stdout.strip()


def kube_args(cluster, *args):
    config = CONFIGS[cluster]
    prefix = ("--kubeconfig", config) if config else ()
    context = ("--context", CONTEXT) if cluster == "host" else ()
    return ("kubectl", *map(str, (*prefix, *context, *args)))


def kube(cluster, *args, **kwargs):
    return command(kube_args(cluster, *args), **kwargs)


def host_ns(color):
    return HOST_NAMESPACES[color]


def objects(cluster, kind, namespace, *args):
    return json.loads(kube(cluster, "-n", namespace, "get", kind, *args, "-o", "json"))["items"]


def find_host(color, kind, name, namespace=None):
    namespace = namespace or NS
    for obj in objects("host", kind, host_ns(color)):
        meta = obj["metadata"]
        annotations = meta.get("annotations", {})
        if (annotations.get(OBJECT_NAME), annotations.get(OBJECT_NAMESPACE)) == (name, namespace):
            return obj
        if meta["name"] == f"{name}-x-{namespace}-x-{RELEASES[color]}":
            return obj
    raise LookupError(f"host {kind} for {color}/{namespace}/{name} missing")


def wait_for(description, check, timeout=75):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            result = check()
            if result:
                return result
        except (RuntimeError, LookupError, subprocess.TimeoutExpired) as error:
            last = error
        time.sleep(2)
    raise RuntimeError(f"{description} timed out" + (f": {last}" if last else ""))


def pod(name, worker, *, echo=False, program=None):
    return {
        "apiVersion": "v1", "kind": "Pod",
        "metadata": {"name": name, "namespace": NS, "labels": {"app": name}},
        "spec": {
            "nodeSelector": {"kubernetes.io/hostname": worker},
            "serviceAccountName": "probe",
            "automountServiceAccountToken": False,
            "terminationGracePeriodSeconds": 1,
            "containers": [{
                "name": "probe", "image": PROBE_IMAGE,
                "command": ["python", "-u", "-c",
                            program or (fixture.ECHO if echo else "import time; time.sleep(86400)")],
            }],
        },
    }


def service(name, selector=None):
    service_spec = {"type": "ClusterIP", "ports": [
        {"name": name, "protocol": protocol, "port": 8080, "targetPort": 18080}
        for name, protocol in (("tcp", "TCP"), ("udp", "UDP"))
    ]}
    if selector:
        service_spec["selector"] = {"app": selector}
    return {"apiVersion": "v1", "kind": "Service", "metadata": {
        "name": name, "namespace": NS,
    }, "spec": service_spec}


def apply(cluster, items):
    return kube(cluster, "apply", "-f", "-", data={"kind": "List", "apiVersion": "v1", "items": items})


def create_fixtures():
    echo = STREAM_ECHO if BPF_SERVICES else fixture.ECHO
    for color in COLORS:
        pods = [pod("client", WORKERS[0]), pod("local", WORKERS[0], program=echo),
                pod("remote", WORKERS[1], program=echo)]
        kube(color, "create", "namespace", NS)
        CREATED_NAMESPACES.append(color)
        kube(color, "-n", NS, "create", "serviceaccount", "probe")
        print(apply(color, [
            *pods,
            service("local", "local"),
            service("remote", "remote"),
        ]), flush=True)
    for color in COLORS:
        for name in ("client", "local", "remote"):
            obj = wait_for(f"{color}/{name} to sync", lambda: find_host(color, "pods", name), timeout=120)
            host_name = obj["metadata"]["name"]
            print(kube("host", "-n", host_ns(color), "wait", "pod/" + host_name,
                       "--for=condition=Ready", "--timeout=110s", timeout=115), flush=True)


def describe(color, kind, name, namespace=None):
    obj = find_host(color, kind, name, namespace)
    meta = obj["metadata"]
    return {
        "name": meta["name"], "namespace": meta["namespace"], "uid": meta["uid"],
        "labels": meta.get("labels", {}), "annotations": {
            key: value for key, value in meta.get("annotations", {}).items()
            if key.startswith("vcluster.loft.sh/object-")
        },
        "spec": obj["spec"] if kind == "services" else {
            "node": obj["spec"].get("nodeName"), "dnsConfig": obj["spec"].get("dnsConfig"),
            "podIP": obj.get("status", {}).get("podIP"),
            "phase": obj.get("status", {}).get("phase"),
            "ready": any(c["type"] == "Ready" and c["status"] == "True"
                         for c in obj["status"].get("conditions", [])),
        },
    }


def snapshot():
    state = {}
    for color in COLORS:
        state[color] = {}
        for name in ("local", "remote", "kube-dns"):
            namespace = "kube-system" if name == "kube-dns" else NS
            svc = describe(color, "services", name, namespace)
            slices = objects("host", "endpointslices", host_ns(color), "-l", f"{LABEL_SERVICE}={svc['name']}")
            state[color][name] = {
                "service": svc, "slices": [{
                    "manager": s["metadata"]["labels"].get(LABEL_MANAGER),
                    "ownerReferences": s["metadata"].get("ownerReferences", []),
                    "endpoints": s["endpoints"], "ports": s["ports"],
                } for s in slices]
            }
        state[color]["pods"] = {name: describe(color, "pods", name) for name in ("client", "local", "remote")}
    (ROOT / "host-resources.json").write_text(json.dumps(state, indent=2) + "\n")
    return state


def vip(color, name, namespace=None):
    return find_host(color, "services", name, namespace)["spec"]["clusterIP"]


def exec_probe(color, code, *args, client="client"):
    name = find_host(color, "pods", client)["metadata"]["name"]
    return kube("host", "-n", host_ns(color), "exec", name, "--", "python", "-c", code, *args, timeout=14)


def app(source, address, protocol, tag, port=8080, *, client="client"):
    return exec_probe(source, fixture.CLIENT, protocol, address, str(port), tag, "2", client=client)


def backend_logs(color, backend):
    name = find_host(color, "pods", backend)["metadata"]["name"]
    return kube("host", "-n", host_ns(color), "logs", name).splitlines()


def received(color, backend, tag):
    return tag in backend_logs(color, backend)


def check_app(source, owner, backend, address, tag, allowed, port=8080, *, client="client"):
    details = []
    for protocol in ("TCP", "UDP"):
        token = f"{RUN}-{tag}-{source}-{owner}-{backend}-{protocol}-{time.time_ns()}"
        output = app(source, address, protocol, token, port, client=client)
        reached = received(owner, backend, token)
        reply_ok = output == f"{address}:{port} {token}"
        details.append(f"{source}/{client} → {owner}/{backend} {address}:{port} {protocol} "
                       f"reply={reply_ok} delivered={reached}")
        if (allowed and not (reply_ok and reached)) or (not allowed and (output != "no reply" or reached)):
            raise RuntimeError(f"{tag}: " + "; ".join(details) + f"; client={output}")
    return details


def check_isolation(tag, targets, port):
    details = []
    for backend in ("local", "remote"):
        addresses = {owner: targets(owner, backend) for owner in COLORS}

        def verify_own(phase):
            for owner, address in addresses.items():
                details.extend(check_app(owner, owner, backend, address, f"{tag}-{phase}", True, port))

        verify_own("before")
        for source, owner in (("blue", "red"), ("red", "blue")):
            details.extend(check_app(source, owner, backend, addresses[owner], tag, False, port))
        verify_own("after")
    return details


def daemon_kube(node, operation, *args):
    daemon = kube("host", "-n", PLATFORM_NAMESPACE, "get", "pod", "-l", "app=daemon",
                  "--field-selector", f"spec.nodeName={node},status.phase=Running", "-o", "name").splitlines()
    if len(daemon) != 1:
        raise RuntimeError(f"expected one running NodeAgent on {node}, found {daemon}")
    return kube("host", "-n", PLATFORM_NAMESPACE, operation, daemon[0], "-c", "daemon", *args)


def daemon_exec(node, *args, container=None):
    if container:
        # During L2 the worker cannot reach the API to authenticate
        # kubectl exec. Use its original running container via the local CRI.
        return command(("docker", "exec", node, *CRICTL, "exec", container, *args), timeout=4)
    return daemon_kube(node, "exec", "--", *args)


def bpf_status(node, container=None):
    status = parse_status(daemon_exec(node, "/daemon", "--service-status", container=container))
    if not container and not status["leaseActive"]:
        raise RuntimeError(f"inactive eBPF Service lease on {node}")
    return status


def list_guard(node):
    if BPF_SERVICES:
        return json.dumps(bpf_status(node), indent=2)
    return daemon_kube(node, "exec", "--", "nft", "list", "table", "ip", "misokube_service")


def save_guard(node, phase, container=None):
    if BPF_SERVICES:
        status = bpf_status(node, container)
        (ROOT / f"{phase}-bpf.json").write_text(json.dumps(status, indent=2) + "\n")
        return status
    (ROOT / f"{phase}-nftables.txt").write_text(list_guard(node) + "\n")


def measure_service_counters(case, probe, *chains):
    def snapshot():
        if BPF_SERVICES:
            status = bpf_status(WORKERS[0])
            return status["mapID"], {name: status["counters"][name] for name in chains}
        table = json.loads(daemon_kube(WORKERS[0], "exec", "--", "nft", "-j", "-a", "list", "table",
                                       "ip", "misokube_service"))["nftables"]
        counts = {name: 0 for name in chains}
        seen = set()
        for item in table:
            rule = item.get("rule", {})
            name = rule.get("chain")
            if name in counts:
                for expr in rule["expr"]:
                    if "counter" in expr:
                        seen.add(name)
                        counts[name] += expr["counter"]["packets"]
        if seen != set(chains):
            raise RuntimeError(f"missing Service counters: {sorted(set(chains) - seen)}")
        handle, = (item["table"]["handle"] for item in table if "table" in item)
        return handle, counts

    for _ in range(3):
        before_handle, before = snapshot()
        details = probe()
        after_handle, after = snapshot()
        if before_handle != after_handle:
            continue
        delta = {name: after[name] - before[name] for name in chains}
        (ROOT / f"{case}-service-counters.json").write_text(json.dumps(delta, indent=2) + "\n")
        if any(value <= 0 for value in delta.values()):
            raise RuntimeError(f"{case} expected Service counters to increase: {delta}")
        return [*details, f"Service counter deltas: {delta}"]
    raise RuntimeError(f"{case} policy was replaced during each counter sample")


def has_grant(node, address):
    return service_generation(node, address) is not None


def service_generation(node, address):
    if BPF_SERVICES:
        return bpf_status(node)["generations"].get(address)
    rules = daemon_kube(node, "exec", "--", "nft", "list", "map",
                        "ip", "misokube_service", "service_generations")
    match = re.search(rf"\b{re.escape(address)}\s*:\s*goto generation_(\d+)\b", rules)
    return int(match.group(1)) if match else None


def check_ready_layout(state):
    for color in COLORS:
        pods = state[color]["pods"]
        for name, worker in (("client", WORKERS[0]), ("local", WORKERS[0]), ("remote", WORKERS[1])):
            if pods[name]["spec"]["node"] != worker:
                raise RuntimeError(f"{color}/{name} was not placed on {worker}")


def wait_for_service_decision(service, reason):
    metadata = service["metadata"]
    fields = (f'namespace="{metadata["namespace"]}"', f'service="{metadata["name"]}"',
              f'vip="{service["spec"]["clusterIP"]}"', f'reason="{reason}"')

    def matching_line():
        logs = daemon_kube(WORKERS[0], "logs", "--tail=500")
        return next((line for line in logs.splitlines() if all(field in line for field in fields)), "")

    return wait_for(f"observe {reason} decision for {metadata['name']}", matching_line, timeout=30)


def wrong_backend():
    blue = find_host("blue", "services", "local")
    red = find_host("red", "pods", "local")
    name = f"{NS}-foreign-backend"
    svc_name = blue["metadata"]["name"]
    blue_vip = blue["spec"]["clusterIP"]
    check_app("blue", "blue", "local", blue_vip, "S7-baseline", True)
    obj = {
        "apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
        "metadata": {
            "name": name, "namespace": host_ns("blue"),
            "labels": {LABEL_SERVICE: svc_name, LABEL_MANAGER: "lab.misokube.com"},
            "ownerReferences": [{"apiVersion": "v1", "kind": "Service",
                                 "name": svc_name, "uid": blue["metadata"]["uid"], "controller": True}],
        },
        "addressType": "IPv4",
        "ports": [{"name": "tcp", "port": 18080, "protocol": "TCP"},
                  {"name": "udp", "port": 18080, "protocol": "UDP"}],
        "endpoints": [{
            "addresses": [red["status"]["podIP"]], "conditions": {"ready": True},
            "targetRef": {"kind": "Pod", "namespace": host_ns("red"),
                          "name": red["metadata"]["name"], "uid": red["metadata"]["uid"]},
        }],
    }
    try:
        apply("host", [obj])
        wait_for("withdraw blue grant", lambda: not has_grant(WORKERS[0], blue_vip))
        withdrawn = save_guard(WORKERS[0], "S7-withdrawn")
        if BPF_SERVICES and blue_vip in withdrawn["generations"]:
            raise RuntimeError(f"invalid EndpointSlice left an eBPF grant for {blue_vip}")

        decision = wait_for_service_decision(blue, "invalid_endpointslice_ownership")
        (ROOT / "S7-nodeagent.log").write_text(decision + "\n")
        for protocol in ("TCP", "UDP"):
            token = f"{RUN}-S7-{protocol}-{time.time_ns()}"
            if app("blue", blue_vip, protocol, token) != "no reply" or any(
                received(color, "local", token) for color in COLORS
            ):
                raise RuntimeError(f"{protocol} request reached a backend with an invalid EndpointSlice")
    finally:
        kube("host", "-n", host_ns("blue"), "delete", "endpointslice", name, "--ignore-not-found")
        wait_for("recover blue grant", lambda: has_grant(WORKERS[0], blue_vip))
    return ["Blue grant withdrawn after an extra custom-managed EndpointSlice advertised a ready Red Pod.",
            "The NodeAgent logged invalid_endpointslice_ownership and neither backend received a request.",
            *check_app("blue", "blue", "local", blue_vip, "S7-recovered", True)]


def service_delete():
    name = "delete-probe"
    apply("blue", [service(name, "local")])
    address = wait_for("sync disposable Service", lambda: vip("blue", name))
    wait_for("install disposable Service grant", lambda: has_grant(WORKERS[0], address))
    check_app("blue", "blue", "local", address, "S8-baseline", True)
    kube("blue", "-n", NS, "delete", "service", name)
    wait_for("withdraw deleted Service grant", lambda: not has_grant(WORKERS[0], address))
    if BPF_SERVICES and address in save_guard(WORKERS[0], "S8-deleted")["generations"]:
        raise RuntimeError(f"deleted VIP {address} still has an eBPF grant")
    datapath = "the pinned eBPF policy" if BPF_SERVICES else "nftables"
    return [f"{address} disappeared from {datapath} after deleting virtual Service",
            *check_app("blue", "blue", "local", address, "S8-deleted", False)]


def restart_agents():
    state = snapshot()
    before = save_guard(WORKERS[0], "S9-before")
    kube("host", "-n", PLATFORM_NAMESPACE, "rollout", "restart", "daemonset/daemon")
    kube("host", "-n", PLATFORM_NAMESPACE, "rollout", "status", "daemonset/daemon", "--timeout=150s", timeout=155)
    for color in COLORS:
        for name in ("client", "local", "remote"):
            if describe(color, "pods", name)["uid"] != state[color]["pods"][name]["uid"]:
                raise RuntimeError(f"workload {color}/{name} was replaced during NodeAgent restart")
    wait_for("restore Service policies", lambda: all(
        has_grant(WORKERS[0], vip(color, backend)) for color in COLORS for backend in ("local", "remote")))
    after = save_guard(WORKERS[0], "S9-after")
    if BPF_SERVICES:
        for color in COLORS:
            for backend in ("local", "remote"):
                address = state[color][backend]["service"]["spec"]["clusterIP"]
                if (address not in before["generations"] or
                        after["generations"].get(address) != before["generations"][address]):
                    raise RuntimeError(f"eBPF Service generation changed for {address} during NodeAgent restart")
    return [detail for color in COLORS for backend in ("local", "remote") for detail in
            check_app(color, color, backend, vip(color, backend), "S9", True)]


def selectorless_service():
    name = "selectorless"
    apply("blue", [service(name)])
    backend = json.loads(kube("blue", "-n", NS, "get", "pod", "local", "-o", "json"))
    slice_obj = {
        "apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
        "metadata": {"name": name + "-lab", "namespace": NS,
                     "labels": {LABEL_SERVICE: name, LABEL_MANAGER: "lab.misokube.com"}},
        "addressType": "IPv4",
        "ports": [{"name": "tcp", "port": 18080, "protocol": "TCP"},
                  {"name": "udp", "port": 18080, "protocol": "UDP"}],
        "endpoints": [{"addresses": [backend["status"]["podIP"]], "conditions": {"ready": True}}],
    }
    apply("blue", [slice_obj])
    host_service = wait_for("sync selectorless Service", lambda: find_host("blue", "services", name))
    address = host_service["spec"]["clusterIP"]
    label = f"{LABEL_SERVICE}={host_service['metadata']['name']}"
    wait_for("sync selectorless EndpointSlice", lambda: objects(
        "host", "endpointslices", host_ns("blue"), "-l", label))
    decision = wait_for_service_decision(host_service, "missing_selector")
    (ROOT / "S10-nodeagent.log").write_text(decision + "\n")
    if has_grant(WORKERS[0], address):
        raise RuntimeError(f"selectorless VIP {address} was registered")
    return [f"Selectorless VIP {address} had a synced EndpointSlice and a missing_selector decision",
            *check_app("blue", "blue", "local", vip("blue", "local"), "S10-control", True),
            *check_app("blue", "blue", "local", address, "S10", False)]


def forged_service_label():
    kube("blue", "-n", NS, "label", "service", "local", f"{TENANT}={TENANTS['red']}", "--overwrite")
    try:
        observed = wait_for("sync forged label", lambda: find_host(
            "blue", "services", "local")["metadata"]["labels"].get(TENANT) == TENANTS["red"], timeout=30)
        if not observed:
            raise RuntimeError("Host never observed the forged label")
        address = vip("blue", "local")
        return ["Forged Service tenant label synced to host",
                *check_app("blue", "blue", "local", address, "S12-own", True),
                *check_app("red", "blue", "local", address, "S12-foreign", False)]
    finally:
        kube("blue", "-n", NS, "label", "service", "local", TENANT + "-", check=False)


def dns(source, owner, protocol):
    return exec_probe(source, DNS_QUERY, vip(owner, "kube-dns", "kube-system"), protocol,
                      f"local.{NS}.svc.cluster.local")


def dns_same():
    details = []
    failures = []
    for color in COLORS:
        expected = vip(color, "local")
        try:
            result = exec_probe(color, "import os,socket,sys; os.environ['RES_OPTIONS']='attempts:1 timeout:2'; print(socket.gethostbyname(sys.argv[1]))",
                                f"local.{NS}.svc.cluster.local.")
            if result != expected:
                raise RuntimeError(f"resolved unexpected address {result}")
            details.append(f"{color} normal lookup → {result}")
        except (RuntimeError, subprocess.TimeoutExpired) as error:
            failures.append(f"{color} normal lookup failed: {str(error).splitlines()[-1]}")
        for protocol in ("udp", "tcp"):
            try:
                answer = dns(color, color, protocol)
                if answer != expected:
                    raise RuntimeError(f"expected {expected}, got {answer}")
                details.append(f"{color} own DNS VIP over {protocol}: {answer}")
            except (RuntimeError, subprocess.TimeoutExpired) as error:
                failures.append(f"{color} own DNS VIP over {protocol} failed: {str(error).splitlines()[-1]}")
    if failures:
        raise RuntimeError("; ".join(details + failures))
    return details


def dns_cross(same_status):
    if same_status != "PASS":
        return "BLOCKED", ["Own-tenant DNS positive control failed."]
    details = []
    for source, owner in (("blue", "red"), ("red", "blue")):
        for protocol in ("udp", "tcp"):
            answer = dns(source, owner, protocol)
            if answer != "no reply":
                raise RuntimeError(f"{source} unexpectedly got a {protocol} answer from {owner}: {answer}")
            details.append(f"{source} → {owner} DNS VIP over {protocol}: no reply")
    details.extend(dns_same())
    return "PASS", details


def shared_dns_opt_in():
    namespace = host_ns("blue")
    key = "misokube.com/allow-host-dns"
    host_dns = json.loads(kube("host", "-n", "kube-system", "get", "service", "kube-dns", "-o", "json"))
    address = host_dns["spec"]["clusterIP"]
    host_service = find_host("red", "services", "local")
    service_name = host_service["metadata"]["name"]
    expected = host_service["spec"]["clusterIP"]
    name = f"{service_name}.{host_ns('red')}.svc.cluster.local."
    current = json.loads(kube("host", "get", "namespace", namespace, "-o", "json"))
    before = current["metadata"].get("annotations", {}).get(key)

    def query(color, protocol):
        return exec_probe(color, DNS_QUERY, address, protocol, name)

    for color in COLORS:
        for protocol in ("udp", "tcp"):
            if query(color, protocol) != "no reply":
                raise RuntimeError(f"{color} accessed shared host DNS without opting in over {protocol}")
    try:
        kube("host", "annotate", "namespace", namespace, f"{key}=true", "--overwrite")
        for protocol in ("udp", "tcp"):
            wait_for(f"opt in to shared host DNS over {protocol}",
                     lambda: query("blue", protocol) == expected, timeout=30)
            if query("red", protocol) != "no reply":
                raise RuntimeError(f"Blue's opt-in also opened host DNS for Red over {protocol}")
    finally:
        annotation = f"{key}={before}" if before is not None else f"{key}-"
        kube("host", "annotate", "namespace", namespace, annotation, "--overwrite")
    for protocol in ("udp", "tcp"):
        wait_for(f"withdraw shared DNS opt-in over {protocol}",
                 lambda: query("blue", protocol) == "no reply", timeout=30)
    return ["Host DNS blocked for both tenants on TCP and UDP by default.",
            "The administrator opt-in enabled Blue only. Its removal restored the deny."]


def host_access_isolation():
    endpoint = objects("host", "endpointslices", "default", "-l", f"{LABEL_SERVICE}=kubernetes")[0]
    api_ip = endpoint["endpoints"][0]["addresses"][0]
    api_port = next(port["port"] for port in endpoint["ports"] if port["name"] == "https")
    metrics = json.loads(kube("host", "-n", "kube-system", "get", "service", "metrics-server", "-o", "json"))
    metrics_ip = metrics["spec"]["clusterIP"]
    metrics_port = metrics["spec"]["ports"][0]["port"]
    kube("host", "top", "nodes")
    command(("docker", "exec", WORKERS[0], "bash", "-c",
             'timeout 3 bash -c "exec 3<>/dev/tcp/$1/$2"', "probe", api_ip, api_port), timeout=5)

    details = []
    for color in COLORS:
        for name, address, port in (("host API endpoint", api_ip, api_port), ("host Metrics Server", metrics_ip, metrics_port)):
            outcome = exec_probe(color, TCP_CONNECT, address, str(port))
            if outcome != "connect timed out":
                raise RuntimeError(f"{color} TCP handshake to {name}: {outcome}")
            details.append(f"{color} TCP handshake denied to {name}")
        kube(color, "--request-timeout=5s", "get", "namespace", NS, "-o", "name")
    return [*details, "Host API and Metrics Server worked from the platform, and both virtual APIs remained reachable."]


def virtual_api_isolation():
    details = []
    for owner in COLORS:
        release = RELEASES[owner]
        service = json.loads(kube("host", "-n", host_ns(owner), "get", "service", release, "-o", "json"))
        address = service["spec"]["clusterIP"]
        wait_for(f"install {release} virtual API grant", lambda: has_grant(WORKERS[0], address))
        for source in COLORS:
            expected = "connected" if source == owner else "connect timed out"
            outcome = exec_probe(source, TCP_CONNECT, address, "443")
            if outcome != expected:
                raise RuntimeError(f"{source} TCP handshake to {release} API VIP: {outcome}, expected {expected}")
            details.append(f"{source} → {release} API VIP {address}:443: {outcome}")
        kube(owner, "--request-timeout=5s", "get", "namespace", NS, "-o", "name")
        details.append(f"{release} API returned the fixture Namespace via its tenant kubeconfig")
    return details


def wait_for_backend_policy(worker, address, backend_ip, *, present):
    # The client VIP grant and the backend worker's local Pod lease are
    # published independently. Observe withdrawal before accepting the same
    # IP again. Poll kernel state only, never retry a traffic assertion.
    def converged():
        services, sources = worker_policy_entries(worker)
        return (address in services) == present and (backend_ip in sources) == present

    action = "publish" if present else "withdraw"
    wait_for(f"{worker} to {action} VIP {address} and backend lease {backend_ip}", converged)


def backend_ip_reuse_at(placement, worker):
    name = f"reused-{placement}"
    apply("blue", [pod(name, worker, program=STREAM_ECHO), service(name, name)])
    address = wait_for("sync backend replacement Service", lambda: vip("blue", name))
    wait_for("install original backend grant", lambda: has_grant(WORKERS[0], address))
    service_uid = find_host("blue", "services", name)["metadata"]["uid"]
    before = find_host("blue", "pods", name)

    def generation():
        return service_generation(WORKERS[0], address)

    original_generation = wait_for("read original Service generation", generation)
    wait_for_backend_policy(worker, address, before["status"]["podIP"], present=True)
    check_app("blue", "blue", name, address, f"L1-{placement}-before", True)
    client = find_host("blue", "pods", "client")["metadata"]["name"]
    token = f"{RUN}-held-{placement}"
    args = kube_args("host", "-n", host_ns("blue"), "exec", "-i", client, "--",
                     "python", "-u", "-c", KEEP_TCP, address, token)
    with subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.STDOUT, text=True) as stream:
        try:
            if not select.select([stream.stdout], [], [], 10)[0] or stream.stdout.readline().strip() != "established":
                raise RuntimeError(f"{placement} TCP stream never established")
            status, details = replace_backend(placement, worker, name, address, before, service_uid,
                                              original_generation, generation)
            output, _ = stream.communicate(input="check\n", timeout=10)
            if output.strip() != "closed" or received("blue", name, f"after-{token}"):
                raise RuntimeError(f"{placement} old TCP stream reached the replacement: {output}")
            return status, [*details, "Established TCP stream stopped at backend replacement."]
        finally:
            if stream.poll() is None:
                stream.kill()


def replace_backend(placement, worker, name, address, before, service_uid, original_generation, generation):
    kube("blue", "-n", NS, "delete", "pod", name, "--wait=false")
    kube("host", "-n", host_ns("blue"), "wait", "pod/" + before["metadata"]["name"],
         "--for=delete", "--timeout=60s", timeout=65)
    wait_for("withdraw grant after Pod deletion", lambda: not has_grant(WORKERS[0], address))
    for protocol in ("TCP", "UDP"):
        if app("blue", address, protocol, f"{RUN}-L1-deleted") != "no reply":
            raise RuntimeError(f"{protocol} VIP replied after its backend grant was withdrawn")
    retired_at = time.monotonic()
    old_ip = before["status"]["podIP"]
    early = f"early-{placement}"
    apply("blue", [pod(early, worker)])
    early_ip = wait_for("assign an address to a Pod during retirement",
                        lambda: find_host("blue", "pods", early).get("status", {}).get("podIP"))
    if early_ip == old_ip:
        raise RuntimeError(f"{placement} Pod address was reused before the policy lease expired")
    kube("blue", "-n", NS, "delete", "pod", early, "--wait=false")
    wait_for_backend_policy(worker, address, old_ip, present=False)
    # The quarantine includes the 45-second kernel lease, an in-flight API
    # read, and scheduled reconciliation on both sides of the wait.
    time.sleep(max(0, 68 - (time.monotonic() - retired_at)))
    apply("blue", [pod(name, worker, program=STREAM_ECHO)])

    def replacement():
        obj = find_host("blue", "pods", name)
        return obj if obj["metadata"]["uid"] != before["metadata"]["uid"] else None

    wait_for("sync replacement backend", replacement)
    wait_for("publish replacement backend grant", lambda: has_grant(WORKERS[0], address))
    after = find_host("blue", "pods", name)
    new_ip = after["status"]["podIP"]
    if find_host("blue", "services", name)["metadata"]["uid"] != service_uid:
        raise RuntimeError(f"{placement} Service UID changed during backend replacement")
    current_generation = generation()
    if old_ip == new_ip and current_generation <= original_generation:
        raise RuntimeError(f"{placement} reused backend IP without rotating the Service generation")
    wait_for_backend_policy(worker, address, new_ip, present=True)
    details = [f"{placement} early allocation used {early_ip} while {old_ip} was reserved",
               f"{placement} backend UID {before['metadata']['uid']} → {after['metadata']['uid']}, "
               f"IP {old_ip} → {new_ip}, generation {original_generation} → {current_generation}",
               *check_app("blue", "blue", name, address, f"L1-{placement}-after", True)]
    return ("PASS" if old_ip == new_ip else "BLOCKED"), details


def backend_ip_reuse():
    local_status, local_details = backend_ip_reuse_at("local", WORKERS[0])
    remote_status, remote_details = backend_ip_reuse_at("remote", WORKERS[1])
    status = "PASS" if local_status == remote_status == "PASS" else "BLOCKED"
    return status, local_details + remote_details


POLICY_TAINT = "misokube.com/policy-unavailable"
POLICY_READY = "misokube.com/policy-ready"


def worker_state(node):
    return json.loads(kube("host", "get", "node", node, "-o", "json"))


def policy_blocked(worker):
    return (POLICY_READY not in worker["metadata"]["labels"] and
            any(t["key"] == POLICY_TAINT and t["effect"] == "NoSchedule" and t.get("value") == "true"
                for t in worker["spec"].get("taints", [])))


def policy_eligible(worker):
    return (worker["metadata"]["labels"].get(POLICY_READY) == "true" and
            not any(t["key"] == POLICY_TAINT and t["effect"] == "NoSchedule"
                    for t in worker["spec"].get("taints", [])))


def verify_pod_admission(namespace, name, node):
    def expect_denial(*args, policy="misokube-worker-eligibility", **kwargs):
        try:
            kube("host", *args, "--dry-run=server", **kwargs)
        except RuntimeError as err:
            if policy not in str(err) or "denied request" not in str(err):
                raise
            return
        raise RuntimeError(f"Expected {policy} to deny the tenant Pod")

    obj = pod(name, node)
    obj["metadata"]["namespace"] = namespace
    obj["spec"]["serviceAccountName"] = "default"
    # Exercise Namespace-based admission even when the Pod has no tenant label.
    obj["metadata"].pop("labels", None)
    kube("host", "create", "-f", "-", "--dry-run=server", data=obj)
    for toleration in ({"operator": "Exists"},
                       {"key": POLICY_TAINT, "value": "true", "effect": "NoSchedule"}):
        obj["spec"]["tolerations"] = [toleration]
        expect_denial("create", "-f", "-", data=obj)
    existing = find_host("blue", "pods", "client")
    tolerations = existing["spec"].get("tolerations", [])
    tolerations.append({"key": POLICY_TAINT, "operator": "Exists"})
    expect_denial("-n", namespace, "patch", "pod", existing["metadata"]["name"], "--type=merge",
                  "-p", json.dumps({"spec": {"tolerations": tolerations}}))
    obj["spec"].pop("tolerations")
    obj["metadata"]["labels"] = {"app": "vcluster", "release": TENANTS["blue"]}
    expect_denial("create", "-f", "-", data=obj, policy="misokube-vcluster-api-pods")


def worker_policy_entries(node, container=None):
    # kubectl exec can block on kubelet authentication during the very
    # partition we are timing. Read one local snapshot through kind instead.
    if BPF_SERVICES:
        status = bpf_status(node, container)
        return set(status["generations"]), set(status["sources"])
    raw = command(("docker", "exec", node, "nft", "-j", "list", "table", "ip", "misokube_service"), timeout=4)
    objects = {(kind, obj["name"]): obj.get("elem", []) for item in json.loads(raw)["nftables"]
               for kind, obj in item.items() if kind in ("map", "set")}
    # Missing objects or unreadable data must never count as a withdrawal.
    services = {entry[0] for entry in objects["map", "service_generations"]}
    sources = {entry if isinstance(entry, str) else entry["elem"]["val"]
               for entry in objects["set", "fresh_sources"]}
    return services, sources


def api_watch_outage():
    probe_name = f"{NS}-fencing"
    try:
        return check_worker_fencing(probe_name)
    finally:
        kube("host", "-n", host_ns("blue"), "delete", "pod", probe_name, "--ignore-not-found", "--wait=false")


def check_worker_fencing(probe_name):
    node = WORKERS[0]
    uid = worker_state(node)["metadata"]["uid"]
    membership = f"{TENANT}.{TENANTS['blue']}"

    def heartbeat():
        lease = json.loads(kube("host", "-n", PLATFORM_NAMESPACE, "get", "lease",
                                f"misokube-policy-{uid}", "-o", "json"))
        if lease["spec"]["holderIdentity"] != uid:
            raise RuntimeError("The heartbeat belongs to a different worker")
        return lease["spec"]["renewTime"]

    def get_probe():
        return json.loads(kube("host", "-n", host_ns("blue"), "get", "pod", probe_name, "-o", "json"))

    def unscheduled():
        obj = get_probe()
        selectors = obj["spec"].get("nodeSelector", {})
        if (selectors.get(membership) != "true" or POLICY_READY in selectors
                or selectors.get("kubernetes.io/hostname") != node
                or obj["spec"].get("nodeName") or obj["status"].get("podIP")):
            raise RuntimeError("The pending Pod is missing its selector or has already been placed")
        return any(c["type"] == "PodScheduled" and c["status"] == "False" and c["reason"] == "Unschedulable"
                   for c in obj["status"].get("conditions", [])) and obj["metadata"]["uid"]

    if not all(policy_eligible(worker_state(name)) for name in WORKERS):
        raise RuntimeError("Expected policy-ready workers before partition")
    heartbeat()
    verify_pod_admission(host_ns("blue"), probe_name, node)
    daemon_kube(node, "exec", "--", "/daemon", "--check-ready")
    entry, = objects("host", "endpointslices", "default", "-l", f"{LABEL_SERVICE}=kubernetes")
    endpoint, = entry["endpoints"]
    port, = (item["port"] for item in entry["ports"] if item.get("name") == "https")
    ip, = endpoint["addresses"]
    api_ip = str(ipaddress.IPv4Address(ip))

    def api_status():
        return command(("docker", "exec", node, "bash", "-c",
                        'timeout 2 bash -c "exec 3<>/dev/tcp/$1/$2" >/dev/null 2>&1 '
                        '&& echo reachable || echo unreachable', "probe", api_ip, port))

    if api_status() != "reachable":
        raise RuntimeError(f"API {api_ip}:{port} was unreachable before the outage")
    api_vip = json.loads(kube("host", "-n", "default", "get", "service", "kubernetes", "-o", "json"))
    api_vip = str(ipaddress.IPv4Address(api_vip["spec"]["clusterIP"]))
    name = f"{NS}-outage"
    host_namespace = host_ns("blue")
    obj = service(name)
    obj["metadata"]["namespace"] = host_namespace
    obj["spec"]["selector"] = find_host("blue", "services", "local")["spec"]["selector"]
    address = json.loads(kube("host", "create", "-f", "-", "-o", "json", data=obj))["spec"]["clusterIP"]
    with ExitStack() as service_cleanup:
        service_cleanup.callback(kube, "host", "-n", host_namespace, "delete", "service", name,
                                 "--ignore-not-found", "--wait=false")
        wait_for("install outage Service grants", lambda: all(has_grant(worker, address) for worker in WORKERS))
        check_app("blue", "blue", "local", address, "L2-before", True)
        direct = {backend: find_host("blue", "pods", backend)["status"]["podIP"]
                  for backend in ("local", "remote")}
        for backend, target in direct.items():
            check_app("blue", "blue", backend, target, "L2-direct-before", True, port=18080)
        healthy_client = "receiver-probe"
        apply("blue", [pod(healthy_client, WORKERS[1])])

        def healthy_probe(backend, phase, allowed=True):
            return check_app("blue", "blue", backend, direct[backend], f"L2-receiver-{phase}", allowed,
                             port=18080, client=healthy_client)

        wait_for("place the receiver probe on the healthy worker", lambda: find_host(
            "blue", "pods", healthy_client)["spec"].get("nodeName") == WORKERS[1])
        receiver_before = wait_for("healthy client to reach the worker before isolation",
                                   lambda: healthy_probe("local", "before"))
        backend_uid = find_host("blue", "pods", "local")["metadata"]["uid"]
        client_ip = find_host("blue", "pods", "client")["status"]["podIP"]
        service_vip = vip("blue", "local")
        container = None
        if BPF_SERVICES:
            agent, = objects("host", "pods", PLATFORM_NAMESPACE, "-l", "app=daemon",
                             "--field-selector", f"spec.nodeName={node},status.phase=Running")
            container = agent_container(agent)
        grants, sources = worker_policy_entries(node, container)
        if not {service_vip, address} <= grants or client_ip not in sources:
            raise RuntimeError("Missing Service grants or source lease before partition")
        comment = ("-m", "comment", "--comment", NS)
        # Match both the endpoint and the Service VIP form of host-local API traffic.
        # Keeping the rules on INPUT and OUTPUT preserves forwarded Pod connections.
        rules = [
            ("OUTPUT", "-p", "tcp", "-d", api_ip, "--dport", port, *comment,
             "-j", "REJECT", "--reject-with", "tcp-reset"),
            ("INPUT", "-p", "tcp", "-s", api_ip, "--sport", port, *comment, "-j", "DROP"),
            ("INPUT", "-p", "tcp", "-s", api_vip, "--sport", 443, *comment, "-j", "DROP"),
        ]
        iptables = ("docker", "exec", node, "iptables", "-w", "5")
        for rule in rules:
            command((*iptables, "-I", *rule))
            service_cleanup.callback(command, (*iptables, "-D", *rule))
        if api_status() != "unreachable":
            raise RuntimeError(f"API {api_ip}:{port} was still reachable during the outage")
        lost = time.monotonic()
        kube("host", "-n", host_namespace, "delete", "service", name, "--wait=false")
        # A kernel timeout alone cannot remove the unchanged VIP from the map.
        wait_for("actively withdraw the isolated worker's policy",
                 lambda: worker_policy_entries(node, container) == (set(), set()), timeout=28)
        withdrawal = time.monotonic() - lost
        if withdrawal >= 30:
            raise RuntimeError(f"Active withdrawal took {withdrawal:.1f}s")
        stopped = heartbeat()
        try:
            daemon_exec(node, "/daemon", "--check-ready", container=container)
        except RuntimeError as error:
            if "worker policy is unavailable or stale" not in str(error):
                raise
        else:
            raise RuntimeError("CNI still reported ready after active withdrawal")
        save_guard(node, "L2-fenced", container)
        wait_for("withdraw grant on connected worker", lambda: not has_grant(WORKERS[1], address), timeout=30)
        denied = check_app("blue", "blue", "local", service_vip, "L2-fenced", False)
        for backend, target in direct.items():
            denied.extend(check_app("blue", "blue", backend, target, "L2-direct-fenced", False, port=18080))
        # A client on a different worker still has live policy. Destination
        # logs rule out a successful request followed by a blocked reply.
        receiver_fenced = healthy_probe("remote", "control-before")
        source_ip = str(ipaddress.IPv4Address(find_host("blue", "pods", healthy_client)["status"]["podIP"]))
        target_ip = str(ipaddress.IPv4Address(direct["local"]))
        table = NS.replace("-", "_")

        def nft(*args):
            return daemon_kube(WORKERS[1], "exec", "--", "nft", *args)

        nft("add", "table", "ip", table)
        service_cleanup.callback(nft, "delete", "table", "ip", table)
        nft("add", "chain", "ip", table, "egress", "{ type filter hook postrouting priority 0; policy accept; }")
        for protocol in ("tcp", "udp"):
            nft("add", "rule", "ip", table, "egress", "ip", "saddr", source_ip,
                "ip", "daddr", target_ip, protocol, "dport", "18080", "counter")
        receiver_fenced.extend(healthy_probe("local", "fenced", False))
        forwarded = json.loads(nft("-j", "list", "chain", "ip", table, "egress"))
        counts = [expr["counter"]["packets"] for entry in forwarded["nftables"]
                  for expr in entry.get("rule", {}).get("expr", []) if "counter" in expr]
        if len(counts) != 2 or not all(counts):
            raise RuntimeError(f"TCP and UDP did not both reach postrouting on the healthy worker: {counts}")
        (ROOT / "L2-healthy-egress.json").write_text(json.dumps(forwarded, indent=2) + "\n")
        receiver_fenced.extend(healthy_probe("remote", "control-after"))
        still_running = find_host("blue", "pods", "local")
        if (still_running["metadata"]["uid"] != backend_uid or
                still_running["status"]["podIP"] != direct["local"] or
                still_running["status"]["phase"] != "Running"):
            raise RuntimeError("The isolated receiver changed during fencing")
        wait_for("remove stale worker eligibility", lambda: policy_blocked(worker_state(node)), timeout=45)
        if (heartbeat() != stopped or not policy_eligible(worker_state(WORKERS[1]))
                or worker_state(node)["metadata"]["labels"].get(membership) != "true"):
            raise RuntimeError("Expected a stopped heartbeat and an eligible healthy worker")
        probe = pod(probe_name, node)
        probe["metadata"]["namespace"] = host_namespace
        probe["spec"]["serviceAccountName"] = "default"
        # Exclude Kubernetes' independent NoSchedule taints as the reason for blocking.
        probe["spec"]["tolerations"] = [
            {"key": f"node.kubernetes.io/{reason}", "operator": "Exists", "effect": "NoSchedule"}
            for reason in ("not-ready", "unreachable")
        ]
        wait_for("admit scheduling probe", lambda: apply("host", [probe]))
        probe_uid = wait_for("scheduler to reject placement on the fenced node", unscheduled, timeout=30)
        if api_status() != "unreachable" or not policy_blocked(worker_state(node)):
            raise RuntimeError("Worker was no longer isolated during the scheduling probe")
    began = time.monotonic()
    wait_for("connect to host API", lambda: api_status() == "reachable")

    def restored():
        if heartbeat() == stopped or not policy_eligible(worker_state(node)):
            return False
        if BPF_SERVICES:
            grants, sources = worker_policy_entries(node)
            return service_vip in grants and address not in grants and client_ip in sources
        return has_grant(node, service_vip) and not has_grant(node, address) and client_ip in daemon_kube(
            node, "exec", "--", "nft", "list", "set", "ip", "misokube_service", "fresh_sources")

    wait_for("restore current grants and scheduling eligibility", restored, timeout=120)
    elapsed = time.monotonic() - began
    daemon_kube(node, "exec", "--", "/daemon", "--check-ready")
    kube("host", "-n", host_namespace, "wait", f"pod/{probe_name}", "--for=condition=Ready",
         "--timeout=120s", timeout=125)
    scheduled = get_probe()
    if (scheduled["metadata"]["uid"] != probe_uid or scheduled["spec"]["nodeName"] != node
            or not scheduled["status"].get("podIP")):
        raise RuntimeError("Expected the same pending Pod to start on the recovered worker")
    recovered_direct = []
    for backend, target in direct.items():
        recovered_direct.extend(check_app("blue", "blue", backend, target,
                                          "L2-direct-recovered", True, port=18080))
    receiver_recovered = healthy_probe("local", "recovered")
    save_guard(node, "L2-reconnected")
    return [f"{node} withdrew both grants within {withdrawal:.1f}s of observing the API outage.",
            "The host admitted an ordinary Pod, denied the reserved API labels, and blocked explicit and "
            "wildcard policy tolerations at creation and a later toleration update.",
            "The local CNI readiness probe failed on stale policy and succeeded before and after the outage.",
            "The unchanged Service and both direct Pod paths were denied during fencing.", *denied,
            "The healthy client's TCP and UDP probes passed postrouting but never reached the fenced receiver. "
            "Healthy controls and receiver probes before and after the outage passed.",
            *receiver_before, *receiver_fenced, *receiver_recovered,
            f"Current grants and worker eligibility recovered within {elapsed:.1f}s of restoring connectivity.",
            f"Pod {probe_uid} was unschedulable during fencing and Ready on {node} after recovery.",
            *check_app("blue", "blue", "local", address, "L2-reconnected", False),
            *check_app("blue", "blue", "local", service_vip, "L2-recovered", True), *recovered_direct]


def restart_worker():
    node = WORKERS[1]
    original = command(("docker", "inspect", "-f", "{{.State.StartedAt}}", node))
    began = time.monotonic()
    original_uids = {color: find_host(color, "pods", "remote")["metadata"]["uid"] for color in COLORS}
    # Force heartbeat expiry before kubelet readmission. A quick restart
    # can mask a volatile selector that invalidates already-bound Pods.
    command(("docker", "stop", node), timeout=90)
    try:
        wait_for("apply the policy NoSchedule taint to the stopped worker",
                 lambda: policy_blocked(worker_state(node)), timeout=80)
    finally:
        command(("docker", "start", node), timeout=90)
    if command(("docker", "inspect", "-f", "{{.State.StartedAt}}", node)) == original:
        raise RuntimeError(f"Docker did not restart {node}")
    kube("host", "wait", "node/" + node, "--for=condition=Ready", "--timeout=180s", timeout=185)
    wait_for("restore worker eligibility", lambda: policy_eligible(worker_state(node)), timeout=180)
    wait_for("restore remote worker's default Service guard", lambda: list_guard(node), timeout=180)

    def check_remote():
        return [details for color in COLORS for details in
                check_app(color, color, "remote", vip(color, "remote"), "L3", True)]

    details = wait_for("restore TCP and UDP after worker restart", check_remote, timeout=180)
    elapsed = time.monotonic() - began
    for color in COLORS:
        wait_for(f"restore {color} vCluster API", lambda: kube(
            color, "--request-timeout=5s", "get", "namespace", NS, "-o", "name"), timeout=120)
        if find_host(color, "pods", "remote")["metadata"]["uid"] != original_uids[color]:
            raise RuntimeError(f"{color} remote Pod was replaced instead of resuming after restart")
    return [f"{node} restored remote Service traffic within {elapsed:.1f}s",
            "The policy taint was present before startup and both bound remote Pod UIDs survived.", *details]


def namespace_teardown():
    namespace = f"{NS}-teardown"
    backend = pod("draining", WORKERS[1], echo=True)
    backend["metadata"]["namespace"] = namespace
    backend["spec"]["serviceAccountName"] = "default"
    backend["spec"]["terminationGracePeriodSeconds"] = 75
    backend["spec"]["containers"][0]["lifecycle"] = {"preStop": {"exec": {
        "command": ["python", "-c", "import time; time.sleep(60)"],
    }}}
    kube("host", "create", "-f", "-", data={
        "apiVersion": "v1", "kind": "Namespace",
        "metadata": {"name": namespace, "labels": {
            "misokube.com/managed": "true",
            TENANT: TENANTS["blue"], "pod-security.kubernetes.io/enforce": "baseline",
        }, "annotations": {"misokube.com/vcluster": TENANTS["blue"]}},
    })
    try:
        apply("host", [backend])
        kube("host", "-n", namespace, "wait", "pod/draining", "--for=condition=Ready", "--timeout=80s", timeout=85)
        address = kube("host", "-n", namespace, "get", "pod", "draining", "-o", "jsonpath={.status.podIP}")
        route, = json.loads(command(("docker", "exec", WORKERS[1], "ip", "-j", "route",
                                     "show", "exact", f"{address}/32")))
        veth = route["dev"]

        def direct(tag):
            return exec_probe("blue", fixture.CLIENT, "TCP", address, "18080", tag, "2")

        token = f"{RUN}-teardown"
        wait_for("establish same-tenant direct Pod access",
                 lambda: direct(token) == f"{address}:18080 {token}", timeout=30)
        kube("host", "delete", "namespace", namespace, "--wait=false")
        wait_for("quarantine the backend host veth", lambda: "UP" not in json.loads(command(
            ("docker", "exec", WORKERS[1], "ip", "-j", "link", "show", "dev", veth)))[0]["flags"], timeout=24)
        denied = f"{token}-revoked"
        wait_for("revoke direct access during Namespace teardown", lambda: direct(denied) == "no reply", timeout=24)
        phase = kube("host", "-n", namespace, "get", "pod", "draining", "-o", "jsonpath={.status.phase}")
        if phase != "Running":
            raise RuntimeError(f"the teardown probe Pod stopped before runtime revocation was observed ({phase})")
        kube("host", "-n", namespace, "exec", "draining", "--", "python", "-c", "print('Pod still running')")
        return ["Direct cross-worker access worked before deletion.",
                "The host veth was down and direct TCP was denied while the backend container was still running."]
    finally:
        kube("host", "delete", "namespace", namespace, "--ignore-not-found", "--wait=false")


def run_tests(cases):
    state = snapshot()
    check_ready_layout(state)
    wait_for("install fixture Service grants", lambda: all(
        has_grant(WORKERS[0], vip(color, backend)) for color in COLORS for backend in ("local", "remote")))
    results = {}
    result_path = ROOT / "results.json"

    def run(case, check):
        if case not in cases:
            return
        try:
            details = check()
            status, details = details if isinstance(details, tuple) else ("PASS", details)
        except (RuntimeError, LookupError, subprocess.TimeoutExpired) as error:
            status, details = "FAIL", [str(error)]
        results[case] = {"status": status, "details": details}
        result_path.write_text(json.dumps(results, indent=2) + "\n")
        print(case, status, *details, sep=" | ", flush=True)

    def own(backend):
        return [line for color in COLORS for line in
                check_app(color, color, backend, vip(color, backend), "own", True)]

    def cross():
        return measure_service_counters("S3", lambda: check_isolation("S3", vip, 8080),
                                        "authorize_service_request", "drop_tenant_mismatch")

    def unknown():
        cidr = json.loads(kube("host", "get", "servicecidr", "kubernetes", "-o", "json"))["spec"]["cidrs"][0]

        def allocations():
            data = json.loads(kube("host", "get", "ipaddresses", "-o", "json"))
            return {item["metadata"]["name"] for item in data["items"]}

        used = allocations()
        network = ipaddress.IPv4Network(cidr)
        unused = (str(network[-n]) for n in range(2, network.num_addresses))
        address = next((ip for ip in unused if ip not in used), None)
        if address is None:
            return "BLOCKED", [f"No test address is available in {cidr}"]
        def probes():
            return [*check_app("blue", "blue", "local", vip("blue", "local"), "S4-control", True),
                    *check_app("blue", "blue", "local", address, "S4", False)]

        details = measure_service_counters("S4", probes, "authorize_service_request", "drop_unknown_vip")
        if address in allocations():
            return "BLOCKED", [f"{address} was allocated during the probe"]
        return [f"{address} was unallocated before and after the probe", *details]

    def collision():
        details = []
        for backend in ("local", "remote"):
            a = state["blue"][backend]["service"]
            b = state["red"][backend]["service"]
            if a["uid"] == b["uid"] or a["spec"]["clusterIP"] == b["spec"]["clusterIP"]:
                raise RuntimeError(f"the two {backend} Services collided on the host")
            details.append(f"{backend}: {a['name']}={a['spec']['clusterIP']} and {b['name']}={b['spec']['clusterIP']}")
        return details

    run("S1", lambda: own("local"))
    run("S2", lambda: own("remote"))
    run("S3", cross)
    run("S4", unknown)
    run("S5", dns_same)
    run("S6", lambda: dns_cross(results["S5"]["status"]))
    run("S7", wrong_backend)
    run("S8", service_delete)
    run("S9", restart_agents)
    run("S10", selectorless_service)
    run("S11", collision)
    run("S12", forged_service_label)
    run("D1", direct_isolation)
    run("D2", shared_dns_opt_in)
    run("D3", host_access_isolation)
    run("D4", virtual_api_isolation)
    run("D5", direct_and_service_conntrack)
    run("L1", backend_ip_reuse)
    run("L2", api_watch_outage)
    run("L3", restart_worker)
    run("L4", namespace_teardown)
    if results.keys() != cases:
        raise RuntimeError(f"missing results for requested cases: {', '.join(sorted(cases - results.keys()))}")
    return all(result["status"] == "PASS" for result in results.values())


def direct_isolation():
    state = snapshot()
    return check_isolation("D1", lambda color, backend: state[color]["pods"][backend]["spec"]["podIP"], 18080)


def bpf_reply_ports(status, logs, token, protocol, client, source_port, service_ip, pod_ip):
    original = f"{client}:{source_port}"
    frontend = f"{service_ip}:8080"
    backend = f"{pod_ip}:18080"
    flows = [flow for flow in status["flows"]
             if flow["protocol"] == protocol and flow["client"] == original
             and flow["frontend"] in (frontend, backend)]
    if (len(flows) != 1 or flows[0]["frontend"] != frontend or flows[0]["backend"] != backend
            or service_ip not in status["generations"] or flows[0]["generation"] != status["generations"][service_ip]):
        raise RuntimeError(f"{token} expected one current eBPF Service translation, got {flows!r}")
    translated = flows[0]["translated"]
    address, _, port = translated.partition(":")
    if address != client or not port.isdecimal() or not 0 < int(port) <= 65535 or port == source_port:
        raise RuntimeError(f"{token} invalid translated source {translated!r} for {original}")
    # Direct Pod traffic has no Service NAT record. Check both source tuples
    # independently at the receiving socket, including across the overlay.
    for path, peer in (("direct", original), ("service", translated)):
        payload = f"{token}-{path}"
        observed = [line for line in logs if line.startswith(f"{payload} from ")]
        if payload not in logs or observed != [f"{payload} from {peer}"]:
            raise RuntimeError(f"{token} expected {path} backend delivery from {peer}, got {observed}")
    return {source_port, port}


def check_shared_client_port(state, color, backend, protocol, first):
    client = state[color]["pods"]["client"]["spec"]["podIP"]
    pod_ip = state[color]["pods"][backend]["spec"]["podIP"]
    service_ip = state[color][backend]["service"]["spec"]["clusterIP"]
    token = f"{RUN}-D5-{color}-{backend}-{protocol}-{first}-{time.time_ns()}"
    source_port = exec_probe(color, PAIRED_CLIENT, client, protocol, pod_ip, service_ip, first, token)
    if not source_port.isdecimal() or not 0 < int(source_port) <= 65535:
        raise RuntimeError(f"invalid client port {source_port!r}")
    if BPF_SERVICES:
        ports = bpf_reply_ports(bpf_status(WORKERS[0]), backend_logs(color, backend), token,
                                protocol, client, source_port, service_ip, pod_ip)
        return (f"{color}/{backend} {protocol}, {first} first, eBPF {client}:{source_port} → "
                f"{service_ip}:8080 → {pod_ip}:18080, backend verified reply ports {sorted(ports)}")
    reply_ports = set()
    for path, address, port, mark in (("direct", pod_ip, 18080, "0/0x40000000"),
                                      ("service", service_ip, 8080, "0x40000000/0x40000000")):
        if not received(color, backend, f"{token}-{path}"):
            raise RuntimeError(f"{token} missing {path} backend delivery")
        entries = command(("docker", "exec", WORKERS[0], "conntrack", "-L", "-f", "ipv4",
                           "-p", protocol, "--orig-src", client, "--orig-dst", address,
                           "--orig-port-src", source_port, "--orig-port-dst", str(port),
                           "--reply-src", pod_ip, "--reply-port-src", "18080",
                           "--reply-dst", client, "--mark", mark))
        ports = re.findall(r"\bdport=(\d+)", entries)
        if len(ports) != 2 or ports[0] != str(port):
            raise RuntimeError(f"{token} expected one {path} conntrack entry, got {entries!r}")
        reply_ports.add(ports[1])
    if len(reply_ports) != 2:
        raise RuntimeError(f"{token} both paths used the same reply tuple")
    return (f"{color}/{backend} {protocol}, {first} first, client port {source_port}, "
            f"distinct reply ports {sorted(reply_ports)}")


def direct_and_service_conntrack():
    state = snapshot()
    details = [
        check_shared_client_port(state, color, backend, protocol, first)
        for color in COLORS
        for backend in ("local", "remote")
        for protocol in ("tcp", "udp")
        for first in ("direct", "service")
    ]
    if BPF_SERVICES:
        details.append("Direct TCP and UDP peers kept the original client tuple. "
                       "Service peers matched the translated ports in the current eBPF flows.")
    else:
        details.append("The client worker tracked direct and Service flows separately for TCP and UDP and preserved client Pod IPs.")
    return details


def collect_packets(remote_capture):
    state = snapshot()
    blue = state["blue"]
    blue_client = blue["pods"]["client"]["spec"]["podIP"]
    red_client = state["red"]["pods"]["client"]["spec"]["podIP"]
    blue_local = blue["pods"]["local"]["spec"]["podIP"]
    blue_remote = blue["pods"]["remote"]["spec"]["podIP"]
    peer_addresses = [blue[name]["service"]["spec"]["clusterIP"] for name in ("local", "remote", "kube-dns")]
    peer_addresses += [state["red"]["kube-dns"]["service"]["spec"]["clusterIP"], blue_local, blue_remote]
    capture = f"(host {blue_client} or host {red_client}) and (" + " or ".join(
        f"host {address}" for address in peer_addresses) + ")"
    for node in WORKERS:
        command(("docker", "exec", "--privileged", "-d", node, "timeout", "-s", "INT", "30",
                 "tcpdump", "-Z", "root", "-i", "any", "-U", "-s", "256", "-w", remote_capture, capture))
        (ROOT / f"{node}-guard-before-probes.txt").write_text(list_guard(node) + "\n")
    for node in WORKERS:
        wait_for(f"{node} capture file", lambda: command(
            ("docker", "exec", node, "stat", "-c", "%s", remote_capture)), timeout=15)
    time.sleep(1)
    evidence = []
    for source, owner, backend in (("blue", "blue", "local"), ("blue", "blue", "remote"), ("red", "blue", "local")):
        address = vip(owner, backend)
        try:
            evidence.append(f"{source} → {owner}/{backend} {app(source, address, 'TCP', f'{RUN}-capture-{source}-{backend}')}")
        except (RuntimeError, subprocess.TimeoutExpired) as error:
            evidence.append(str(error))
    for owner in COLORS:
        try:
            evidence.append(f"blue → {owner} DNS {dns('blue', owner, 'udp')}")
        except (RuntimeError, subprocess.TimeoutExpired) as error:
            evidence.append(f"blue → {owner} DNS {str(error).splitlines()[-1]}")
    for node in WORKERS:
        (ROOT / f"{node}-guard-after-probes.txt").write_text(list_guard(node) + "\n")
        pcap = ROOT / f"{node}.pcap"
        with pcap.open("wb") as target:
            subprocess.run(("docker", "exec", node, "cat", remote_capture),
                           stdout=target, check=True, timeout=15)
        decoded = command(("docker", "exec", node, "tcpdump", "-nn", "-r", remote_capture))
        if not decoded:
            raise RuntimeError(f"No fixture packets captured on {node}")
        (ROOT / f"{node}-packets.txt").write_text(decoded + "\n")
    (ROOT / "packet-probes.txt").write_text("\n".join(evidence) + "\n")


def collect_evidence(capture_packets):
    snapshot()
    for node in WORKERS:
        (ROOT / f"{node}-guard.txt").write_text(list_guard(node) + "\n")
        (ROOT / f"{node}-nodeagent.log").write_text(daemon_kube(node, "logs", "--tail=500") + "\n")
    if capture_packets:
        for node in WORKERS:
            dump = command(("bash", Path(__file__).resolve().parents[1] / "dump_tc_podids.sh",
                            "/sys/fs/bpf/misokube/tc/tc_podIDs", node))
            (ROOT / f"{node}-pod-identities.txt").write_text(dump + "\n")
        remote_capture = f"/tmp/{NS}.pcap"
        try:
            collect_packets(remote_capture)
        finally:
            for node in WORKERS:
                command(("docker", "exec", node, "rm", "-f", remote_capture))


def registered_workers(tenants=COLORS, worker_count=2):
    global BPF_SERVICES
    daemonset = json.loads(kube("host", "-n", PLATFORM_NAMESPACE, "get", "daemonset", "daemon", "-o", "json"))
    BPF_SERVICES = proxy_free(daemonset)
    for color in tenants:
        namespace = json.loads(kube("host", "get", "namespace", host_ns(color), "-o", "json"))
        annotations = namespace["metadata"].get("annotations", {})
        tenant = namespace["metadata"].get("labels", {}).get(TENANT)
        if (namespace["metadata"].get("labels", {}).get("misokube.com/managed") != "true" or
                not tenant or tenant != RELEASES[color] or annotations.get("misokube.com/vcluster") != tenant):
            raise RuntimeError(f"{host_ns(color)} is missing the expected tenant and vCluster registration")
        TENANTS[color] = tenant
    if len(set(TENANTS.values())) != len(tenants):
        raise RuntimeError("The vClusters must have different tenants")
    def api_identity(cluster):
        body = kube(cluster, "--request-timeout=5s", "get", "namespace", "kube-system", "-o", "json", timeout=8)
        return json.loads(body)["metadata"]["uid"]

    kubesystems = set()
    for cluster in (*tenants, "host"):
        # A previous lifecycle case may have restarted this tenant's worker.
        kube_system = wait_for(f"{cluster} API readiness", lambda: api_identity(cluster), timeout=120)
        kubesystems.add(kube_system)
    if len(kubesystems) != len(tenants) + 1:
        raise RuntimeError("The kubeconfigs must select separate virtual clusters and one host")
    selector = ",".join(f"{TENANT}.{tenant}=true" for tenant in TENANTS.values())
    nodes = json.loads(kube("host", "get", "nodes", "-l", selector, "-o", "json"))["items"]
    workers = sorted(node["metadata"]["name"] for node in nodes
                     if "node-role.kubernetes.io/control-plane" not in node["metadata"]["labels"]
                     and node["metadata"]["labels"].get("misokube.com/policy-ready") == "true"
                     and any(c["type"] == "Ready" and c["status"] == "True"
                             for c in node["status"]["conditions"]))
    if len(workers) < worker_count:
        raise RuntimeError(f"{worker_count} Ready workers with current policy must be registered for all test tenants")
    selected = workers[:worker_count]
    for node in selected:
        cluster = command(("docker", "inspect", "-f", '{{ index .Config.Labels "io.x-k8s.kind.cluster" }}', node))
        if cluster != CONTEXT.removeprefix("kind-"):
            raise RuntimeError(f"Docker node {node} does not belong to {CONTEXT}")
    return selected


def main():
    parser = argparse.ArgumentParser(description="Run Service checks on a disposable kind cluster")
    parser.add_argument("--context", required=True, help="explicit host context")
    parser.add_argument("--host-kubeconfig", type=Path, help="defaults to the normal kubectl kubeconfig")
    parser.add_argument("--platform-namespace", default="default", help="namespace of the NodeAgent DaemonSet")
    for color in COLORS:
        parser.add_argument(f"--{color}-kubeconfig", type=Path, required=True)
        parser.add_argument(f"--{color}-vcluster", required=True, help="vCluster release name")
        parser.add_argument(f"--{color}-namespace", help="host namespace, defaults to misokube-<release>")
    parser.add_argument("--artifacts", type=Path, help="new directory for test evidence")
    parser.add_argument("--lifecycle", action="store_true", help="include API isolation and Docker worker restart")
    parser.add_argument("--capture", action="store_true", help="capture fixture packets on both kind workers with tcpdump")
    parser.add_argument("--cases", nargs="+", choices=(*BASE_CASES, *LIFECYCLE_CASES))
    args = parser.parse_args()
    if not args.context.startswith("kind-"):
        parser.error("--context must name a disposable kind cluster")
    cases = set(args.cases or BASE_CASES)
    if args.lifecycle and not args.cases:
        cases.update(LIFECYCLE_CASES)
    if cases.intersection(LIFECYCLE_CASES) and not args.lifecycle:
        parser.error("lifecycle cases require --lifecycle")
    if "S6" in cases:
        cases.add("S5")

    global CONTEXT, CONFIGS, RELEASES, HOST_NAMESPACES, TENANTS, WORKERS, NS, RUN, ROOT, CREATED_NAMESPACES
    global PLATFORM_NAMESPACE
    CONTEXT = args.context
    PLATFORM_NAMESPACE = args.platform_namespace
    CONFIGS = {color: getattr(args, f"{color}_kubeconfig") for color in COLORS}
    CONFIGS["host"] = args.host_kubeconfig
    RELEASES = {color: getattr(args, f"{color}_vcluster") for color in COLORS}
    HOST_NAMESPACES = {color: getattr(args, f"{color}_namespace") or f"misokube-{RELEASES[color]}" for color in COLORS}
    TENANTS = {}
    CREATED_NAMESPACES = []
    NS = "svc-acceptance-" + uuid.uuid4().hex[:8]
    RUN = NS
    if args.artifacts:
        args.artifacts.mkdir(parents=True, mode=0o700)
        ROOT = args.artifacts
    else:
        ROOT = Path(tempfile.mkdtemp(prefix="misokube-service-"))
    print(f"Evidence directory {ROOT.resolve()}", flush=True)

    ok = False
    try:
        WORKERS = registered_workers()
        print(f"Testing {NS} on {', '.join(WORKERS)}", flush=True)
        create_fixtures()
        ok = run_tests(cases)
        if ok:
            collect_evidence(args.capture)
    finally:
        for color in CREATED_NAMESPACES:
            try:
                wait_for(f"delete {color}/{NS}", lambda: kube(
                    color, "--request-timeout=8s", "delete", "namespace", NS,
                    "--ignore-not-found", "--wait=false") is not None, timeout=45)
            except (RuntimeError, subprocess.TimeoutExpired) as error:
                print(f"Failed to delete {color}/{NS}: {error}", file=sys.stderr)
                ok = False
    return 0 if ok else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (RuntimeError, OSError, LookupError, ValueError, subprocess.TimeoutExpired) as error:
        print(error, file=sys.stderr)
        sys.exit(1)
