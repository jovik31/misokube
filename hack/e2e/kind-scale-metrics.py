"""Sample native Service pressure and kind-node cgroups around a command or until SIGTERM."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
import json
import math
import os
from pathlib import Path
import re
import signal
import subprocess
import tempfile
import threading
import time


MAPS = ("tc_svc_select", "tc_svc_fwd", "tc_svc_rev", "tc_svc_return", "tc_svc_affinity",
        "tc_svc_ports", "tc_svc_charge", "tc_svc_quota")
RESOURCES = ("flows", "reservations")
FIELDS = ("usage", "limit", "reserve", "drops_total")
LABELS = {
    "agent_live": (), "agent_start_time_seconds": (), "lease_active": (),
    "collection_success": ("collector",), "collection_last_success_timestamp_seconds": ("collector",),
    "map_entries": ("map",), "map_capacity": ("map",),
    **{"node_" + field: ("resource",) for field in FIELDS},
    **{"tenant_" + field: ("tenant", "resource") for field in FIELDS},
}
LABEL = re.compile(r'\s*([a-zA-Z_]\w*)\s*=\s*("(?:[^"\\]|\\[n"\\])*")\s*(?:,|$)')
IDENTITY = ('{"id":{{json .Id}},"name":{{json .Name}},'
            '"cluster":{{json (index .Config.Labels "io.x-k8s.kind.cluster")}}}')

# Measure the entire kind node, including its workloads and page cache.
# PID 1 may run in systemd's init.scope underneath the node cgroup.
CGROUP = r"""
cd /sys/fs/cgroup
if [ -f cgroup.controllers ]; then
    path=$(awk -F: '$1=="0" {print $3}' /proc/1/cgroup)
    cd ".${path%/init.scope}"
    awk '$1=="usage_usec" {print "us", $2}' cpu.stat
    cat memory.current memory.max
else
    cpu=$(awk -F: '$2 ~ /(^|,)cpuacct(,|$)/ {print $3}' /proc/1/cgroup)
    mem=$(awk -F: '$2=="memory" {print $3}' /proc/1/cgroup)
    printf 'ns '
    cat "cpuacct${cpu%/init.scope}/cpuacct.usage" "memory${mem%/init.scope}/memory.usage_in_bytes" \
        "memory${mem%/init.scope}/memory.limit_in_bytes"
