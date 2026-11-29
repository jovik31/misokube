#!/usr/bin/env python3
"""Exercise the Service policy in a disposable MisoKube kind cluster."""

import argparse
import json
import subprocess
import time
import uuid

ECHO = '''
import socket
import threading

def udp_echo():
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as server:
        server.bind(("0.0.0.0", 18080))
        while True:
            message, peer = server.recvfrom(256)
            print(message.decode(), flush=True)
            server.sendto(message, peer)

threading.Thread(target=udp_echo, daemon=True).start()
with socket.create_server(("0.0.0.0", 18080)) as server:
    while True:
        connection, peer = server.accept()
        with connection:
            message = connection.recv(256)
            print(message.decode(), flush=True)
            connection.sendall(message)
'''

HELD_ECHO = '''
from pathlib import Path
import socket

release = Path("/tmp/misokube-udp-release")
held = None
with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as server:
    server.bind(("0.0.0.0", 18080))
    server.settimeout(0.1)
    while True:
        try:
            message, peer = server.recvfrom(256)
        except TimeoutError:
            pass
        else:
            if message.startswith(b"hold:"):
                held = message, peer
                print(f"held {message.decode()}", flush=True)
            else:
                print(message.decode(), flush=True)
                server.sendto(message, peer)

        if held and release.exists() and release.read_bytes() == held[0]:
            server.sendto(*held)
            print(f"released {held[0].decode()}", flush=True)
            release.unlink()
            held = None
'''

RELEASE = '''
from pathlib import Path
import sys

pending = Path("/tmp/misokube-udp-release-pending")
pending.write_bytes(sys.argv[1].encode())
pending.replace("/tmp/misokube-udp-release")
'''

CLIENT = '''
import socket
import sys

protocol, ip, port, token, *options = sys.argv[1:]
timeout = float(options[0]) if options else 2
address = (ip, int(port))
try:
    if protocol == "TCP":
        with socket.create_connection(address, timeout=timeout) as sock:
            sock.sendall(token.encode())
            reply, peer = sock.recv(256), sock.getpeername()
    else:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
            sock.settimeout(timeout)
            sock.sendto(token.encode(), address)
            reply, peer = sock.recvfrom(256)
    print(f"{peer[0]}:{peer[1]} {reply.decode()}")
except TimeoutError:
    print("no reply")
'''

