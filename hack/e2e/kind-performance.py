#!/usr/bin/env python3
"""Measure a quiet disposable Linux kind lab before and after a daemon change.

Run once per image set on the same cluster. CNI ADD timings require the plugin's
duration_us log field. The CPU window covers idle NodeAgent processes only.
The TCP measurements include Python and checksum overhead on both test Pods.
"""

import argparse
import json
import math
import os
import re
import statistics
import subprocess
import sys
import tempfile
import time
import uuid
from contextlib import ExitStack
from pathlib import Path

# A greeting unique to this run proves that the client reached our server.
SERVER = r"""
import hashlib, socket, socketserver, sys
class Handler(socketserver.StreamRequestHandler):
    def handle(self):
        self.request.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        self.wfile.write(sys.argv[1].encode())
        while op := self.rfile.read(1):
            if op == b'e':
                self.wfile.write(self.rfile.read(64))
            elif op == b'u':
                digest = hashlib.sha256()
                for _ in range(512):
                    data = self.rfile.read(65536)
                    if len(data) != 65536:
                        raise ValueError('short bulk upload')
                    digest.update(data)
                self.wfile.write(digest.digest())
            else:
                raise ValueError('unknown request')
with socketserver.TCPServer(('0.0.0.0', 18080), Handler) as server:
    server.serve_forever()
"""

CLIENT = r"""
import hashlib, json, os, socket, sys, time
token, direct, vip, rounds = sys.argv[1:]
paths = [('direct', direct, 18080), ('cluster_ip', vip, 8080)]
chunk = os.urandom(65536)
size = len(chunk) * 512
digest = hashlib.sha256()
for _ in range(512):
    digest.update(chunk)
results = {}
for i in range(int(rounds)):
    for name, ip, port in paths[::1 if i % 2 == 0 else -1]:
        out = results.setdefault(name, {'rtt_us': [], 'upload_mbps': []})
        with socket.create_connection((ip, port), timeout=5) as conn, conn.makefile('rb') as stream:
            conn.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
            if conn.getpeername() != (ip, port) or stream.read(len(token)) != token.encode():
                raise RuntimeError('wrong endpoint')
            for n in range(216):
                payload = b'e' + os.urandom(64)
                start = time.perf_counter_ns()
                conn.sendall(payload)
                reply = stream.read(64)
                elapsed = time.perf_counter_ns() - start
                if reply != payload[1:]:
                    raise RuntimeError('bad echo')
                if n >= 16:
                    out['rtt_us'].append(elapsed / 1000)
            start = time.perf_counter_ns()
            conn.sendall(b'u')
            for _ in range(512):
                conn.sendall(chunk)
            ack = stream.read(32)
            elapsed = time.perf_counter_ns() - start
            if ack != digest.digest():
                raise RuntimeError('bad upload digest')
            out['upload_mbps'].append(round(size * 8000 / elapsed, 2))
print(json.dumps(results))
"""

# The kind node sees the containerd task PID in its own PID namespace.
PROC = r"""
pid=$(ctr -n k8s.io tasks ls | awk -v id="$1" '$1 == id {print $2}')
test -n "$pid"
getconf CLK_TCK
cut -d' ' -f1 /proc/uptime
awk '$2 == "(daemon)" {print $14+$15, $22}' "/proc/$pid/stat"
awk '/^VmRSS:/ {print $2}' "/proc/$pid/status"
"""


def command(*args, data=None):
    return subprocess.run(args, input=json.dumps(data) if data else None, check=True,
                          capture_output=True, text=True, timeout=100).stdout


def docker(node, *args):
    return command("docker", "exec", node, *args)


def distribution(values):
    ordered = sorted(values)
    return {"count": len(ordered), "p50": statistics.median(ordered),
            "p95": ordered[math.ceil(0.95 * len(ordered)) - 1],
            "p99": ordered[math.ceil(0.99 * len(ordered)) - 1]}


def api_reads(kube):
    # All clients, including controllers. Avoid attributing the total to MisoKube.
    totals = {"GET": 0, "LIST": 0}
    for line in kube("get", "--raw=/metrics").splitlines():
        if line.startswith("apiserver_request_total{"):
            match = re.search(r'\bverb="(GET|LIST)"', line)
            if match:
                totals[match[1]] += int(float(line.split()[-1]))
    if not all(totals.values()):
        raise RuntimeError("API request metrics are unavailable")
    return totals


