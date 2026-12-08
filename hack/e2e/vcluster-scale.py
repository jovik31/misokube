#!/usr/bin/env python3
"""Verify IPv4 Service traffic across three workers and multiple vClusters."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import importlib.util
import json
from pathlib import Path
import re
import subprocess
import sys
import time
import uuid


spec = importlib.util.spec_from_file_location(
    "vcluster_acceptance", Path(__file__).with_name("vcluster-service.py"))
review = importlib.util.module_from_spec(spec)
spec.loader.exec_module(review)

CLIENT_BATCH = "DNS_QUERY = " + repr(review.DNS_QUERY) + r"""
from concurrent.futures import ThreadPoolExecutor
import json
import socket
import subprocess
import sys
import time


def probe(case, timeout, transport):
    kind, protocol, address, port, value = case
    if kind == "dns":
        result = subprocess.run(
            [sys.executable, "-c", DNS_QUERY, address, protocol.lower(), value],
            capture_output=True, text=True, timeout=8)
        if result.returncode:
            return (result.stderr or result.stdout).strip()
        return result.stdout.strip()

    timeout_result = "no reply"
    try:
        if protocol == "TCP":
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as connection:
                connection.settimeout(timeout)
                try:
                    connection.connect((address, port))
                    transport["connected"] = True
                finally:
                    transport["local_endpoint"] = connection.getsockname()
                if kind == "api":
                    return "connected"
                timeout_result = "connected without reply"
                connection.sendall(value.encode())
                with connection.makefile("rb") as stream:
                    reply = stream.read(len(value))
                peer = connection.getpeername()
        else:
            with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as connection:
                connection.settimeout(timeout)
                connection.sendto(value.encode(), (address, port))
                transport["local_endpoint"] = connection.getsockname()
                reply, peer = connection.recvfrom(1024)
        return f"{peer[0]}:{peer[1]} {reply.decode(errors='replace')}"
    except TimeoutError:
        return timeout_result
    except OSError as error:
        return str(error)


def measure(case, timeout):
    started = time.monotonic()
    transport = {"started_ns": time.time_ns()}
    outcome = probe(case, timeout, transport)
    return outcome, round(time.monotonic() - started, 3), transport


plan = json.load(sys.stdin)
with ThreadPoolExecutor(max_workers=16) as pool:
    results = [list(pool.map(lambda case: measure(case, timeout), probes)) for timeout, probes in plan]
    print(json.dumps(results))
