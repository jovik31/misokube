#!/usr/bin/env python3
"""Verify IPv4 Service traffic across three workers and multiple vClusters."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import importlib.util
import json
import math
from pathlib import Path
import re
import select
import subprocess
import sys
import time
import uuid


spec = importlib.util.spec_from_file_location(
    "vcluster_acceptance", Path(__file__).with_name("vcluster-service.py"))
review = importlib.util.module_from_spec(spec)
spec.loader.exec_module(review)

CLIENT_PROBE = review.DNS_CLIENT + r"""
from concurrent.futures import ThreadPoolExecutor
import json
import socket
import sys
import time


def probe(case, timeout, transport, *, measure=False):
    kind, protocol, address, port, value = case
    if kind == "dns":
        # A separate Python process per DNS request can swamp a small runner
        # during the cross-tenant matrix. Each query owns its socket and ID.
        try:
            return dns_query(address, protocol.lower(), value)
        except (OSError, ValueError, IndexError, struct.error) as error:
            return f"DNS error: {error}"

    timeout_result = "no reply"
    try:
        if protocol == "TCP":
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as connection:
                connection.settimeout(timeout)
                try:
                    if measure:
                        started = time.monotonic_ns()
                    connection.connect((address, port))
                    if measure:
                        transport["connect_ms"] = (time.monotonic_ns() - started) / 1e6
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
"""


CLIENT_BATCH = CLIENT_PROBE + r"""
def run_probe(case, timeout):
    transport = {}
    outcome = probe(case, timeout, transport)
    return outcome, transport


plan = json.load(sys.stdin)
with ThreadPoolExecutor(max_workers=16) as pool:
    results = [list(pool.map(lambda case: run_probe(case, timeout), probes)) for timeout, probes in plan]
    print(json.dumps(results))
"""

# Independent loops keep UDP running even if a TCP handshake times out.
# One complete sample per protocol precedes the ready signal, and one fresh
# sample follows the stop command. No fixed timeout truncates a long churn.
CONTINUOUS_CLIENT = CLIENT_PROBE + r"""
import threading

vip, prefix, qps = sys.argv[1:]
period = 1 / int(qps)
stop = threading.Event()
started = time.monotonic_ns()

def sample(protocol, ready):
    rows = []
    while True:
        final = stop.is_set()
        token = f"{prefix}-{protocol}-{len(rows)}"
        row = {"token": token}
        before = time.monotonic_ns()
        reply = probe(("service", protocol, vip, 8080, token), 2, row, measure=True)
        row["latency_ms"] = (time.monotonic_ns() - before) / 1e6
        row["offset_ms"] = (before - started) / 1e6
        if reply != f"{vip}:8080 {token}":
            row["error"] = reply
        rows.append(row)
        ready.set()
        if final:
            return {"seconds": (time.monotonic_ns() - started) / 1e9, "samples": rows}
        time.sleep(max(0, period - row["latency_ms"] / 1000))

with ThreadPoolExecutor(max_workers=2) as pool:
    events = {p: threading.Event() for p in ("TCP", "UDP")}
    streams = {p: pool.submit(sample, p, event) for p, event in events.items()}
    try:
        for event in events.values():
            if not event.wait(8):
                raise RuntimeError("initial probes timed out")
        print("ready", flush=True)
        if sys.stdin.readline().strip() != "stop":
            raise RuntimeError("missing stop command")
    finally:
        stop.set()
    print(json.dumps({p: f.result() for p, f in streams.items()}))
