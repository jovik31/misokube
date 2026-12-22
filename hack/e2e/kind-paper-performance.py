#!/usr/bin/env python3
"""Compare cross-worker Pod IP and ClusterIP paths in a disposable MisoKube lab."""

import argparse
import itertools
import json
import math
import os
import re
import statistics
import subprocess
import tempfile
import time
import uuid
from contextlib import ExitStack
from pathlib import Path

FORTIO = "fortio/fortio:1.69.3"
PAYLOAD = "m" * 64
PATHS = ("direct", "cluster_ip")
WORKLOADS = (("tcp", 20, 5), ("http", 15, 3))
PEERS = ("east", "west")
# A kind node is a container. Its cgroup has a distinct CPU counter even
# though all workers share the host's /proc/stat. Sample outside the Pods.
SAMPLE = """
while IFS= read -r line; do
    date +%s%N
    awk '$1 == "usage_usec" {print $2}' /sys/fs/cgroup/cpu.stat
done
"""


def command(*args, data=None, timeout=100):
    proc = subprocess.run(args, text=True, capture_output=True, timeout=timeout, check=False,
                          input=json.dumps(data) if data is not None else None)
    if proc.returncode:
        raise RuntimeError(f"{args[0]} failed: {(proc.stderr or proc.stdout)[-500:]}")
    return proc.stdout


def sample_readers(stack, workers):
    readers = []
    for worker in workers:
        reader = stack.enter_context(subprocess.Popen(
            ["docker", "exec", "-i", worker, "sh", "-ec", SAMPLE],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True))
        stack.callback(reader.stdin.close)
        readers.append(reader)
    return readers


def snapshot(readers):
    for reader in readers:
        reader.stdin.write("sample\n")
        reader.stdin.flush()
    return [(int(reader.stdout.readline()), int(reader.stdout.readline())) for reader in readers]


def measured(args, readers, seconds):
    # The tools report their own measurement interval. Exclude command
    # startup/teardown from CPU by keeping only full interior sample pairs.
    samples = [snapshot(readers)]
    with subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as proc:
        try:
            for _ in range(seconds + 12):
                try:
                    output, err = proc.communicate(timeout=1)
                    break
                except subprocess.TimeoutExpired:
                    samples.append(snapshot(readers))
            else:
                raise RuntimeError("benchmark command timed out")
        finally:
            if proc.poll() is None:
                proc.kill()
        if proc.returncode:
            raise RuntimeError((err or output)[-500:])
    data = json.loads(output)
    if "error" in data:
        raise RuntimeError(data["error"])
    if len(samples) < seconds:
        raise RuntimeError(f"short probe with only {len(samples)} CPU samples")
    window = samples[-seconds:]
    cpu = []
    for i, series in enumerate(zip(*window)):
        elapsed = (series[-1][0] - series[0][0]) / 1e9
        if not seconds - 1.5 < elapsed < seconds + 1 or any(
                n[1] < p[1] or n[0] <= p[0] for p, n in itertools.pairwise(series)):
            raise RuntimeError(f"invalid CPU samples on worker {i}")
        cpu.append((series[-1][1] - series[0][1]) / 1e6 / elapsed)
    return data, cpu, window


def metrics(data, test, ip, seconds):
    if test == "tcp":
        connected = data["start"]["connected"]
        receive = data["end"]["sum_received"]
        if ("error" in data or len(connected) != 6 or
                any(c["remote_host"] != ip for c in connected) or receive["bytes"] <= 0 or
                abs(receive["seconds"] - seconds) > 1 or not receive["bits_per_second"] > 0):
            raise RuntimeError("incomplete iperf3 run or incorrect target")
        cpu = data["end"]["cpu_utilization_percent"]
        # iperf3 reports percentages per process. A multithreaded process
        # can use several cores. Keep these separate from worker cgroup CPU.
        if not all(math.isfinite(cpu[k]) and cpu[k] >= 0 for k in ("host_total", "remote_total")):
            raise RuntimeError("invalid iperf3 CPU measurement")
        return {"receiver_gbps": receive["bits_per_second"] / 1e9,
                "iperf_version": data["start"]["version"],
                "sender_cpu_pct": cpu["host_total"], "receiver_cpu_pct": cpu["remote_total"],
                "retransmits": data["end"]["sum_sent"]["retransmits"]}
    hist = data["DurationHistogram"]
    count = hist["Count"]
    if (data["URL"] != f"http://{ip}:8080/" or data["RetCodes"] != {"200": count} or
            data["NumThreads"] != 4 or data["Sizes"]["Sum"] - data["HeaderSizes"]["Sum"] != count * 64 or
            not 98 <= data["ActualQPS"] <= 102 or abs(count - seconds * 100) > 4 or
            abs(data["ActualDuration"] / 1e9 - seconds) > 0.5):
        raise RuntimeError(f"invalid HTTP results: {data['RetCodes']}, {data['ActualQPS']} QPS")
    pct = {int(p["Percentile"]): p["Value"] * 1000 for p in hist["Percentiles"]}
    return {"requests": count, "qps": data["ActualQPS"], "mean_ms": hist["Avg"] * 1000,
            **{f"p{p}_ms": pct[p] for p in (50, 95, 99)}}


