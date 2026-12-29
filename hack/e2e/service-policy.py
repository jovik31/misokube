#!/usr/bin/env python3
"""Exercise Service policy in a disposable kind cluster."""

import argparse
from contextlib import contextmanager
import json
import select
import subprocess
import time
import uuid
from pathlib import Path
from textwrap import indent

ECHO = '''
import os
import socket
import threading

def udp_echo():
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as server:
        server.bind(("0.0.0.0", 18080))
        while True:
            message, peer = server.recvfrom(256)
            # TCP and UDP share stdout. Keep each token and newline in one write.
            os.write(1, message + b"\\n")
            server.sendto(message, peer)

threading.Thread(target=udp_echo, daemon=True).start()
with socket.create_server(("0.0.0.0", 18080)) as server:
    while True:
        connection, peer = server.accept()
        with connection:
            message = connection.recv(256)
            os.write(1, message + b"\\n")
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

HELD_REPLY_ECHO = f'''
from pathlib import Path
import socket
import threading
import time

def held_udp_echo():
{indent(HELD_ECHO.strip(), "    ")}

def tcp_echo(connection):
    with connection:
        connection.settimeout(24)
        message = connection.recv(256)
        if not message.startswith(b"hold:"):
            print(message.decode(), flush=True)
            connection.sendall(message)
            return
        connection.sendall(message)
        print(f"held {{message.decode()}}", flush=True)
        release = Path("/tmp/misokube-udp-release")
        deadline = time.monotonic() + 24
        while time.monotonic() < deadline:
            if release.exists() and release.read_bytes() == message:
                release.unlink()
                connection.sendall(message)
                print(f"released {{message.decode()}}", flush=True)
                return
            time.sleep(0.1)

threading.Thread(target=held_udp_echo, daemon=True).start()
with socket.create_server(("0.0.0.0", 18080)) as server:
    while True:
        connection, _ = server.accept()
        threading.Thread(target=tcp_echo, args=(connection,), daemon=True).start()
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
timeout_result = "no reply"
try:
    if protocol == "TCP":
        with socket.create_connection(address, timeout=timeout) as sock:
            if not token.startswith("hold:"):
                timeout_result = "connected without reply"
            message = token.encode()
            sock.sendall(message)
            with sock.makefile("rb") as stream:
                if token.startswith("hold:"):
                    try:
                        if stream.read(len(message)) != message:
                            raise RuntimeError("TCP connection did not echo before holding the reply")
                    except TimeoutError as error:
                        raise RuntimeError("TCP connection did not echo before holding the reply") from error
                reply = stream.read(len(message))
            peer = sock.getpeername()
    else:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
            sock.settimeout(timeout)
            sock.sendto(token.encode(), address)
            reply, peer = sock.recvfrom(256)
    print(f"{peer[0]}:{peer[1]} {reply.decode()}")
except TimeoutError:
    print(timeout_result)
'''

# Use a new socket for each flow and check every reverse translation. The
# orchestrating test separately accounts for each token at the two receivers.
FLOW_BATCH = '''
import socket
import sys

vip, prefix, count = sys.argv[1:]
address = (vip, 8080)
for protocol, kind in (("TCP", socket.SOCK_STREAM), ("UDP", socket.SOCK_DGRAM)):
    for i in range(int(count)):
        token = f"{prefix}-{protocol}-{i}".encode()
        with socket.socket(socket.AF_INET, kind) as sock:
            sock.settimeout(3)
            sock.connect(address)
            sock.sendall(token)
            if kind == socket.SOCK_STREAM:
                with sock.makefile("rb") as stream:
                    reply = stream.read(len(token))
            else:
                reply = sock.recv(256)
            if reply != token or sock.getpeername() != address:
                raise RuntimeError(f"unexpected {protocol} response to {token!r}: {reply!r}")
'''

# Keep the connected socket alive while the test changes the Service selector.
UDP_HANDOFF = '''
import socket
import sys