"""

PROTOCOLS = ("TCP", "UDP")
FANOUT = "fanout"


def backend_pod(name, worker, *, fanout):
    backend = review.pod(name, worker, echo=True)
    if fanout:
        backend["metadata"]["labels"]["group"] = FANOUT
    return backend


def create_fixtures(tenant, workers, replicas):
    review.kube(tenant, "-n", review.NS, "create", "serviceaccount", "probe")
    items = []
    services = {}
    fanout = []
    for index, worker in enumerate(workers):
        client = review.pod(f"client-{index}", worker)
        client["spec"]["containers"][0]["command"] = ["sleep", "86400"]
        items.append(client)
        for replica in range(replicas):
            name = f"backend-{index}-{replica}"
            backend = backend_pod(name, worker, fanout=replica == 0)
            if replica == 0:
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
            if review.BPF_SERVICES:
                grants = set(review.bpf_status(worker)["generations"])
            else:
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
        for case, (actual, transport) in zip(group, outcomes, strict=True):
            rows.append({"source": source, "worker": pod["worker"], "phase": phase,
                         **case, "actual": actual, **transport})
    return rows


def backend_evidence(state):
    backends = [(tenant, name) for tenant, item in state.items()
                for name in item["pods"] if name.startswith("backend-")]

    def logs(backend):
        tenant, name = backend
        pod = state[tenant]["pods"][name]
        text = review.kube("host", "-n", review.host_ns(tenant), "logs", pod["host_name"])
        return backend, text.splitlines()

    with ThreadPoolExecutor(max_workers=6) as pool:
        delivered = {}
        backend_logs = dict(pool.map(logs, backends))
        for backend, tokens in backend_logs.items():
            for token in tokens:
                delivered.setdefault(token, []).append(backend)
    return backend_logs, delivered


def run_matrix(root, stage, state, retired):
    clients = [(tenant, name) for tenant, item in state.items()
               for name in item["pods"] if name.startswith("client-")]
    with ThreadPoolExecutor(max_workers=3 if len(state) > 3 else 6) as pool:
        rows = [row for batch in pool.map(lambda client: probe_client(*client, state, retired, stage),
                                          clients) for row in batch]
    backend_logs, delivered = backend_evidence(state)
    failures = []
    counts = {}
    fanout = {}
    app_kinds = ("service", "pod", "withdrawn")
    for row in rows:
        kind, _, _, _, value = row["call"]
        hits = delivered.get(value, []) if kind in app_kinds else []
        candidates = set(map(tuple, row["backends"]))
        delivery_ok = len(hits) == 1 and hits[0] in candidates if candidates else not hits
        row["delivered"] = sorted(hits)
        counts[kind] = counts.get(kind, 0) + 1
        if row["actual"] != row["expected"] or not delivery_ok:
            failures.append(row)
        if row["resource"] == FANOUT and candidates:
            fanout.setdefault(row["source"], set()).update(backend for _, backend in hits)
    report = {"counts": counts, "allowed": sum(row["phase"] != "deny" for row in rows),
              "denied": sum(row["phase"] == "deny" for row in rows), "failures": len(failures),
              "fanout_backends_seen": {tenant: sorted(names) for tenant, names in fanout.items()}}
    (root / f"{stage}.json").write_text(json.dumps({"summary": report, "probes": rows}, indent=2) + "\n")
    print(f"{stage} {json.dumps(report, sort_keys=True)}", flush=True)
    if failures:
        backend_output = {"/".join(backend): lines for backend, lines in backend_logs.items()}
        (root / f"{stage}-backend-logs.json").write_text(json.dumps(backend_output, indent=2) + "\n")
        raise RuntimeError(f"{stage}: {len(failures)} probes failed, first failure: {failures[0]}")


def percentiles(values):
    ordered = sorted(values)
    if not ordered:
        return None
    return {f"p{p}": ordered[math.ceil(p * len(ordered) / 100) - 1] for p in (50, 95, 99)}


def performance(streams):
    rows = [sample for stream in streams for sample in stream["samples"]]
    passed = [row for row in rows if "error" not in row]
    # Streams start and finish independently. Sum their measured success
    # rates rather than dividing by API or whole-suite wall time.
    rate = sum(sum("error" not in row for row in stream["samples"]) / stream["seconds"]
               for stream in streams)
    summary = {"attempts": len(rows), "succeeded": len(passed), "failed": len(rows) - len(passed),
               "successful_requests_per_second": round(rate, 3),
               "request_latency_ms": percentiles(row["latency_ms"] for row in passed)}
    if any("connect_ms" in row for row in rows):
        summary["tcp_connect_ms"] = percentiles(row["connect_ms"] for row in rows if "connect_ms" in row)
    return summary


def continuous_report(args, streams, delivered, churn_seconds):
    first_failure = None
    seen = set()
    for tenant, entry in streams.items():
        target = (tenant, entry["backend"])
        for protocol in PROTOCOLS:
            stream = entry[protocol]
            if len(stream["samples"]) < 3 or stream["seconds"] < churn_seconds or stream["seconds"] <= 0:
                raise RuntimeError(f"{tenant} {protocol}: insufficient traffic across churn")
            for row in stream["samples"]:
                hits = delivered.get(row["token"], [])
                if row["token"] in seen:
                    row.setdefault("error", "duplicate sample token")
                seen.add(row["token"])
                if hits != [target]:
                    row.setdefault("error", "unexpected backend delivery")
                if "error" in row:
                    row["delivered"] = sorted(hits)
                    if first_failure is None:
                        first_failure = f"{tenant} {protocol} to {target[1]}: {row}"
            stream["summary"] = performance([stream])
    summary = {protocol: performance([entry[protocol] for entry in streams.values()])
               for protocol in PROTOCOLS}
    report = {"target_requests_per_second_per_tenant_per_protocol": args.continuous_qps,
              "churn_seconds": churn_seconds, "churn_rounds": args.churn_rounds,
              "summary": summary, "tenants": streams}
    path = args.artifacts / "continuous.json"
    path.write_text(json.dumps(report, indent=2) + "\n")
    print(f"continuous {json.dumps(summary, sort_keys=True)}", flush=True)
    if first_failure:
        raise RuntimeError(f"continuous traffic failed (see {path}), first failure: {first_failure}")


def continuous_churn(args, tenants, workers, expected, baseline):
    streams = {}
    with ExitStack() as cleanup:
        clients = {}
        for index, tenant in enumerate(tenants):
            # Only backend-i-0 churns. Probe a different, remote worker even
            # when the small fixture has just one backend per worker.
            client = f"client-{index % len(workers)}"
            name = f"backend-{(index + 1) % len(workers)}-0"
            pod = baseline[tenant]["pods"][client]
            vip = baseline[tenant]["services"][name]["vip"]
            streams[tenant] = {"client": client, "backend": name, "vip": vip}
            cmd = review.kube_args("host", "-n", review.host_ns(tenant), "exec", "-i", pod["host_name"],
                                   "--", "python", "-u", "-c", CONTINUOUS_CLIENT,
                                   vip, f"{review.NS}-load-{tenant}", args.continuous_qps)
            proc = cleanup.enter_context(subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                                          text=True))
            cleanup.callback(proc.kill)
            clients[tenant] = proc
        for tenant, proc in clients.items():
            if not select.select([proc.stdout], [], [], 30)[0] or proc.stdout.readline().strip() != "ready":
                raise RuntimeError(f"{tenant} continuous TCP/UDP probes did not start")

        def finish(tenant):
            proc = clients[tenant]
            try:
                output, _ = proc.communicate("stop\n", timeout=30)
            except subprocess.TimeoutExpired as error:
                raise RuntimeError(f"{tenant} continuous probes did not stop") from error
            if proc.returncode:
                raise RuntimeError(f"{tenant} continuous probes exited with {proc.returncode}: {output[:512]}")
            streams[tenant].update(json.loads(output))

        started = time.monotonic()
        restored = None
        try:
            restored, lifecycle = churn(args, tenants, workers, expected, baseline)
        finally:
            elapsed = time.monotonic() - started
            try:
                with ThreadPoolExecutor(max_workers=len(clients)) as pool:
                    list(pool.map(finish, clients))
                # On an interrupted churn the retiring Pods can be absent.
                # Preserve traffic evidence from just the stable backends then.
                state = restored or {t: {"pods": {s["backend"]: baseline[t]["pods"][s["backend"]]}}
                                     for t, s in streams.items()}
                _, delivered = backend_evidence(state)
                continuous_report(args, streams, delivered, elapsed)
            except Exception as error:
                if restored is not None:
                    raise
                print(f"Continuous traffic during failed churn: {error}", file=sys.stderr)
    return restored, lifecycle


def churn(args, tenants, workers, expected, baseline):
    lifecycle = {"workers": workers}
    for number in range(1, args.churn_rounds + 1):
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
        stage = "withdrawn" if number == 1 else f"withdrawn-{number}"
        run_matrix(args.artifacts, stage, remaining, retired)

        def recreate(tenant):
            name = retired[tenant]["name"]
            items = []
            if args.continuous_qps:
                pod = baseline[tenant]["pods"][name]
                review.kube(tenant, "-n", review.NS, "delete", "pod", name, "--timeout=90s", timeout=95)
                review.kube("host", "-n", review.host_ns(tenant), "wait", "pod/" + pod["host_name"],
                            "--for=delete", "--timeout=90s", timeout=95)
                items.append(backend_pod(name, pod["worker"], fanout=True))
            review.apply(tenant, [*items, review.service(name, name)])

        if args.continuous_qps:
            with ThreadPoolExecutor(max_workers=6) as pool:
                list(pool.map(recreate, tenants))
        else:
            for tenant in tenants:
                recreate(tenant)
        restored = wait_for_inventory(tenants, workers, expected, {})
        lifecycle["recreated"] = {}
        for tenant, old in retired.items():
            name = old["name"]
            replacement = restored[tenant]["services"][name]
            if replacement["uid"] == old["uid"]:
                raise RuntimeError(f"{tenant}/{name} did not get a new Service UID")
            change = {"old": old, "new": replacement}
            if args.continuous_qps:
                before, after = baseline[tenant], restored[tenant]
                change.update(old_pod=before["pods"][name], new_pod=after["pods"][name])
                if change["old_pod"]["uid"] == change["new_pod"]["uid"]:
                    raise RuntimeError(f"{tenant}/{name} did not get a new Pod UID")
                for kind in ("services", "pods"):
                    if any(after[kind].get(key) != value for key, value in before[kind].items() if key != name):
                        raise RuntimeError(f"{tenant} unrelated {kind} changed during churn round {number}")
            lifecycle["recreated"][tenant] = change
        if args.continuous_qps:
            lifecycle.setdefault("churn", []).append(lifecycle["recreated"])
        baseline = restored
    return baseline, lifecycle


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

        run_churn = continuous_churn if args.continuous_qps else churn
        restored, lifecycle = run_churn(args, tenants, workers, expected, baseline)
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
    parser.add_argument("--continuous-qps", type=int, default=0,
                        help="target fresh requests/s per tenant per protocol (TCP and UDP) during "
                             "Service and Pod churn, 0 disables traffic and Pod replacement")
    parser.add_argument("--churn-rounds", type=int, default=1,
                        help="withdrawal/replacement cycles, multiple rounds require --continuous-qps")
    parser.add_argument("--restart-worker", action="store_true", help="restart the third kind worker")
    parser.add_argument("--artifacts", type=Path, required=True, help="directory to create for results")
    args = parser.parse_args()
    if args.continuous_qps < 0 or args.churn_rounds < 1 or (not args.continuous_qps and args.churn_rounds != 1):
        parser.error("use nonnegative --continuous-qps and positive --churn-rounds, "
                     "multiple rounds require --continuous-qps")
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