def summarize(rows, n, *, direct_tcp_only=False):
    result = {}
    if len({r["iperf_version"] for r in rows if r["test"] == "tcp"}) > 1:
        raise RuntimeError("mixed iperf3 versions")
    for test, _, _ in WORKLOADS:
        for path in PATHS:
            if direct_tcp_only and (test, path) != ("tcp", "direct"):
                continue
            group = [row for row in rows if row["path"] == path and row["test"] == test]
            if sorted((r["round"], r["source"]) for r in group) != [
                    (i, source) for i in range(1, n + 1) for source in PEERS]:
                raise RuntimeError(f"incomplete {test} {path} runs")
            fields = ["cpu_cores", "receiver_gbps", "sender_cpu_pct", "receiver_cpu_pct"] if test == "tcp" else [
                "cpu_cores", "mean_ms", "p50_ms", "p95_ms", "p99_ms", "qps"]
            stats = {}
            for field in fields:
                values = [r[field] for r in group]
                if not all(math.isfinite(x) and x > 0 for x in values):
                    raise RuntimeError(f"invalid {field}")
                stats[field] = {"median": statistics.median(values), "mean": statistics.mean(values),
                                "sample_sd": statistics.stdev(values)}
            result[f"{test}_{path}"] = stats
    return result


def container(name, image, args):
    return {"name": name, "image": image, "imagePullPolicy": "IfNotPresent", "command": args,
            "securityContext": {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]},
                                "readOnlyRootFilesystem": True, "runAsNonRoot": True, "runAsUser": 65534}}