vip, prefix = sys.argv[1:]
address = (vip, 8080)
with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
    sock.settimeout(3)
    sock.connect(address)
    source = sock.getsockname()
    for backend in ("local", "remote"):
        if backend == "remote" and sys.stdin.readline().strip() != "continue":
            raise RuntimeError("selector change was not confirmed")
        token = f"{prefix}-{backend}".encode()
        sock.sendall(token)
        reply, peer = sock.recvfrom(256)
        if reply != token or peer != address or sock.getsockname() != source:
            raise RuntimeError(f"unexpected UDP reply to {token!r} from {peer}: {reply!r}")
        print(f"{backend} {source[0]}:{source[1]} {peer[0]}:{peer[1]}", flush=True)
'''

# Complete a TCP handshake before the rollout, then send data using that
# exact connection. The echo server closes after its first message.
TCP_RESTART = '''
import socket
import sys

vip, token = sys.argv[1:]
with socket.create_connection((vip, 8080), timeout=5) as conn:
    print("connected", flush=True)
    if sys.stdin.readline().strip() != "continue":
        raise RuntimeError("rollout not confirmed")
    conn.sendall(token.encode())
    with conn.makefile("rb") as reader:
        if reader.read(len(token)) != token.encode():
            raise RuntimeError("lost TCP stream during agent restart")
    print("received", flush=True)