def idle(kube, nodes, seconds):
    def tasks():
        pods = json.loads(kube("-n", "misokube-system", "get", "pods", "-l", "app=daemon", "-o", "json"))["items"]
        ids = {}
        for pod in pods:
            node = pod["spec"]["nodeName"]
            status, = pod["status"]["containerStatuses"]
            if not status["ready"] or node in ids or pod["metadata"].get("deletionTimestamp"):
                raise RuntimeError(f"NodeAgent rollout in progress on {node}")
            ids[node] = status["containerID"].removeprefix("containerd://")
        if set(ids) != set(nodes):
            raise RuntimeError("expected one ready NodeAgent on each kind node")
        return ids

    def snapshot():
        return {node: list(map(float, docker(node, "sh", "-ec", PROC, "sh", cid).split()))
                for node, cid in ids.items()}

    ids = tasks()
    start = snapshot()
    reads = api_reads(kube)
    began = time.monotonic()
    time.sleep(seconds)
    counts = api_reads(kube)
    elapsed = time.monotonic() - began
    end = snapshot()
    if ids != tasks() or any(counts[key] < reads[key] for key in counts):
        raise RuntimeError("agent changed or API counters reset during idle measurement")
    result = {}
    for node in sorted(nodes):
        hz, at, ticks, pid_start, rss = start[node]
        hz2, until, ticks2, pid_start2, rss2 = end[node]
        if hz != hz2 or pid_start != pid_start2 or ticks2 < ticks or until <= at:
            raise RuntimeError(f"process changed on {node}")
        result[node] = {"elapsed_s": round(until - at, 2), "cpu_seconds": (ticks2 - ticks) / hz,
                        "millicores": round(1000 * (ticks2 - ticks) / hz / (until - at), 3),
                        "rss_kib_start": int(rss), "rss_kib_end": int(rss2)}
    return {"agents": result, "api_window_s": round(elapsed, 2),
            "apiserver_all_clients": {key: counts[key] - reads[key] for key in counts}}


def add_sample(pod, node):
    if pod["spec"]["nodeName"] != node or pod["status"]["containerStatuses"][0]["restartCount"]:
        raise RuntimeError("unexpected Pod placement or restart")
    items = json.loads(docker(node, "crictl", "--runtime-endpoint", "unix:///run/containerd/containerd.sock",
                              "pods", "-o", "json"))["items"]
    cid, = [s["id"] for s in items if s["metadata"]["uid"] == pod["metadata"]["uid"] and s["state"] == "SANDBOX_READY"]
    lines = docker(node, "grep", "-F", f'container="{cid}"', "/var/log/misokube-cni.log")
    values = re.findall(r'CNI ADD .*interface="eth0" ok=true duration_us=(\d+)', lines)
    if len(values) != 1 or int(values[0]) <= 0:
        raise RuntimeError(f"expected a unique successful CNI ADD with duration_us on {node}")
    return int(values[0])