def run(args, kube, workers):
    name = "mk-paper-" + uuid.uuid4().hex[:12]
    out = args.output
    n = 1 if args.smoke else 3

    def ns(*parts, **kw):
        return kube("-n", name, *parts, **kw)

    def verify():
        pods = json.loads(ns("get", "pods", "-o", "json"))["items"]
        result = {}
        for pod in pods:
            peer = pod["metadata"]["name"]
            statuses = pod["status"]["containerStatuses"]
            if (pod["spec"]["nodeName"] != workers[PEERS.index(peer)] or len(statuses) != 2 or
                    not all(c["ready"] and not c["restartCount"] for c in statuses)):
                raise RuntimeError("unexpected worker placement, readiness or restart")
            address = pod["status"]["podIP"]
            vip = json.loads(ns("get", "service", peer, "-o", "json"))["spec"]["clusterIP"]
            slices = json.loads(ns("get", "endpointslices", "-l", "kubernetes.io/service-name=" + peer,
                                  "-o", "json"))["items"]
            endpoints = [ep for s in slices for ep in s["endpoints"]]
            if (len(endpoints) != 1 or endpoints[0]["addresses"] != [address] or
                    endpoints[0]["targetRef"]["uid"] != pod["metadata"]["uid"] or
                    not endpoints[0]["conditions"]["ready"] or address == vip):
                raise RuntimeError("expected one ready Service backend with the same Pod UID")
            result[peer] = {"direct": address, "cluster_ip": vip, "uid": pod["metadata"]["uid"],
                            "images": sorted(c["imageID"] for c in statuses)}
        if set(result) != set(PEERS):
            raise RuntimeError("incomplete pair")
        return result

    def client(src, tool):
        return ["kubectl", "--context", "kind-" + args.disposable, "-n", name, "exec", src, "-c", tool, "--"]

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
        for peer, worker in zip(PEERS, workers):
            meta = {"name": peer, "labels": {"app": peer}}
            containers = [container("tcp", args.iperf_image, ["iperf3", "-s"]),
                          container("http", FORTIO, ["fortio", "server", "-quiet", "-http-port", "8080",
                                                    "-grpc-port", "disabled", "-redirect-port", "disabled",
                                                    "-tcp-port", "disabled", "-udp-port", "disabled", "-ui-path="])]
            containers[0]["volumeMounts"] = [{"name": "iperf-tmp", "mountPath": "/tmp"}]
            spec = {"nodeSelector": {"kubernetes.io/hostname": worker}, "containers": containers,
                    "volumes": [{"name": "iperf-tmp", "emptyDir": {"sizeLimit": "16Mi"}}],
                    "terminationGracePeriodSeconds": 1, "automountServiceAccountToken": False, "restartPolicy": "Never"}
            ns("create", "-f", "-", data={"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": spec})
            ns("create", "service", "clusterip", peer, "--tcp=5201:5201", "--tcp=8080:8080")
        ns("wait", "--for=condition=Ready", "pods", "--all", "--timeout=90s")
        pair = verify()
        for src, dst in (PEERS, PEERS[::-1]):
            for path in PATHS:
                token = uuid.uuid4().hex * 2
                for attempt in range(10):
                    try:
                        reply = command(*client(src, "http"), "fortio", "curl", "-quiet", "-payload",
                                        token, f"http://{pair[dst][path]}:8080/", timeout=8)
                        if reply != token:
                            raise RuntimeError("HTTP body did not match the probe")
                        break
                    except RuntimeError:
                        if attempt == 9:
                            raise
                        time.sleep(1)
        readers = sample_readers(stack, workers[:2])
        rows = []
        # Retain both HTTP path probes and endpoint checks in focused runs.
        paths = ("direct",) if args.direct_tcp_only else PATHS
        workloads = WORKLOADS[:1] if args.direct_tcp_only else WORKLOADS
        for test, duration, warmup in workloads:
            for index in range(n + 1):
                seconds = 3 if args.smoke else duration if index else warmup
                for pos, (src, dst) in enumerate((PEERS, PEERS[::-1])):
                    for path in paths[::1 if (index + pos) % 2 else -1]:
                        ip = pair[dst][path]
                        cmd = client(src, test)
                        if test == "tcp":
                            cmd += ["iperf3", "-c", ip, "-P", "6", "-t", str(seconds), "-J"]
                        else:
                            cmd += ["fortio", "load", "-quiet", "-json", "-", "-qps", "100", "-c", "4",
                                    "-payload", PAYLOAD, "-p", "50,95,99", "-t", f"{seconds}s", f"http://{ip}:8080/"]
                        data, cpu, window = measured(cmd, readers, seconds)
                        key = f"{test}-{index}-{src}-{path}"
                        (out / (key + ".json")).write_text(json.dumps({"tool": data, "worker_samples": window}))
                        metric = metrics(data, test, ip, seconds)
                        print(key, metric, flush=True)
                        if not index:
                            mark = "0" if path == "direct" else "0x40000000"
                            evidence = command("docker", "exec", workers[PEERS.index(src)], "conntrack", "-L",
                                               "-f", "ipv4", "-p", "tcp", "--orig-src", pair[src]["direct"],
                                               "--orig-dst", ip, "--orig-port-dst", "5201" if test == "tcp" else "8080",
                                               "--reply-src", pair[dst]["direct"], "--reply-dst", pair[src]["direct"],
                                               "--mark", mark + "/0x40000000")
                            if not evidence.strip():
                                raise RuntimeError("missing expected conntrack path during warm-up")
                            continue
                        rows.append({"test": test, "round": index, "source": src, "path": path,
                                     "cpu_cores": sum(cpu), "worker_cores": cpu, **metric})
        if verify() != pair:
            raise RuntimeError("Pod or Service changed during test")
        return {"smoke": args.smoke, "workers": workers[:2], "pair": pair, "runs": rows,
                "direct_tcp_only": args.direct_tcp_only,
                "summary": summarize(rows, n, direct_tcp_only=args.direct_tcp_only)}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--disposable", required=True, metavar="KIND_CLUSTER")
    parser.add_argument("--iperf-image", required=True, help="contains iperf3")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--smoke", action="store_true", help="short functional check without paper durations")
    parser.add_argument("--direct-tcp-only", action="store_true",
                        help="time only Pod IP TCP in both directions, retaining both path preflights")
    args = parser.parse_args()
    if not re.fullmatch("misokube-[a-z0-9-]+", args.disposable):
        parser.error("use a disposable misokube-* cluster")
    args.output.mkdir(mode=0o700, parents=True, exist_ok=False)
    context = "kind-" + args.disposable
    with tempfile.TemporaryDirectory() as work:
        config = Path(work) / "config"
        config.write_text(command("kind", "get", "kubeconfig", "--name", args.disposable))
        os.environ["KUBECONFIG"] = str(config)

        def kube(*parts, **kw):
            return command("kubectl", "--context", context, *parts, **kw)

        kube("get", "--raw", "/apis/metrics.k8s.io/v1beta1/nodes")
        nodes = sorted(command("kind", "get", "nodes", "--name", args.disposable).split())
        workers = [node for node in nodes if node.startswith(args.disposable + "-worker")]
        if len(workers) < 2:
            parser.error("at least two workers required")
        data = run(args, kube, workers)
    (args.output / "results.json").write_text(json.dumps(data, indent=2) + "\n")


if __name__ == "__main__":
    main()