'''

TENANT_LABEL = "misokube.com/tenant"
E2E_RUN_LABEL = "misokube.com/service-e2e-run"
BACKEND_LABEL = "misokube.com/service-e2e-backend"
BACKENDS = ("local", "remote")
PROTOCOLS = ("TCP", "UDP")
POOLS = {
    "cluster": {"internalTrafficPolicy": "Cluster"},
    "local": {"internalTrafficPolicy": "Local"},
    "affinity": {"sessionAffinity": "ClientIP", "sessionAffinityConfig": {"clientIP": {"timeoutSeconds": 600}}},
}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--context", required=True)
    parser.add_argument("--namespace-prefix", default="misokube-service-e2e")
    parser.add_argument("--platform-namespace", default="default",
                        help="Namespace of the daemon DaemonSet for --restart-agents")
    parser.add_argument("--tenants", nargs=2, metavar=("TENANT_A", "TENANT_B"), default=("tenant-a", "tenant-b"),
                        help="two existing tenants assigned to the same test workers")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--ebpf", action="store_true",
                       help="also check two-worker distribution, local traffic policy and ClientIP affinity")
    parser.add_argument("--restart-agents", action="store_true",
                        help="in a disposable kind lab, roll the daemon and repeat backend checks")
    modes.add_argument("--reply-revocation", action="store_true",
                       help="test binding immutability and held replies across Service grant withdrawal")
    modes.add_argument("--vip-reuse", action="store_true",
                       help="check old and new flows when test Services reuse a ClusterIP")
    parser.add_argument("--cilium-baseline", action="store_true",
                        help="use administrator-owned Cilium ingress and Service egress policy for VIP reuse")
    parser.add_argument("--workers", nargs=2, metavar=("CLIENT_WORKER", "SECOND_WORKER"),
                        help="worker names for the Cilium baseline")
    parser.add_argument("--observations", type=Path,
                        help="record VIP reuse observations, including any delivered old reply, as JSON lines")
    args = parser.parse_args()
    if args.restart_agents and (not args.ebpf or not args.context.startswith("kind-")):
        parser.error("--restart-agents requires --ebpf and a disposable kind context")
    if args.cilium_baseline and (not args.vip_reuse or not args.workers or not args.observations):
        parser.error("--cilium-baseline requires --vip-reuse, --workers and --observations")
    if args.workers and (not args.cilium_baseline or args.workers[0] == args.workers[1]):
        parser.error("--workers requires --cilium-baseline and two distinct workers")
    if args.observations and not args.vip_reuse:
        parser.error("--observations requires --vip-reuse")
    tenant_a, tenant_b = args.tenants
    if tenant_a == tenant_b:
        parser.error("--tenants requires two distinct tenants")
    run_id = uuid.uuid4().hex[:10]
    prefix = args.namespace_prefix + ("-binding" if args.reply_revocation else "")
    if args.vip_reuse:
        prefix = f"{prefix}-reuse-{run_id[:6]}"
    elif args.reply_revocation:
        prefix = f"{prefix}-{run_id[:6]}"
    apps = f"{prefix}-apps"
    same = f"{prefix}-tenant-a"
    other = f"{prefix}-tenant-b"
    contexts = ["kubectl", "--context", args.context]
    if args.observations:
        with args.observations.open("x"):
            pass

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

    def check_reply_revocation(backend, vip, pod_ip, protocol):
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
                reply = kube(*client_command(same, protocol, address, port, token, 0.75), timeout=4).strip()
                expected = f"{address}:{port} {token}" if allowed else "no reply"
                if reply == expected and (token in backend_logs()) == allowed:
                    return
                time.sleep(0.2)
            state = "reachable" if allowed else "denied"
            raise RuntimeError(f"{backend} {protocol} {address}:{port} did not become {state}")

        probe(vip, 8080, True, time.monotonic() + 10)
        for phase in ("active", "binding-preserved", "withdrawn"):
            revoke = phase == "withdrawn"
            extra_slice = f"{backend}-withdraw-{run_id}"
            token = f"hold:{run_id}-{backend}-{protocol}-{phase}"
            # Release well before the 20-second receive timeout and the kind UDP conntrack timeout.
            release_deadline = time.monotonic() + 15
            with subprocess.Popen(
                [*contexts, *client_command(same, protocol, vip, 8080, token, 20)],
                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            ) as client:
                try:
                    wait_for_log(f"held {token}", time.monotonic() + 5)
                    if phase == "binding-preserved":
                        # The trusted Namespace binding is immutable. A workload
                        # or operator action must not withdraw or reassign it
                        # while this live namespace has tenant-owned traffic.
                        try:
                            kube("label", "namespace", same, f"{TENANT_LABEL}-", timeout=4)
                        except RuntimeError as error:
                            if "misokube-vcluster-namespace" not in str(error) or "denied request" not in str(error):
                                raise
                        else:
                            raise RuntimeError("the host API allowed changing an enrolled tenant Namespace binding")
                        current = get("namespace", same)["metadata"].get("labels", {}).get(TENANT_LABEL)
                        if current != tenant_a:
                            raise RuntimeError(f"tenant Namespace binding changed unexpectedly: {current!r}")
                        probe(vip, 8080, True, release_deadline)
                        print(f"{backend} {protocol} Namespace tenant binding remained immutable", flush=True)
                    if revoke:
                        # The original ready endpoint stays in its slice.
                        # An additional untrusted slice withdraws the grant.
                        extra = {
                            "apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
                            "metadata": {"namespace": apps, "name": extra_slice, "labels": {
                                "kubernetes.io/service-name": backend,
                                "endpointslice.kubernetes.io/managed-by": "lab.misokube.com",
                            }},
                            "addressType": "IPv4", "endpoints": [],
                        }
                        kube("create", "-f", "-", input=json.dumps(extra), timeout=4)
                        probe(vip, 8080, False, release_deadline)
                        print(f"{backend} fresh {protocol} Service request denied after grant withdrawal", flush=True)
                    if time.monotonic() >= release_deadline or client.poll() is not None:
                        raise RuntimeError(f"{backend} held {protocol} reply missed its release window")
                    kube("-n", apps, "exec", backend, "--", "python", "-c", RELEASE, token, timeout=4)
                    wait_for_log(f"released {token}", release_deadline)
                    if revoke and time.monotonic() >= release_deadline:
                        raise RuntimeError(f"{backend} could not confirm the {protocol} release in time")
                    reply, error = client.communicate(timeout=22)
                    expected = "no reply" if revoke else f"{vip}:8080 {token}"
                    if client.returncode or reply.strip() != expected:
                        raise RuntimeError(f"{backend} held {protocol} reply with grant {phase}: {(error or reply).strip()!r}, "
                                           f"want {expected!r}")
                    print(f"{backend} held {protocol} reply with grant {phase}: {reply.strip()}", flush=True)
                    if revoke:
                        probe(pod_ip, 18080, True, time.monotonic() + 5)
                finally:
                    if client.poll() is None:
                        client.kill()
                    if revoke:
                        kube("-n", apps, "delete", "endpointslice", extra_slice, "--ignore-not-found", timeout=5)
        probe(vip, 8080, True, time.monotonic() + 10)

    def check_vip_reuse(backend):
        def create_service(namespace, vip=None, witness=False):
            ports = [{"name": protocol.lower(), "protocol": protocol,
                      "port": 8080, "targetPort": 18080} for protocol in PROTOCOLS]
            if witness:
                ports.append({"name": "udp-witness", "protocol": "UDP", "port": 8081, "targetPort": 18080})
            spec = {"selector": {"app": backend}, "ports": ports}
            if vip:
                spec["clusterIP"] = vip
            service = {"apiVersion": "v1", "kind": "Service",
                       "metadata": {"name": backend, "namespace": namespace}, "spec": spec}
            created = json.loads(kube("create", "-f", "-", "-o", "json",
                                      input=json.dumps(service), timeout=5))
            return created["metadata"]["uid"], created["spec"]["clusterIP"]

        def delete_service(namespace):
            kube("-n", namespace, "delete", "service", backend, "--timeout=5s", timeout=6)

        def logs(namespace):
            return kube("-n", namespace, "logs", backend, timeout=4).splitlines()

        def wait_for_log(message, deadline):
            while time.monotonic() < deadline:
                if message in logs(apps):
                    return
                time.sleep(0.2)
            raise RuntimeError(f"{backend} did not log {message!r}")

        def probe(source, protocol, vip, port, expected_backend, deadline):
            while time.monotonic() < deadline:
                token = f"{run_id}-{uuid.uuid4().hex[:10]}"
                reply = kube(*client_command(source, protocol, vip, port, token, 0.75), timeout=4).strip()
                received = [namespace for namespace in (apps, other) if token in logs(namespace)]
                if expected_backend is None:
                    if reply != "no reply" or received:
                        raise RuntimeError(f"{backend} denied {source} {protocol} got {reply!r}, backend logs {received}")
                    return
                if received == [expected_backend] and reply == f"{vip}:{port} {token}":
                    return
                if received and received != [expected_backend]:
                    raise RuntimeError(f"{backend} {source} {protocol} reached wrong backend {received}")
                time.sleep(0.2)
            raise RuntimeError(f"{backend} {source} {protocol} did not reach the expected state for {vip}:{port}")

        for replacement, owner, protocol in ((other, other, "TCP"), (apps, same, "UDP")):
            same_tenant = replacement == apps
            phase = "same-tenant" if same_tenant else "cross-tenant"
            old_uid, vip = create_service(apps)
            probe(same, protocol, vip, 8080, apps, time.monotonic() + 15)
            if args.observations:
                probe(other, protocol, vip, 8080, None, time.monotonic() + 5)
            token = f"hold:{run_id}-{backend}-{phase}"
            # Keep the hold below the normal 30-second unreturned UDP lifetime.
            release_deadline = time.monotonic() + 18
            with subprocess.Popen(
                [*contexts, *client_command(same, protocol, vip, 8080, token, 24)],
                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            ) as client:
                try:
                    wait_for_log(f"held {token}", time.monotonic() + 5)
                    change_started = time.monotonic()
                    delete_service(apps)
                    new_uid, reused = create_service(replacement, vip, witness=same_tenant)
                    if new_uid == old_uid or reused != vip:
                        raise RuntimeError(f"{backend} did not reuse {vip} for a different Service UID")

                    # In the same-tenant case, the replacement-only frontend port
                    # proves the new grant is installed without changing the held tuple.
                    probe(owner, protocol, vip, 8081 if same_tenant else 8080, replacement, release_deadline)
                    witness_after = time.monotonic() - change_started
                    if time.monotonic() >= release_deadline or client.poll() is not None:
                        raise RuntimeError(f"{backend} {phase} reply missed its release window")
                    kube("-n", apps, "exec", backend, "--", "python", "-c", RELEASE, token, timeout=4)
                    wait_for_log(f"released {token}", release_deadline)
                    reply, error = client.communicate(timeout=25)
                    reply = reply.strip()
                    reply_source, _, payload = reply.rpartition(" ")
                    if payload == token and reply_source:
                        outcome = "delivered"
                    else:
                        outcome = {"no reply": "timeout", f"{vip}:8080": "connection closed"}.get(reply)
                        reply_source = None
                    if client.returncode or outcome is None or (not args.observations and outcome != "timeout"):
                        raise RuntimeError(f"{backend} {phase} old {protocol} reply: {(error or reply).strip()!r}")
                finally:
                    if client.poll() is None:
                        client.kill()

            denied = other if same_tenant else same
            for transport in PROTOCOLS:
                probe(owner, transport, vip, 8080, replacement, time.monotonic() + 10)
                probe(denied, transport, vip, 8080, None, time.monotonic() + 5)
            if args.observations:
                observation = {
                    "run": run_id, "context": args.context,
                    "policy": "cilium" if args.cilium_baseline else "misokube",
                    "backend_placement": backend, "reassignment": phase, "protocol": protocol,
                    "vip": vip, "previous_service_uid": old_uid, "replacement_service_uid": new_uid,
                    "replacement_witness_seconds": round(witness_after, 3),
                    "old_reply": outcome, "old_reply_source": reply_source, "fresh_tcp_and_udp_controls": "pass",
                }
                with args.observations.open("a") as observations:
                    observations.write(json.dumps(observation) + "\n")
            print(f"{backend} {phase} reused {vip} from {old_uid} to {new_uid}: "
                  f"old {protocol} reply {outcome if args.observations else 'denied'}; "
                  "fresh TCP and UDP allowed only for current tenant", flush=True)
            delete_service(replacement)

    if args.workers:
        workers = args.workers
    else:
        nodes = get("nodes", "-l", f"{TENANT_LABEL}.{tenant_a}=true,{TENANT_LABEL}.{tenant_b}=true")
        workers = sorted(item["metadata"]["name"] for item in nodes["items"])
        if len(workers) < 2:
            raise RuntimeError(f"{tenant_a} and {tenant_b} must be assigned to at least two nodes")

    fixtures = []
    namespaces = [(apps, tenant_a), (same, tenant_a)]
    service_groups = [(apps, tenant_a, same, other)]
    program = HELD_REPLY_ECHO if args.reply_revocation or args.vip_reuse else ECHO
    pods = [("client", same, tenant_a, workers[0], "import time; time.sleep(3600)")]
    if not args.reply_revocation:
        namespaces.append((other, tenant_b))
        service_groups.append((other, tenant_b, other, same))
        pods.append(("client", other, tenant_b, workers[0], "import time; time.sleep(3600)"))
    for namespace, tenant, _, _ in service_groups:
        for backend, node in zip(BACKENDS, workers):
            pods.append((backend, namespace, tenant, node, program))
    for name, tenant in namespaces:
        labels = {"misokube.com/managed": "true", TENANT_LABEL: tenant,
                  "pod-security.kubernetes.io/enforce": "baseline"}
        if args.reply_revocation or args.vip_reuse:
            labels[E2E_RUN_LABEL] = run_id
        fixtures.append({"apiVersion": "v1", "kind": "Namespace",
                         "metadata": {"name": name, "labels": labels}})
    for name, namespace, tenant, node, program in pods:
        labels = {"app": name}
        if args.ebpf and namespace == apps and name in BACKENDS:
            labels[BACKEND_LABEL] = "true"
        fixtures.append({
            "apiVersion": "v1", "kind": "Pod",
            "metadata": {"namespace": namespace, "name": name,
                         "labels": labels},
            "spec": {"nodeSelector": {"kubernetes.io/hostname": node}, "containers": [{
                "name": "probe", "image": "python:3.12-alpine", "command": ["python", "-u", "-c", program],
            }]},
        })
    dns_namespaces = () if args.reply_revocation or args.vip_reuse else ((same, tenant_a), (other, tenant_b))
    for namespace, tenant in dns_namespaces:
        for index, node in enumerate(workers[:2]):
            fixtures.append({
                "apiVersion": "v1", "kind": "Pod",
                "metadata": {"namespace": namespace, "name": f"dns-client-{index}",
                             "labels": {}},
                "spec": {"nodeSelector": {"kubernetes.io/hostname": node}, "containers": [{
                    "name": "dnsutils", "image": "registry.k8s.io/e2e-test-images/agnhost:2.39",
                }]},
            })
    def start_fixtures(action):
        manifest = {"kind": "List", "apiVersion": "v1", "items": fixtures}
        print(kube(action, "-f", "-", input=json.dumps(manifest)), flush=True)
        for namespace, _ in namespaces:
            print(kube("-n", namespace, "wait", "--for=condition=Ready", "pod", "--all", "--timeout=90s"), flush=True)

    if args.vip_reuse:
        policy_name = f"service-lifecycle-{run_id}"
        try:
            if args.cilium_baseline:
                kube("create", "-f", "-", input=json.dumps(cilium_policies(policy_name, apps, same, other)), timeout=15)
            start_fixtures("create")
            for backend in BACKENDS:
                check_vip_reuse(backend)
        finally:
            try:
                kube("delete", "namespace", "-l", f"{E2E_RUN_LABEL}={run_id}",
                     "--ignore-not-found=true", "--wait=false", timeout=15)
            finally:
                if args.cilium_baseline:
                    kube("delete", "ciliumclusterwidenetworkpolicy", "-l", f"{E2E_RUN_LABEL}={policy_name}",
                         "--ignore-not-found=true", "--wait=false", timeout=15)
        return

    for namespace, _, _, _ in service_groups:
        for backend in BACKENDS:
            spec = {"selector": {"app": backend}, "ports": [
                {"name": proto.lower(), "protocol": proto, "port": 8080, "targetPort": 18080}
                for proto in PROTOCOLS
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
    if args.ebpf:
        fixtures.append({
            "apiVersion": "v1", "kind": "Service", "metadata": {"namespace": apps, "name": "udp-handoff"},
            "spec": {"selector": {"app": "local"}, "ports": [
                {"name": "udp", "protocol": "UDP", "port": 8080, "targetPort": 18080}]},
        })
        for policy, options in POOLS.items():
            fixtures.append({
                "apiVersion": "v1", "kind": "Service",
                "metadata": {"namespace": apps, "name": f"pool-{policy}"},
                "spec": {"selector": {BACKEND_LABEL: "true"}, **options,
                         "ports": [{"name": p.lower(), "protocol": p, "port": 8080, "targetPort": 18080}
                                   for p in PROTOCOLS]},
            })

    affinity = {}

    @contextmanager
    def paused_client(program, vip, token):
        cmd = [*contexts, "-n", same, "exec", "-i", "client", "--", "python", "-u", "-c", program, vip, token]
        with subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, text=True) as client:
            try:
                if not select.select([client.stdout], [], [], 10)[0]:
                    raise RuntimeError(f"client did not start for {token}")
                yield client, client.stdout.readline().strip()
            finally:
                if client.poll() is None:
                    client.kill()

    def resume(client):
        result, _ = client.communicate("continue\n", timeout=10)
        if client.returncode:
            raise RuntimeError(f"client failed: {result!r}")
        return result.strip()

    def check_udp_handoff():
        name = "udp-handoff"
        svc = get("service", name, "-n", apps)
        vip = svc["spec"]["clusterIP"]
        prefix = f"{run_id}-{name}"

        def switch(backend):
            patch = [{"op": "test", "path": "/metadata/uid", "value": svc["metadata"]["uid"]},
                     {"op": "replace", "path": "/spec/selector/app", "value": backend}]
            kube("-n", apps, "patch", "service", name, "--type=json", "-p", json.dumps(patch), timeout=8)

        def logs(backend):
            return kube("-n", apps, "logs", backend, timeout=5).splitlines()

        def wait_for_backend(backend, worker):
            # A ready EndpointSlice can precede TC publication. Confirm with
            # independent control traffic before the one-shot socket probe.
            deadline = time.monotonic() + 20
            while time.monotonic() < deadline:
                slices = get("endpointslice", "-n", apps, "-l", f"kubernetes.io/service-name={name}",
                             "--request-timeout=4s")["items"]
                ready = [(ep["targetRef"]["name"], ep["nodeName"]) for item in slices
                         for ep in item["endpoints"] if ep["conditions"].get("ready")]
                if ready == [(backend, worker)]:
                    token = f"{run_id}-control-{uuid.uuid4().hex[:8]}"
                    reply = kube(*client_command(same, "UDP", vip, 8080, token, 1), timeout=5).strip()
                    if reply == f"{vip}:8080 {token}" and token in logs(backend):
                        return
                time.sleep(0.25)
            raise RuntimeError(f"{name} did not route to {backend} on {worker}")

        wait_for_backend("local", workers[0])
        with paused_client(UDP_HANDOFF, vip, prefix) as (client, first):
            if not first.startswith("local ") or f"{prefix}-local" not in logs("local"):
                raise RuntimeError(f"missing local UDP delivery or reply: {first!r}")
            switch("remote")
            try:
                wait_for_backend("remote", workers[1])
                result = resume(client)
                if result != first.replace("local ", "remote ", 1):
                    raise RuntimeError(f"UDP client tuple or reply changed: {first!r}, {result!r}")
            finally:
                switch("local")
        for backend in BACKENDS:
            tokens = [line for line in logs(backend) if line.startswith(prefix)]
            if tokens != [f"{prefix}-{backend}"]:
                raise RuntimeError(f"unexpected UDP handoff deliveries to {backend}: {tokens}")
        print(f"{name} preserved UDP client and VIP {first.removeprefix('local ')} across workers", flush=True)

    def check_pool(policy):
        service = f"pool-{policy}"
        vip = get("service", service, "-n", apps)["spec"]["clusterIP"]
        endpoints = get("endpointslice", "-n", apps, "-l", f"kubernetes.io/service-name={service}")["items"]
        ready = {ep["targetRef"]["name"]: ep["nodeName"] for item in endpoints
                 for ep in item["endpoints"] if ep["conditions"].get("ready")}
        if ready != dict(zip(BACKENDS, workers)):
            raise RuntimeError(f"{service} needs ready local and remote backends, got {ready}")

        prefix = f"{run_id}-{service}-{uuid.uuid4().hex[:8]}"
        count = 32
        kube("-n", same, "exec", "client", "--", "python", "-c", FLOW_BATCH, vip, prefix, str(count), timeout=30)
        for protocol in PROTOCOLS:
            token = f"{prefix}-{protocol}-outsider"
            if kube(*client_command(other, protocol, vip, 8080, token), timeout=10).strip() != "no reply":
                raise RuntimeError(f"cross-tenant {protocol} reached {service}")
        logs = {pod: kube("-n", apps, "logs", pod, timeout=10).splitlines() for pod in BACKENDS}
        for protocol in PROTOCOLS:
            marker = f"{prefix}-{protocol}-"
            received = {pod: [t for t in lines if t.startswith(marker)] for pod, lines in logs.items()}
            # Missing, duplicate, or cross-tenant delivery all fail this comparison.
            if sorted(t for tokens in received.values() for t in tokens) != sorted(f"{marker}{i}" for i in range(count)):
                raise RuntimeError(f"unexpected {service} {protocol} delivery: {received}")
            distribution = {pod: len(tokens) for pod, tokens in received.items()}
            actual = {pod for pod, flows in distribution.items() if flows}
            expected = {"local"} if policy == "local" else set(BACKENDS)
            if policy == "affinity":
                if len(actual) != 1:
                    raise RuntimeError(f"ClientIP did not pin {protocol} to one backend: {distribution}")
                expected = affinity.setdefault(protocol, actual)
            if actual != expected:
                raise RuntimeError(f"unexpected {service} {protocol} distribution: {distribution}")
            print(f"{service} {protocol} delivered {distribution} and blocked the other tenant", flush=True)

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
            for protocol in PROTOCOLS:
                check_reply_revocation(backend, vip, pod_ip, protocol)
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

    try:
        start_fixtures("create" if args.reply_revocation else "apply")
        for namespace, _, owner, outsider in service_groups:
            for backend in BACKENDS:
                check_backend(namespace, owner, outsider, backend)
        if args.ebpf:
            check_udp_handoff()
            for policy in POOLS:
                check_pool(policy)
            if args.restart_agents:
                def fixture_uids():
                    return {(namespace, pod["metadata"]["name"]): pod["metadata"]["uid"]
                            for namespace, _ in namespaces for pod in get("pods", "-n", namespace)["items"]}

                before = fixture_uids()
                vip = get("service", "remote", "-n", apps)["spec"]["clusterIP"]
                token = f"{run_id}-tcp-restart"
                with paused_client(TCP_RESTART, vip, token) as (client, first):
                    if first != "connected":
                        raise RuntimeError(f"TCP connection failed before restart: {first!r}")
                    kube("-n", args.platform_namespace, "rollout", "restart", "daemonset/daemon", timeout=10)
                    kube("-n", args.platform_namespace, "rollout", "status", "daemonset/daemon", "--timeout=180s", timeout=190)
                    if resume(client) != "received" or token not in kube("-n", apps, "logs", "remote").splitlines():
                        raise RuntimeError("cross-worker TCP stream did not survive NodeAgent restart")
                    print("Cross-worker TCP connection survived NodeAgent restart", flush=True)
                if before != fixture_uids():
                    raise RuntimeError("fixture Pods changed during NodeAgent restart")
                print(f"NodeAgents restarted with {len(before)} unchanged fixture Pod UIDs", flush=True)
                for policy in POOLS:
                    check_pool(policy)
    finally:
        if args.reply_revocation:
            kube("delete", "namespace", "-l", f"{E2E_RUN_LABEL}={run_id}",
                 "--ignore-not-found=true", "--wait=false", timeout=15)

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
                                            capture_output=True, text=True, timeout=12)
                    output = (direct.stdout + direct.stderr).strip()
                    if direct.returncode != 9 or "timed out" not in output.lower():
                        raise RuntimeError(f"{protocol} direct query to CoreDNS Pod {backend}: "
                                           f"expected a DNS timeout, got exit {direct.returncode} and {output!r}")
                print(f"{namespace} on {node} could not query CoreDNS Pods directly over {protocol}", flush=True)


def cilium_policies(name, apps, same, other):
    policies = []
    for suffix, namespaces, service_namespace in (("a", [apps, same], apps), ("b", [other], other)):
        # The cluster administrator assigns fixture Namespaces to each tenant.
        membership = {"matchExpressions": [{
            "key": "k8s:io.kubernetes.pod.namespace", "operator": "In", "values": namespaces,
        }]}
        policies.append({
            "apiVersion": "cilium.io/v2", "kind": "CiliumClusterwideNetworkPolicy",
            "metadata": {"name": f"{name}-{suffix}", "labels": {E2E_RUN_LABEL: name}},
            "spec": {
                "endpointSelector": membership,
                "ingress": [{"fromEndpoints": [membership]}],
                "egress": [{"toServices": [
                    {"k8sService": {"namespace": service_namespace, "serviceName": backend}}
                    for backend in BACKENDS
                ]}],
            },
        })
    return {"apiVersion": "v1", "kind": "List", "items": policies}


if __name__ == "__main__":
    main()
