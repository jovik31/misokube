"""Summarize measured traffic and resource usage from a native rehearsal."""

import argparse
import json
from pathlib import Path
import re


def control_planes(path):
    states = {}
    for line in path.read_text().splitlines()[1:]:
        namespace, pod, uid, ready, restarts, _ = line.split(maxsplit=5)
        if re.fullmatch(r"release-[a-j]-0", pod) and namespace == "misokube-" + pod[:-2]:
            states[pod] = uid, ready, restarts
    return states


def traffic(directory):
    report = json.loads((directory / "continuous.json").read_text())
    print(f"## {len(report['tenants'])} vClusters on three workers")
    before, after = (directory.parent / f"pods-{stage}.txt" for stage in ("before", "after"))
    if before.exists() and after.exists():
        initial, final = control_planes(before), control_planes(after)
        changed = sum(initial.get(name) != final.get(name) for name in initial.keys() | final.keys())
        if changed:
            noun = "Pod" if changed == 1 else "Pods"
            print(f"\n**Warning** — {changed} virtual control-plane {noun} changed identity, "
                  "readiness or restart count during the run. Check the Pod snapshots.")
    print(f"\nMeasured {report['churn_seconds']:.1f} seconds of traffic with "
          f"{report['churn_rounds']} replacement rounds planned. "
          f"Each tenant targeted {report['target_requests_per_second_per_tenant_per_protocol']} "
          "requests per second per protocol.\n")
    print("| Protocol | Successes | Failures | Successful requests/s | p50 ms | p95 ms | p99 ms |")
    print("| --- | ---: | ---: | ---: | ---: | ---: | ---: |")
    for protocol in ("TCP", "UDP"):
        row = report["summary"][protocol]
        latency = row["request_latency_ms"]
        times = " | ".join(f"{latency[k]:.3f}" if latency else "—" for k in ("p50", "p95", "p99"))
        print(f"| {protocol} | {row['succeeded']} | {row['failed']} | {row['successful_requests_per_second']:.2f} "
              f"| {times} |")
    connect = report["summary"]["TCP"].get("tcp_connect_ms")
    if connect:
        print(f"\nTCP connection times were {connect['p50']:.3f} ms at p50, "
              f"{connect['p95']:.3f} ms at p95 and {connect['p99']:.3f} ms at p99.\n")


def resources(path):
    data = json.loads(path.read_text())
    if "summary" not in data:
        print(f"**{data['phase']}** failed before sampling. Check the node identities.\n")
        return
    print(f"### {data['phase']} · {data['summary']['samples']} samples per node\n")
    if data.get("commandExitCode"):
        print("**Workload failed.** Results cover only the recorded interval.\n")
    pressure = [t["runnerMemory"]["fullStallPercent10s"] for t in data.get("timeline", [])
                if "fullStallPercent10s" in t.get("runnerMemory", {})]
    if pressure:
        print(f"Peak ten-second full memory stall on the runner was {max(pressure):.2f}%.\n")
    print("Peaks cover entire kind nodes, including workloads and page cache. "
          "Map occupancy reflects periodic scans.\n")
    print("| Node | CPU cores | MiB | Forward entries | Port reservations | Incomplete | Unhealthy |")
    print("| --- | ---: | ---: | ---: | ---: | ---: | ---: |")
    for node, values in data["summary"]["nodes"].items():
        maps = values["peakMaps"]
        cpu = f"{values['cpuCores']['peak']:.2f}" if values["cpuCores"] else "—"
        memory = f"{values['memoryBytes']['peak'] / 2**20:.0f}" if values["memoryBytes"] else "—"
        flows, ports = [(maps[name] or {}).get("entries", "—") for name in ("tc_svc_fwd", "tc_svc_ports")]
        print(f"| {node.removeprefix(data['cluster'] + '-')} | {cpu} | {memory} | {flows} | {ports} "
              f"| {values['incompleteSamples']} | {values['unhealthySamples']} |")
    print()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path, help="--scale or --recovery artifact directory")
    root = parser.parse_args().directory
    files = sorted(root.glob("*-metrics.json"))
    if not files:
        parser.error("no node samples found")
    if (root / "traffic/continuous.json").is_file():
        traffic(root / "traffic")
    for metrics in files:
        resources(metrics)
