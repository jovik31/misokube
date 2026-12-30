"""Verify native Pod masquerading against a peer outside the kind nodes."""

from contextlib import ExitStack
import ipaddress
import json
import subprocess
import time
import uuid

from service_status import parse_status, proxy_free


IMAGE = "python:3.12-alpine"
CLIENTS = ("first", "second")
# The receiver has no host network, published ports, mounts or privileges.
# Each reply contains the source observed at the external socket.
SERVER = r'''
import json, os, signal, socketserver, sys, threading

def echo(handler):
    for line in handler.rfile:
        token = line.strip().decode()
        if not token.startswith(sys.argv[1]):
            return
        data = (json.dumps([token, handler.protocol, *handler.client_address]) + "\n").encode()
        os.write(1, data)
        handler.wfile.write(data)

class TCP(socketserver.StreamRequestHandler):
    protocol, handle = "tcp", echo

class UDP(socketserver.DatagramRequestHandler):
    protocol, handle = "udp", echo

signal.alarm(300)
with socketserver.UDPServer(("0.0.0.0", 18080), UDP) as udp, socketserver.ThreadingTCPServer(("0.0.0.0", 18080), TCP) as tcp:
    threading.Thread(target=udp.serve_forever, daemon=True).start()
    print("ready", flush=True)
    tcp.serve_forever()
'''

# Both clients use the same local port to the same external endpoint. Hold
# all four sockets open while the test reads the worker's pinned mappings.
CLIENT = r'''
import json, pathlib, signal, socket, sys, time

signal.alarm(240)
target, token = (sys.argv[1], 18080), sys.argv[2]
while not pathlib.Path("/tmp/start").exists():
    time.sleep(0.1)
held = []
for proto, kind in (("tcp", socket.SOCK_STREAM), ("udp", socket.SOCK_DGRAM)):
    sock = socket.socket(socket.AF_INET, kind)
    held.append(sock)
    sock.settimeout(5)
    sock.bind(("0.0.0.0", 42001))
    sock.connect(target)
    sock.sendall((token + "\n").encode())
    if proto == "udp":
        data, peer = sock.recvfrom(1024)
    else:
        data, peer = sock.makefile("rb").readline(1024), sock.getpeername()
    if peer != target or json.loads(data)[:2] != [token, proto]:
        raise RuntimeError(f"unexpected {proto} reply from {peer}: {data!r}")
    print(data.decode().strip(), flush=True)
time.sleep(180)
'''


def verify(records, clients, worker_ip, target, flows):
    expected = {(token, proto) for token in clients for proto in ("tcp", "udp")}
    translations = set()
    for token, protocol, source, port in records:
        if ((token, protocol) not in expected or source != worker_ip or type(port) is not int
                or not 10000 <= port < 30000 or (protocol, port) in translations):
            raise ValueError(f"unexpected external observation: {token} {protocol} {source}:{port}")
        client = clients[token] + ":42001"
        matches = [f["translated"] for f in flows if f["protocol"] == protocol and f["client"] == client
                   and f["destination"] == target + ":18080"]
        if matches != [f"{source}:{port}"]:
            raise ValueError(f"{protocol} {client} seen as {source}:{port}, pinned translations {matches}")
        expected.remove((token, protocol))
        translations.add((protocol, port))
        print(f"{protocol} {client} → {source}:{port} → {target}:18080 verified in both directions", flush=True)
    if expected:
        raise ValueError(f"missing external observations for {expected}")