fi
"""


def read(*args):
    return subprocess.check_output(args, timeout=10, text=True, stderr=subprocess.DEVNULL)


def verified_nodes(name):
    if not re.fullmatch(r"misokube-[a-z0-9][a-z0-9-]*", name):
        raise ValueError("expected a disposable misokube-* kind cluster")
    local = set(read("kind", "get", "nodes", "--name", name).split())
    registered = set(read("kubectl", "--context", "kind-" + name, "--request-timeout=8s",
                          "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}").split())
    if not local or local != registered:
        raise ValueError("kind and Kubernetes node sets differ")
    ids = {}
    for node in sorted(local):
        if not re.fullmatch(re.escape(name) + r"-[a-z0-9-]+", node):
            raise ValueError("unexpected kind node name")
        # Inspect only the three required fields. Pin the verified container
        # ID for sampling so a name reused during recovery cannot redirect it.
        info = json.loads(read("docker", "inspect", "--type", "container", "--format", IDENTITY, node))
        if (info["cluster"] != name or info["name"] != "/" + node
                or not re.fullmatch(r"[a-f0-9]{64}", info["id"]) or info["id"] in ids.values()):
            raise ValueError("unexpected Docker node identity")
        ids[node] = info["id"]
    return ids


def service_series(text, node):
    # Read the exporter's fixed set of Prometheus text families. Tokenize
    # quoted labels, including escapes, commas and arbitrary label order.
    samples = {}
    for line in text.splitlines():
        if not line.startswith("misokube_service_"):
            continue
        match = re.fullmatch(r"misokube_service_(\w+)\s*\{(.*)\}\s+(\S+)(?:\s+-?\d+)?\s*", line)
        if not match:
            raise ValueError("malformed metric")
        family, raw, value = match.groups()
        if family not in LABELS:
            continue
        labels, pos = {}, 0
        while pos < len(raw):
            token = LABEL.match(raw, pos)
            if not token or token[1] in labels:
                raise ValueError("malformed metric labels")
            labels[token[1]] = json.loads(token[2])
            pos = token.end()
        if labels.pop("node", None) != node or set(labels) != set(LABELS[family]):
            raise ValueError("wrong node or labels")
        key = (family, *(labels[k] for k in LABELS[family]))
        number = float(value)
        if key in samples or not math.isfinite(number) or number < 0:
            raise ValueError("invalid or duplicate metric")
        if not family.endswith("_seconds"):
            if not number.is_integer():
                raise ValueError("fractional count")
            number = int(number)
        samples[key] = number
    return samples


def service_sample(text, node):
    samples = service_series(text, node)

    def flag(*key):
        value = samples[key]
        if value not in (0, 1):
            raise ValueError("invalid health indicator")
        return bool(value)

    def quota(prefix, *labels):
        used, limit, reserve, drops = (samples[(prefix + "_" + field, *labels)] for field in FIELDS)
        if not limit:
            raise ValueError("missing quota limit")
        # Ordinary limits can legitimately be exceeded by reserved traffic.
        return {"usage": used, "limit": limit, "reserve": reserve, "dropsTotal": drops, "ratio": used / limit}

    result = {"agentLive": flag("agent_live"), "agentStarted": samples[("agent_start_time_seconds",)]}
    errors = []
    for collector in ("maps", "stats"):
        if not flag("collection_success", collector):
            errors.append(collector + "_unavailable")
            continue
        result[collector + "Updated"] = samples[("collection_last_success_timestamp_seconds", collector)]
        if collector == "maps":
            result["maps"] = {}
            for name in MAPS:
                used, cap = samples[("map_entries", name)], samples[("map_capacity", name)]
                if not cap or used > cap:
                    raise ValueError("invalid map occupancy")
                result["maps"][name] = {"entries": used, "capacity": cap, "ratio": used / cap}
        else:
            result["leaseActive"] = flag("lease_active")
            result["nodeQuota"] = {r: quota("node", r) for r in RESOURCES}
            # Aggregate the tenant series in memory. Never save tenant IDs,
            # arbitrary labels, raw exposition, command arguments or stderr.
            tenants = {key[1] for key in samples if key[0].startswith("tenant_")}
            result["tenantCount"] = len(tenants)
            result["tenantQuota"] = {}
            for resource in RESOURCES:
                accounts = [quota("tenant", tenant, resource) for tenant in tenants]
                if accounts:
                    result["tenantQuota"][resource] = {
                        "highestRatio": max(accounts, key=lambda a: (a["ratio"], a["usage"], a["dropsTotal"])),
                        "dropsTotal": sum(a["dropsTotal"] for a in accounts),
                    }
    return result, errors


def resources(text, now, prior):
    unit, cpu, memory, maximum = text.split()
    if unit not in ("ns", "us") or not cpu.isdigit() or not memory.isdigit():
        raise ValueError("invalid cgroup data")
    ns = int(cpu) * (1000 if unit == "us" else 1)
    data = {"memoryBytes": int(memory), "cpuUsageNs": ns}
    if maximum != "max":
        limit = int(maximum)
        if limit <= 0:
            raise ValueError("invalid memory limit")
        if limit < 2**60:  # cgroup v1 represents unlimited memory with a large sentinel.
            data["memoryLimitBytes"] = limit
    if prior:
        elapsed = now - prior[0]
        if elapsed <= 0 or ns < prior[1]:
            raise ValueError("cgroup counter reset")
        data["cpuCores"] = (ns - prior[1]) / elapsed
        data["cpuIntervalNs"] = elapsed
    return data


def runner_memory(proc=Path("/proc")):
    # Optional on non-Linux runners. This describes the sampler's machine,
    # which may differ from the Docker VM that hosts the kind containers.
    sample = {}
    try:
        info = (proc / "meminfo").read_text()
        for key, value in re.findall(r"^(MemAvailable|SwapFree):\s+(\d+) kB$", info, re.M):
            sample[key[0].lower() + key[1:] + "Bytes"] = int(value) * 1024
        psi = (proc / "pressure/memory").read_text()
        for kind, value in re.findall(r"^(some|full) avg10=(\d+\.\d+) ", psi, re.M):
            sample[kind + "StallPercent10s"] = float(value)
    except OSError:
        pass
    return sample


def sample_node(node, container, port, previous):
    errors = []
    data = {"errors": errors}
    try:
        raw = read("docker", "exec", container, "sh", "-ec", CGROUP)
        now = time.monotonic_ns()
        data.update(resources(raw, now, previous.get(node)))
        previous[node] = (now, data["cpuUsageNs"])
    except (ValueError, KeyError, OSError, subprocess.SubprocessError):
        previous.pop(node, None)
        errors.append("resources_unavailable")
    try:
        text = read("docker", "exec", container, "curl", "--noproxy", "*", "-fsS",
                    "--max-time", "4", f"http://127.0.0.1:{port}/metrics")
        metrics, partial = service_sample(text, node)
        data.update(metrics)
        errors.extend(partial)
    except (OSError, subprocess.SubprocessError):
        errors.append("metrics_unreachable")
    except (ValueError, KeyError):
        errors.append("metrics_invalid")
    return data


def summarize(timeline):
    def aggregate(samples, key):
        # Weight CPU by actual elapsed time so a short final interval or
        # a slow scrape during a restart does not skew the whole run.
        pairs = [(s[key], s["cpuIntervalNs"] if key == "cpuCores" else 1) for s in samples if key in s]
        if not pairs:
            return None
        mean = sum(value * weight for value, weight in pairs) / sum(weight for _, weight in pairs)
        return {"mean": mean, "peak": max(value for value, _ in pairs), "samples": len(pairs)}

    nodes = {}
    for node in timeline[0]["nodes"]:
        samples = [tick["nodes"][node] for tick in timeline]
        started = [s["agentStarted"] for s in samples if "agentStarted" in s]
        failures = sum(bool(s["errors"]) for s in samples)
        nodes[node] = {
            "completeSamples": len(samples) - failures, "incompleteSamples": failures,
            "errors": dict(Counter(e for s in samples for e in s["errors"])),
            "observedAgentRestarts": sum(a != b for a, b in zip(started, started[1:])),
            "unhealthySamples": sum(s.get("agentLive") is False or s.get("leaseActive") is False for s in samples),
            "cpuCores": aggregate(samples, "cpuCores"),
            "memoryBytes": aggregate(samples, "memoryBytes"),
            "peakMaps": {k: max((s["maps"][k] for s in samples if "maps" in s),
                                key=lambda v: v["ratio"], default=None) for k in MAPS},
            "peakNodeQuota": {r: max((s["nodeQuota"][r] for s in samples if "nodeQuota" in s),
                                     key=lambda v: v["ratio"], default=None) for r in RESOURCES},
            "peakTenantQuota": {r: max((s["tenantQuota"][r]["highestRatio"] for s in samples
                                        if r in s.get("tenantQuota", {})),
                                       key=lambda v: v["ratio"], default=None) for r in RESOURCES},
        }
    return {"samples": len(timeline), "nodes": nodes}


def save(path, report):
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile("w", dir=path.parent, delete=False) as out:
        json.dump(report, out, allow_nan=False, separators=(",", ":"))
        out.write("\n")
    os.replace(out.name, path)


def run(args, stop):
    report = {"schemaVersion": 1, "cluster": args.name, "phase": args.phase,
              "intervalSeconds": args.interval, "timeline": []}
    try:
        ids = verified_nodes(args.name)
    except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError):
        report["error"] = "node_verification_failed"
        save(args.output, report)
        return 1
    previous = {}
    start = time.monotonic()
    with ThreadPoolExecutor(max_workers=min(len(ids), 8)) as pool:
        def capture(stage):
            tick = {"stage": stage, "timestamp": time.time(), "elapsedSeconds": time.monotonic() - start}
            tick["runnerMemory"] = runner_memory()
            jobs = {n: pool.submit(sample_node, n, cid, args.metrics_port, previous) for n, cid in ids.items()}
            tick["nodes"] = {n: task.result() for n, task in jobs.items()}
            report["timeline"].append(tick)
            report["summary"] = summarize(report["timeline"])
            save(args.output, report)

        capture("start")
        status = 0
        if args.command and not stop.is_set():
            try:
                proc = subprocess.Popen(args.command)
            except OSError:
                status = 127
            else:
                with proc:
                    while proc.poll() is None:
                        if stop.is_set():
                            proc.terminate()
                            break
                        try:
                            proc.wait(timeout=args.interval)
                        except subprocess.TimeoutExpired:
                            capture("during")
                    status = proc.wait()
                    if status < 0:
                        status = 128 - status
            report["commandExitCode"] = status
        else:
            while not stop.wait(args.interval):
                capture("during")
        capture("finish")
    complete = all(n["completeSamples"] and n["cpuCores"] for n in report["summary"]["nodes"].values())
    return status or int(not complete)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--name", required=True, help="disposable misokube-* kind cluster")
    parser.add_argument("--metrics-port", type=int, required=True)
    parser.add_argument("--output", type=Path, required=True, help="atomic JSON timeline and per-node summary")
    parser.add_argument("--interval", type=float, default=5, help="seconds between samples")
    parser.add_argument("--phase", default="scale", help="short identifier for this run")
    parser.add_argument("command", nargs=argparse.REMAINDER, help="optional command after --, otherwise sample until SIGTERM")
    args = parser.parse_args()
    if not 1024 <= args.metrics_port <= 65535 or not 1 <= args.interval <= 300:
        parser.error("use a metrics port in 1024..65535 and an interval in 1..300 seconds")
    if not re.fullmatch(r"[a-zA-Z0-9_.-]{1,64}", args.phase):
        parser.error("invalid phase name")
    if args.command:
        if args.command[0] != "--" or len(args.command) < 2:
            parser.error("specify a command after --")
        args.command = args.command[1:]
    stop = threading.Event()
    for sig in (signal.SIGTERM, signal.SIGINT):
        signal.signal(sig, lambda *_: stop.set())
    return run(args, stop)


if __name__ == "__main__":
    raise SystemExit(main())