def exercise(kube, nodes, workers, args):
    name = "mk-perf-" + uuid.uuid4().hex[:12]

    def ns(*parts, **kwargs):
        return kube("-n", name, *parts, **kwargs)

    def pair(index):
        pods = []
        for pos, role in enumerate(("client", "server")):
            program = SERVER if role == "server" and not index else "import time; time.sleep(600)"
            pods.append({"apiVersion": "v1", "kind": "Pod",
                         "metadata": {"name": role, "labels": {"app": role}},
                         "spec": {"automountServiceAccountToken": False, "restartPolicy": "Never",
                                  "terminationGracePeriodSeconds": 1,
                                  "nodeSelector": {"kubernetes.io/hostname": workers[pos]},
                                  "containers": [{"name": "probe", "image": "python:3.12-alpine",
                                                  "imagePullPolicy": "IfNotPresent",
                                                  "command": ["python", "-c", program, name]}]}})
        started = time.monotonic()
        ns("create", "-f", "-", data={"kind": "List", "apiVersion": "v1", "items": pods})
        ns("wait", "--for=condition=Ready", "pod/client", "pod/server", "--timeout=80s")
        ready = time.monotonic() - started
        live = {p["metadata"]["name"]: p for p in json.loads(ns("get", "pods", "-o", "json"))["items"]}
        timings = {workers[i]: add_sample(live[role], workers[i]) for i, role in enumerate(("client", "server"))}
        return live["server"]["status"]["podIP"], timings, round(ready, 3)

    with ExitStack() as stack:
        kube("create", "-f", "-", data={"apiVersion": "misokube.com/v1", "kind": "Tenant",
                                         "metadata": {"name": name}, "spec": {"zones": len(workers)}})
        stack.callback(kube, "delete", "tenant", name, "--timeout=80s")
        kube("wait", "--for=condition=Assigned", "tenant/" + name, "--timeout=80s")
        labels = {"misokube.com/tenant": name, "misokube.com/managed": "true",
                  "pod-security.kubernetes.io/enforce": "baseline"}
        kube("create", "-f", "-", data={"apiVersion": "v1", "kind": "Namespace",
                                         "metadata": {"name": name, "labels": labels}})
        stack.callback(kube, "delete", "namespace", name, "--timeout=80s")
        ns("create", "service", "clusterip", "server", "--tcp=8080:18080")
        vip = json.loads(ns("get", "service", "server", "-o", "json"))["spec"]["clusterIP"]
        ip, warmup, warmup_ready = pair(0)
        if ip == vip:
            raise RuntimeError("Pod and Service addresses must differ")
        run = ("exec", "client", "--", "python", "-c", CLIENT, name, ip, vip)
        for attempt in range(6):
            try:
                ns(*run, "1")
                break
            except subprocess.CalledProcessError:
                if attempt == 5:
                    raise
                time.sleep(1)
        print(f"Sampling idle agents for {args.idle_seconds}s", flush=True)
        time.sleep(3)
        quiet = idle(kube, nodes, args.idle_seconds)
        tcp = json.loads(ns(*run, str(args.rounds)))
        for result in tcp.values():
            result["rtt_us"] = distribution(result["rtt_us"])
        timings = []
        ready_times = []
        for index in range(1, args.rounds + 1):
            ns("delete", "pods", "client", "server", "--timeout=60s")
            _, sample, ready = pair(index)
            timings.append(sample)
            ready_times.append(ready)
        # A successful ADD sample can hide earlier sandbox failures. Kubernetes
        # events are best effort and may aggregate retries for a single Pod.
        events = json.loads(ns("get", "events", "--field-selector=reason=FailedCreatePodSandBox", "-o", "json"))
        failed = sum(e.get("count") or 1 for e in events["items"])
        return {"cluster": args.disposable, "workers": workers[:2], "idle": quiet,
                "pair_ready_s": ready_times, "warmup_ready_s": warmup_ready,
                "sandbox_failure_events_including_warmup": failed,
                "tcp": tcp, "cni_add_warmup_us": warmup, "cni_add_us": timings,
                "cni_add_summary_us": distribution([v for pair in timings for v in pair.values()])}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--disposable", required=True, metavar="KIND_CLUSTER_NAME")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--idle-seconds", type=int, default=30)
    parser.add_argument("--rounds", type=int, default=3)
    args = parser.parse_args()
    if not re.fullmatch("misokube-[a-z0-9-]+", args.disposable) or args.rounds < 1 or args.idle_seconds < 10:
        parser.error("use a disposable misokube-* cluster, at least one round and at least 10 idle seconds")
    if args.output.exists():
        parser.error("provide a new output file")
    with tempfile.TemporaryDirectory() as work:
        config = Path(work) / "config"
        config.write_text(command("kind", "get", "kubeconfig", "--name", args.disposable))
        os.environ["KUBECONFIG"] = str(config)

        def kube(*parts, **kwargs):
            return command("kubectl", "--context", "kind-" + args.disposable, *parts, **kwargs)

        nodes = sorted(command("kind", "get", "nodes", "--name", args.disposable).split())
        workers = [node for node in nodes if node.startswith(args.disposable + "-worker")]
        if len(workers) < 2:
            parser.error("at least two kind workers required")
        data = exercise(kube, nodes, workers, args)
    with args.output.open("x") as output:
        json.dump(data, output, indent=2)
        output.write("\n")
    print(args.output)


if __name__ == "__main__":
    try:
        main()
    except subprocess.CalledProcessError as error:
        sys.exit(error.stderr.strip() or f"command failed ({error.returncode})")