def check_masquerade(context, platform, tenant, nodes):
    def kube(*args, data=None, timeout=20):
        return subprocess.check_output(["kubectl", "--context", context, *args], input=data, text=True, timeout=timeout).strip()

    def docker(*args):
        return subprocess.check_output(["docker", *args], text=True, timeout=120).strip()

    def networks(container):
        return json.loads(docker("inspect", "-f", "{{json .NetworkSettings.Networks}}", container))

    if not proxy_free(json.loads(kube("-n", platform, "get", "daemonset", "daemon", "-o", "json"))):
        raise ValueError("egress test requires a proxy-free NodeAgent")
    worker = next((node for node in nodes if node["metadata"]["labels"].get(f"misokube.com/tenant.{tenant}") == "true"
                   and node["metadata"]["labels"].get("misokube.com/policy-ready") == "true"
                   and "node-role.kubernetes.io/control-plane" not in node["metadata"]["labels"]
                   and any(c["type"] == "Ready" and c["status"] == "True" for c in node["status"]["conditions"])
                   and not node["spec"].get("unschedulable")), None)
    if not worker:
        raise ValueError(f"no eligible worker assigned to tenant {tenant}")
    name = worker["metadata"]["name"]
    worker_ip, = [a["address"] for a in worker["status"]["addresses"] if a["type"] == "InternalIP"]
    network, = [net for net, info in networks(name).items()
                if info["IPAddress"] == worker_ip and net not in ("bridge", "host", "none")]
    agent, = kube("-n", platform, "get", "pods", "-l", "app=daemon", "--field-selector",
                  f"spec.nodeName={name},status.phase=Running", "-o", "name").splitlines()

    def status():
        return parse_status(kube("-n", platform, "exec", agent, "-c", "daemon", "--", "/daemon", "--service-status"))

    run = uuid.uuid4().hex
    ns = "egress-" + run
    with ExitStack() as cleanup:
        receiver = docker("create", "--network", network, "--read-only", "--cap-drop", "ALL",
                          "--security-opt", "no-new-privileges", "--user", "65534:65534",
                          IMAGE, "python", "-u", "-c", SERVER, run).splitlines()[-1]
        cleanup.callback(docker, "rm", "-f", receiver)
        docker("start", receiver)
        target = str(ipaddress.IPv4Address(networks(receiver)[network]["IPAddress"]))
        for _ in range(20):
            if docker("logs", receiver) == "ready":
                break
            time.sleep(0.25)
        else:
            raise ValueError("external TCP and UDP receiver did not start")

        labels = {"misokube.com/tenant": tenant, "misokube.com/managed": "true", "misokube.com/egress-test": run,
                  "pod-security.kubernetes.io/enforce": "baseline"}
        cleanup.callback(kube, "delete", "namespace", "-l", f"misokube.com/egress-test={run}",
                         "--ignore-not-found", "--wait=false")
        kube("create", "-f", "-", data=json.dumps({"apiVersion": "v1", "kind": "Namespace",
                                                  "metadata": {"name": ns, "labels": labels}}))
        for pod in CLIENTS:
            spec = {"nodeSelector": {"kubernetes.io/hostname": name}, "automountServiceAccountToken": False,
                    "terminationGracePeriodSeconds": 1, "restartPolicy": "Never", "containers": [
                        {"name": "client", "image": IMAGE, "command": ["python", "-u", "-c", CLIENT, target, run + pod]}]}
            kube("-n", ns, "create", "-f", "-", data=json.dumps(
                {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": pod}, "spec": spec}))
        kube("-n", ns, "wait", "pods", "--all", "--for=condition=Ready", "--timeout=90s", timeout=95)
        clients = {}
        for pod in CLIENTS:
            item = json.loads(kube("-n", ns, "get", "pod", pod, "-o", "json"))
            if item["spec"].get("hostNetwork") or item["spec"]["nodeName"] != name:
                raise ValueError(f"{pod} is not a managed client on {name}")
            clients[run + pod] = item["status"]["podIP"]
        if len(set(clients.values())) != 2 or worker_ip in clients.values():
            raise ValueError(f"unexpected Pod IPs on {name}: {clients}")
        for _ in range(30):
            snapshot = status()
            if snapshot["leaseActive"] and set(clients.values()) <= set(snapshot["sources"]):
                break
            time.sleep(1)
        else:
            raise ValueError(f"{name} never published both Pod sources")
        for pod in CLIENTS:
            kube("-n", ns, "exec", pod, "--", "touch", "/tmp/start")
        replies = []
        for pod in CLIENTS:
            for _ in range(20):
                logs = kube("-n", ns, "logs", pod).splitlines()
                if len(logs) >= 2:
                    break
                time.sleep(0.5)
            if len(logs) != 2:
                raise ValueError(f"incomplete external TCP/UDP echo for {pod}: {logs}")
            replies.extend(logs)
        seen = docker("logs", receiver).splitlines()
        if not seen or seen[0] != "ready" or sorted(seen[1:]) != sorted(replies):
            raise ValueError(f"receiver and Pod evidence differ: {seen}, {replies}")
        snapshot = status()
        if not snapshot["leaseActive"] or not set(clients.values()) <= set(snapshot["sources"]):
            raise ValueError(f"{name} lost its lease or Pod sources during the egress test")
        verify([json.loads(line) for line in replies], clients, worker_ip, target, snapshot["masqueradeFlows"])