"""

PROTOCOLS = ("TCP", "UDP")
FANOUT = "fanout"


def create_fixtures(tenant, workers, replicas):
    review.kube(tenant, "-n", review.NS, "create", "serviceaccount", "probe")
    items = []
    services = {}
    fanout = []
    for index, worker in enumerate(workers):
        items.append(review.pod(f"client-{index}", worker))
        for replica in range(replicas):
            name = f"backend-{index}-{replica}"
            backend = review.pod(name, worker, echo=True)
            if replica == 0:
                backend["metadata"]["labels"]["group"] = FANOUT
                fanout.append(name)
            items.extend((backend, review.service(name, name)))
            services[name] = [name]
    fanout_service = review.service(FANOUT)
    fanout_service["spec"]["selector"] = {"group": FANOUT}
    items.append(fanout_service)
    services[FANOUT] = fanout
    review.apply(tenant, items)
    return services


def virtual_objects(tenant, kind):
    suffix = f"-x-{review.NS}-x-{tenant}"
    found = {}
    for obj in review.objects("host", kind, review.host_ns(tenant)):
        meta = obj["metadata"]
        annotations = meta.get("annotations", {})
        if annotations.get(review.OBJECT_NAMESPACE) == review.NS and annotations.get(review.OBJECT_NAME):
            found[annotations[review.OBJECT_NAME]] = obj
        elif meta["name"].endswith(suffix):
            found[meta["name"].removesuffix(suffix)] = obj
    return found


def inventory(tenants, workers, expected, *, withdrawn=None):
    state = {}
    for tenant in tenants:
        pods = virtual_objects(tenant, "pods")
        backends = {name for endpoints in expected[tenant].values() for name in endpoints}
        for index, worker in enumerate(workers):
            targets = [f"client-{index}"] + [
                name for name in sorted(backends) if name.startswith(f"backend-{index}-")]
            for name in targets:
                pod = pods.get(name)
                if (not pod or pod["spec"].get("nodeName") != worker
                        or not any(c["type"] == "Ready" and c["status"] == "True"
                                   for c in pod.get("status", {}).get("conditions", []))):
                    raise LookupError(f"{tenant}/{name} is not Ready on {worker}")

        services = virtual_objects(tenant, "services")
        if withdrawn and withdrawn[tenant] in services:
            raise LookupError(f"{tenant}/{withdrawn[tenant]} remains on the host")
        slices = review.objects("host", "endpointslices", review.host_ns(tenant))
        active = {}
        for name, backends in expected[tenant].items():
            if withdrawn and name == withdrawn[tenant]:
                continue
            service = services.get(name)
            if not service:
                raise LookupError(f"{tenant}/{name} has not synced")
            host_name = service["metadata"]["name"]
            matching_slices = [item for item in slices if item["metadata"]["labels"].get(
                review.LABEL_SERVICE) == host_name]
            expected_endpoints = {(pods[backend]["metadata"]["uid"], pods[backend]["status"]["podIP"])
                                  for backend in backends}
            actual_endpoints = {(endpoint.get("targetRef", {}).get("uid"), address)
                                for item in matching_slices for endpoint in item["endpoints"]
                                if endpoint.get("conditions", {}).get("ready")
                                for address in endpoint["addresses"]}
            if actual_endpoints != expected_endpoints:
                raise LookupError(f"{tenant}/{name} EndpointSlices have not converged")
            active[name] = {"vip": service["spec"]["clusterIP"], "uid": service["metadata"]["uid"],
                            "backends": backends}

        state[tenant] = {
            "pods": {name: {"host_name": pod["metadata"]["name"], "uid": pod["metadata"]["uid"],
                            "ip": pod["status"]["podIP"], "worker": pod["spec"]["nodeName"]}
                     for name, pod in pods.items()},
            "services": active,
            "dns": review.vip(tenant, "kube-dns", "kube-system"),
            "api": json.loads(review.kube("host", "-n", review.host_ns(tenant), "get", "service",
                                         tenant, "-o", "json"))["spec"]["clusterIP"],
        }
    return state


def wait_for_inventory(tenants, workers, expected, retired):
    withdrawn = {tenant: item["name"] for tenant, item in retired.items()}
    retired_vips = {item["vip"] for item in retired.values()}

    def converge():
        state = inventory(tenants, workers, expected, withdrawn=withdrawn)
        addresses = [item["vip"] for owner in state.values() for item in owner["services"].values()]
        addresses.extend(owner[kind] for owner in state.values() for kind in ("dns", "api"))
        if len(set(addresses)) != len(addresses):
            raise RuntimeError("Two fixture Services share a host VIP")
        for worker in workers:
            rules = review.daemon_kube(worker, "exec", "--", "nft", "list", "map",
                                      "ip", "misokube_service", "service_generations")
            grants = set(re.findall(r"(\d+\.\d+\.\d+\.\d+)\s*:\s*goto generation_\d+", rules))
            if not grants.issuperset(addresses) or not grants.isdisjoint(retired_vips):
                raise LookupError(f"Service verdicts have not converged on {worker}")
        return state

    return review.wait_for("sync Pods, EndpointSlices, and Service verdicts", converge, timeout=240)


def probe_client(source, client, state, retired, stage):
    allowed = []
    denied = []
    nonce = f"{review.NS}-{stage}-{source}-{client}"

    def append(owner, kind, address, port, allowed_backends=(), *, name=""):
        permitted = source == owner and kind != "withdrawn"
        checks = allowed if permitted else denied
        for protocol in (("TCP",) if kind == "api" else PROTOCOLS):
            value = f"{nonce}-{'a' if permitted else 'd'}{len(checks)}"
            want = "no reply"
            if permitted:
                if kind == "dns":
                    want = state[source]["services"][FANOUT]["vip"]
                else:
                    want = "connected" if kind == "api" else f"{address}:{port} {value}"
            query = f"{FANOUT}.{review.NS}.svc.cluster.local" if kind == "dns" else value
            checks.append({"target": owner, "resource": name, "call": [kind, protocol, address, port, query],
                           "expected": want, "backends": [[owner, backend] for backend in allowed_backends]
                           if permitted else []})

    for owner, fixture in state.items():
        own = source == owner
        for name, service in fixture["services"].items():
            if own or name == FANOUT or name.endswith("-0"):
                samples = 6 if own and name == FANOUT else 1
                for _ in range(samples):
                    append(owner, "service", service["vip"], 8080, service["backends"], name=name)
        for name, pod in fixture["pods"].items():
            if name.startswith("backend-") and (own or name.endswith("-0")):
                append(owner, "pod", pod["ip"], 18080, (name,), name=name)
        append(owner, "dns", fixture["dns"], 53)
        append(owner, "api", fixture["api"], 443)
        if owner in retired:
            append(owner, "withdrawn", retired[owner]["vip"], 8080, name=retired[owner]["name"])

    # Give the closing controls their own tokens for backend log correlation.
    closing = []
    for case in allowed:
        before = case["call"]
        value = before[-1] + "-after"
        if case["backends"]:
            case = {**case, "call": [*before[:-1], value],
                    "expected": case["expected"].removesuffix(before[-1]) + value}
        closing.append(case)
    plan = [("before", 5, allowed), ("deny", 2, denied), ("after", 5, closing)]
    pod = state[source]["pods"][client]
    payload = [[timeout, [case["call"] for case in group]] for _, timeout, group in plan]
    output = review.kube("host", "-n", review.host_ns(source), "exec", "-i", pod["host_name"], "--",
                         "python", "-c", CLIENT_BATCH, data=payload, timeout=160)
    results = json.loads(output)
    rows = []
    for (phase, _, group), outcomes in zip(plan, results, strict=True):
        for case, (actual, seconds, transport) in zip(group, outcomes, strict=True):
            rows.append({"source": source, "worker": pod["worker"], "phase": phase,
                         **case, "actual": actual, "seconds": seconds, **transport})
    return rows


def run_matrix(root, stage, state, retired):
    started = time.monotonic()
    clients = [(tenant, name) for tenant, item in state.items()
               for name in item["pods"] if name.startswith("client-")]
    backends = [(tenant, name) for tenant, item in state.items()
                for name in item["pods"] if name.startswith("backend-")]

    def logs(backend):
        tenant, name = backend
        pod = state[tenant]["pods"][name]
        text = review.kube("host", "-n", review.host_ns(tenant), "logs", pod["host_name"])
        return backend, text.splitlines()

    with ThreadPoolExecutor(max_workers=6) as pool:
        rows = [row for batch in pool.map(lambda client: probe_client(*client, state, retired, stage),
                                          clients) for row in batch]
        delivered = {}
        backend_logs = dict(pool.map(logs, backends))
        for backend, tokens in backend_logs.items():
            for token in tokens:
                delivered.setdefault(token, set()).add(backend)

    failures = []
    counts = {}
    fanout = {}
    app_kinds = ("service", "pod", "withdrawn")
    for row in rows:
        kind, _, _, _, value = row["call"]
        hits = delivered.get(value, set()) if kind in app_kinds else set()
        candidates = set(map(tuple, row["backends"]))
        delivery_ok = len(hits) == 1 and hits.issubset(candidates) if candidates else not hits
        row["delivered"] = sorted(hits)
        counts[kind] = counts.get(kind, 0) + 1
        if row["actual"] != row["expected"] or not delivery_ok:
            failures.append(row)
        if row["resource"] == FANOUT and candidates:
            fanout.setdefault(row["source"], set()).update(backend for _, backend in hits)
    report = {"counts": counts, "allowed": sum(row["phase"] != "deny" for row in rows),
              "denied": sum(row["phase"] == "deny" for row in rows), "failures": len(failures),
              "elapsed_seconds": round(time.monotonic() - started, 2),
              "fanout_backends_seen": {tenant: sorted(names) for tenant, names in fanout.items()}}
    (root / f"{stage}.json").write_text(json.dumps({"summary": report, "probes": rows}, indent=2) + "\n")
    print(f"{stage} {json.dumps(report, sort_keys=True)}", flush=True)
    if failures:
        backend_output = {"/".join(backend): lines for backend, lines in backend_logs.items()}
        (root / f"{stage}-backend-logs.json").write_text(json.dumps(backend_output, indent=2) + "\n")
        raise RuntimeError(f"{stage}: {len(failures)} probes failed, first failure: {failures[0]}")


def execute(args, tenants):
    workers = review.registered_workers(tenants, worker_count=3)
    print(f"Workers {', '.join(workers)}", flush=True)
    created = []
    try:
        expected = {}
        for tenant in tenants:
            review.kube(tenant, "create", "namespace", review.NS)
            created.append(tenant)
            expected[tenant] = create_fixtures(tenant, workers, args.replicas_per_worker)
        baseline = wait_for_inventory(tenants, workers, expected, {})
        workload_pods = sum(len(item["pods"]) for item in baseline.values())
        workload_services = sum(len(item["services"]) for item in baseline.values())
        print(f"Ready: {len(tenants)} tenants, {workload_pods} workload Pods, "
              f"{workload_services} workload Services", flush=True)
        (args.artifacts / "inventory.json").write_text(json.dumps(baseline, indent=2) + "\n")
        run_matrix(args.artifacts, "baseline", baseline, {})

        retired = {}
        for index, tenant in enumerate(tenants):
            name = f"backend-{index % len(workers)}-0"
            retired[tenant] = {"name": name, **baseline[tenant]["services"][name]}
            review.kube(tenant, "-n", review.NS, "delete", "service", name)
        remaining = wait_for_inventory(tenants, workers, expected, retired)
        for tenant in tenants:
            unaffected = set(baseline[tenant]["services"]) - {retired[tenant]["name"]}
            if any(remaining[tenant]["services"][name] != baseline[tenant]["services"][name]
                   for name in unaffected):
                raise RuntimeError(f"{tenant} unrelated Services changed during withdrawal")
        run_matrix(args.artifacts, "withdrawn", remaining, retired)

        for tenant, old in retired.items():
            review.apply(tenant, [review.service(old["name"], old["name"])])
        restored = wait_for_inventory(tenants, workers, expected, {})
        lifecycle = {"workers": workers, "recreated": {}}
        for tenant, old in retired.items():
            replacement = restored[tenant]["services"][old["name"]]
            if replacement["uid"] == old["uid"]:
                raise RuntimeError(f"{tenant}/{old['name']} did not get a new Service UID")
            lifecycle["recreated"][tenant] = {"old": old, "new": replacement}
        if args.restart_worker:
            node = workers[-1]
            started_at = review.command(("docker", "inspect", "-f", "{{.State.StartedAt}}", node))
            review.command(("docker", "restart", node), timeout=90)
            restarted_at = review.command(("docker", "inspect", "-f", "{{.State.StartedAt}}", node))
            if restarted_at == started_at:
                raise RuntimeError(f"{node} did not restart")
            review.kube("host", "wait", "node/" + node, "--for=condition=Ready", "--timeout=180s", timeout=185)
            recovered = wait_for_inventory(tenants, workers, expected, {})
            for tenant in tenants:
                for name, pod in restored[tenant]["pods"].items():
                    if recovered[tenant]["pods"][name]["uid"] != pod["uid"]:
                        raise RuntimeError(f"{tenant}/{name} was replaced during the worker restart")
            lifecycle["restart"] = {"worker": node, "started_before": started_at, "started_after": restarted_at}
            restored = recovered
        (args.artifacts / "lifecycle.json").write_text(json.dumps(lifecycle, indent=2) + "\n")
        run_matrix(args.artifacts, "restored", restored, {})
    finally:
        cleanup_errors = []
        for tenant in created:
            try:
                review.kube(tenant, "--request-timeout=8s", "delete", "namespace", review.NS,
                            "--ignore-not-found", "--wait=false")
            except (RuntimeError, subprocess.TimeoutExpired) as error:
                cleanup_errors.append(f"{tenant}/{review.NS}: {error}")
        if cleanup_errors:
            message = "Fixture cleanup failed: " + "\n".join(cleanup_errors)
            if sys.exc_info()[0] is None:
                raise RuntimeError(message)
            print(message, file=sys.stderr)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--context", required=True, help="host context for the disposable kind cluster")
    parser.add_argument("--host-kubeconfig", type=Path)
    parser.add_argument("--platform-namespace", default="default", help="namespace of the NodeAgent DaemonSet")
    parser.add_argument("--tenant", action="append", required=True, metavar="RELEASE=KUBECONFIG")
    parser.add_argument("--replicas-per-worker", type=int, default=3)
    parser.add_argument("--restart-worker", action="store_true", help="restart the third kind worker")
    parser.add_argument("--artifacts", type=Path, required=True, help="directory to create for results")
    args = parser.parse_args()
    tenants = {}
    for entry in args.tenant:
        name, _, config = entry.partition("=")
        if not name or not config or name == "host" or name in tenants:
            parser.error(f"invalid or duplicate tenant entry {entry!r}")
        tenants[name] = Path(config)
    if not args.context.startswith("kind-") or len(tenants) < 3 or args.replicas_per_worker < 1:
        parser.error("use a disposable kind context with at least three tenants and one replica per worker")

    review.CONTEXT = args.context
    review.PLATFORM_NAMESPACE = args.platform_namespace
    review.CONFIGS = {**tenants, "host": args.host_kubeconfig}
    review.RELEASES = {name: name for name in tenants}
    review.HOST_NAMESPACES = {name: f"misokube-{name}" for name in tenants}
    review.TENANTS = {}
    review.NS = "svc-scale-" + uuid.uuid4().hex[:8]
    args.artifacts.mkdir(parents=True, mode=0o700)
    execute(args, tenants)


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, OSError, LookupError, ValueError, subprocess.TimeoutExpired) as error:
        print(error, file=sys.stderr)
        sys.exit(1)