TENANT_LABEL = "misokube.com/tenant"
BACKENDS = ("local", "remote")
PROTOCOLS = ("TCP", "UDP")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--context", required=True)
    parser.add_argument("--namespace-prefix", default="misokube-service-e2e")
    parser.add_argument("--reply-revocation", action="store_true",
                        help="hold UDP replies across withdrawal of a test namespace grant")
    args = parser.parse_args()
    prefix = args.namespace_prefix + ("-revocation" if args.reply_revocation else "")
    apps = f"{prefix}-apps"
    same = f"{prefix}-tenant-a"
    other = f"{prefix}-tenant-b"
    run_id = uuid.uuid4().hex[:10]
    contexts = ["kubectl", "--context", args.context]

    def kube(*commands, **kwargs):
        result = subprocess.run(
            [*contexts, *commands],
            text=True, capture_output=True, **kwargs,
        )
        if result.returncode:
            raise RuntimeError(result.stderr or result.stdout)
        return result.stdout

    def get(*commands):
        return json.loads(kube("get", *commands, "-o", "json"))

    def client_command(namespace, protocol, address, port, token, timeout=2):
        return ("-n", namespace, "exec", "client", "--", "python", "-c", CLIENT,
                protocol, address, str(port), token, str(timeout))

    def resolve_address(namespace, name, expected):
        for attempt in range(5):
            try:
                address = kube("-n", namespace, "exec", "client", "--", "python", "-c",
                               "import socket, sys; print(socket.gethostbyname(sys.argv[1]))",
                               name, timeout=10).strip()
            except RuntimeError:
                if attempt == 4:
                    raise
                time.sleep(1)
                continue
            if address != expected:
                raise RuntimeError(f"cluster DNS returned {address!r} for {name}, want {expected!r}")
            print(f"{namespace} resolved {name} via cluster DNS to {address}", flush=True)
            return address

    def check_reply_revocation(backend, vip, pod_ip):
        def backend_logs():
            return kube("-n", apps, "logs", backend, timeout=4).splitlines()

        def wait_for_log(message, deadline):
            while time.monotonic() < deadline:
                if message in backend_logs():
                    return
                time.sleep(0.2)
            raise RuntimeError(f"{backend} did not log {message!r}")

        def probe(address, port, allowed, deadline):
            while time.monotonic() < deadline:
                token = f"{run_id}-{uuid.uuid4().hex[:10]}"
                reply = kube(*client_command(same, "UDP", address, port, token, 0.75), timeout=4).strip()
                expected = f"{address}:{port} {token}" if allowed else "no reply"
                if reply == expected and (token in backend_logs()) == allowed:
                    return
                time.sleep(0.2)
            state = "reachable" if allowed else "denied"
            raise RuntimeError(f"{backend} UDP {address}:{port} did not become {state}")

        probe(vip, 8080, True, time.monotonic() + 10)
        for revoke in (False, True):
            phase = "withdrawn" if revoke else "active"
            token = f"hold:{run_id}-{backend}-{phase}"
            # Release well before the 20-second receive timeout and the kind UDP conntrack timeout.
            release_deadline = time.monotonic() + 15
            with subprocess.Popen(
                [*contexts, *client_command(same, "UDP", vip, 8080, token, 20)],
                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            ) as client:
                try:
                    wait_for_log(f"held {token}", time.monotonic() + 5)
                    if revoke:
                        kube("label", "namespace", same, f"{TENANT_LABEL}-", timeout=4)
                        probe(vip, 8080, False, release_deadline)
                        print(f"{backend} fresh UDP Service request denied after grant withdrawal", flush=True)
                    if time.monotonic() >= release_deadline or client.poll() is not None:
                        raise RuntimeError(f"{backend} held UDP reply missed its release window")
                    kube("-n", apps, "exec", backend, "--", "python", "-c", RELEASE, token, timeout=4)
                    wait_for_log(f"released {token}", release_deadline)
                    if revoke and time.monotonic() >= release_deadline:
                        raise RuntimeError(f"{backend} could not confirm the UDP release in time")
                    reply, error = client.communicate(timeout=22)
                    expected = "no reply" if revoke else f"{vip}:8080 {token}"
                    if client.returncode or reply.strip() != expected:
                        raise RuntimeError(f"{backend} held UDP reply with grant {phase}: {(error or reply).strip()!r}, "
                                           f"want {expected!r}")
                    print(f"{backend} held UDP reply with grant {phase}: {reply.strip()}", flush=True)
                    if revoke:
                        probe(pod_ip, 18080, True, time.monotonic() + 5)
                finally:
                    if client.poll() is None:
                        client.kill()
                    if revoke:
                        kube("label", "namespace", same, f"{TENANT_LABEL}=tenant-a", "--overwrite", timeout=4)
        probe(vip, 8080, True, time.monotonic() + 10)

    nodes = get("nodes", "-l", f"{TENANT_LABEL}.tenant-a=true,{TENANT_LABEL}.tenant-b=true")
    workers = sorted(item["metadata"]["name"] for item in nodes["items"])
    if len(workers) < 2:
        raise RuntimeError("tenant-a and tenant-b must be assigned to at least two nodes")

    fixtures = []
    namespaces = [(apps, "tenant-a"), (same, "tenant-a")]
    service_groups = [(apps, "tenant-a", same, other)]
    program = HELD_ECHO if args.reply_revocation else ECHO
    pods = [("client", same, "tenant-a", workers[0], "import time; time.sleep(3600)")]
    if not args.reply_revocation:
        namespaces.append((other, "tenant-b"))
        service_groups.append((other, "tenant-b", other, same))
        pods.append(("client", other, "tenant-b", workers[0], "import time; time.sleep(3600)"))
    for namespace, tenant, _, _ in service_groups:
        for backend, node in zip(BACKENDS, workers):
            pods.append((backend, namespace, tenant, node, program))
    for name, tenant in namespaces:
        fixtures.append({"apiVersion": "v1", "kind": "Namespace",
                         "metadata": {"name": name, "labels": {TENANT_LABEL: tenant}}})
    for name, namespace, tenant, node, program in pods:
        fixtures.append({
            "apiVersion": "v1", "kind": "Pod",
            "metadata": {"namespace": namespace, "name": name,
                         "labels": {"app": name, TENANT_LABEL: tenant}},
            "spec": {"nodeSelector": {"kubernetes.io/hostname": node}, "containers": [{
                "name": "probe", "image": "python:3.12-alpine", "command": ["python", "-u", "-c", program],
            }]},
        })
    dns_namespaces = () if args.reply_revocation else ((same, "tenant-a"), (other, "tenant-b"))
    for namespace, tenant in dns_namespaces:
        for index, node in enumerate(workers[:2]):
            fixtures.append({
                "apiVersion": "v1", "kind": "Pod",
                "metadata": {"namespace": namespace, "name": f"dns-client-{index}",
                             "labels": {TENANT_LABEL: tenant}},
                "spec": {"nodeSelector": {"kubernetes.io/hostname": node}, "containers": [{
                    "name": "dnsutils", "image": "registry.k8s.io/e2e-test-images/agnhost:2.39",
                }]},
            })
    protocols = ("UDP",) if args.reply_revocation else PROTOCOLS
    for namespace, _, _, _ in service_groups:
        for backend in BACKENDS:
            spec = {"selector": {"app": backend}, "ports": [
                {"name": proto.lower(), "protocol": proto, "port": 8080, "targetPort": 18080}
                for proto in protocols
            ]}
            fixtures.append({
                "apiVersion": "v1", "kind": "Service", "metadata": {"namespace": namespace, "name": backend},
                "spec": spec,
            })
            if namespace == other:
                fixtures.append({
                    "apiVersion": "v1", "kind": "Service",
                    "metadata": {"namespace": namespace, "name": f"{backend}-headless"},
                    "spec": {**spec, "clusterIP": "None"},
                })
    print(kube("apply", "-f", "-", input=json.dumps({"kind": "List", "apiVersion": "v1", "items": fixtures})), flush=True)
    for namespace, _ in namespaces:
        print(kube("-n", namespace, "wait", "--for=condition=Ready", "pod", "--all", "--timeout=90s"), flush=True)

    def check_backend(backend_namespace, owner, outsider, backend):
        pod_ip = get("pod", backend, "-n", backend_namespace)["status"]["podIP"]
        vip = get("service", backend, "-n", backend_namespace)["spec"]["clusterIP"]
        for _ in range(15):
            slices = get("endpointslice", "-n", backend_namespace,
                         "-l", f"kubernetes.io/service-name={backend}")["items"]
            ready = [ip for item in slices for endpoint in item["endpoints"] if endpoint["conditions"].get("ready")
                     for ip in endpoint["addresses"]]
            if ready == [pod_ip]:
                break
            time.sleep(1)
        else:
            raise RuntimeError(f"{backend}.{backend_namespace} has no unique ready Service backend")

        if args.reply_revocation:
            check_reply_revocation(backend, vip, pod_ip)
            return

        target = f"{backend}.{backend_namespace}"
        checks = [
            (owner, pod_ip, 18080, "same-tenant-direct", True),
            (owner, vip, 8080, "same-tenant-service", True),
        ]
        if backend_namespace == other:
            vip = resolve_address(outsider, f"{target}.svc.cluster.local.", vip)
            headless_ip = resolve_address(outsider, f"{backend}-headless.{backend_namespace}.svc.cluster.local.", pod_ip)
            checks.append((outsider, headless_ip, 18080, "cross-tenant-headless", False))
        checks.append((outsider, vip, 8080, "cross-tenant-service", False))
        for namespace, address, port, label, allowed in checks:
            for protocol in PROTOCOLS:
                attempts = 5 if label == "same-tenant-service" else 1
                for attempt in range(attempts):
                    token = f"{run_id}-{target}-{label}-{protocol}-{attempt}"
                    reply = kube(*client_command(namespace, protocol, address, port, token)).strip()
                    received = token in kube("-n", backend_namespace, "logs", backend).splitlines()
                    expected = f"{address}:{port} {token}" if allowed else "no reply"
                    print(f"{namespace} -> {target} {label} {protocol}: "
                          f"backend received={received}; client {reply}", flush=True)
                    if received == allowed and reply == expected:
                        break
                    if attempt + 1 < attempts:
                        time.sleep(1)
                else:
                    raise RuntimeError(f"unexpected result for {namespace} -> {target} {label} {protocol}")

    for namespace, _, owner, outsider in service_groups:
        for backend in BACKENDS:
            check_backend(namespace, owner, outsider, backend)

    if args.reply_revocation:
        return

    name = f"local.{apps}.svc.cluster.local."
    vip = get("service", "local", "-n", apps)["spec"]["clusterIP"]
    dns_ip = get("service", "kube-dns", "-n", "kube-system")["spec"]["clusterIP"]
    dns_slices = get("endpointslice", "-n", "kube-system", "-l", "kubernetes.io/service-name=kube-dns")
    dns_backends = sorted({address for item in dns_slices["items"] for endpoint in item["endpoints"]
                           if endpoint["conditions"].get("ready") for address in endpoint["addresses"]})
    if not dns_backends:
        raise RuntimeError("kube-dns has no ready backends")
    for namespace in (same, other):
        resolve_address(namespace, name, vip)
        for index, node in enumerate(workers[:2]):
            for protocol, transport in (("UDP", "+notcp"), ("TCP", "+tcp")):
                commands = ("-n", namespace, "exec", f"dns-client-{index}", "--", "dig")
                query = (name, "A", transport, "+time=2", "+tries=1", "+short")
                result = kube(*commands, f"@{dns_ip}", *query).strip()
                print(f"{namespace} on {node} resolved {name} via {protocol} DNS to {result}", flush=True)
                if result != vip:
                    raise RuntimeError(f"{protocol} query returned {result!r}, want {vip!r}")
                for backend in dns_backends:
                    direct = subprocess.run([*contexts, *commands, f"@{backend}", *query],
                                            capture_output=True, text=True)
                    if direct.returncode == 0:
                        raise RuntimeError(f"{protocol} DNS query reached CoreDNS Pod {backend} directly")
                print(f"{namespace} on {node} could not query CoreDNS Pods directly over {protocol}", flush=True)


if __name__ == "__main__":
    main()
