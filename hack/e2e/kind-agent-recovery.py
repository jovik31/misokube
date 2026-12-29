"""Exercise control-plane Service lease expiry in a disposable proxy-free Helm lab."""

import argparse
from contextlib import contextmanager
import json
import re
import subprocess
import time

from service_status import CRICTL, agent_container, parse_status, proxy_free


@contextmanager
def independent_reader(node, pod):
    # The upstream kind image has crictl but no bpftool. Keep just a
    # temporary copy of the running static binary in this disposable node
    # so we can inspect its pinned maps after removing the NodeAgent Pod.
    def execute(*args):
        return subprocess.check_output(["docker", "exec", node, *args], text=True, timeout=12).strip()

    pid = json.loads(execute(*CRICTL, "inspect", agent_container(pod)))["info"]["pid"]
    if type(pid) is not int or pid <= 1:
        raise ValueError(f"invalid NodeAgent PID {pid!r}")
    path = execute("mktemp", "/var/lib/misokube-status-XXXXXX")
    if not re.fullmatch(r"/var/lib/misokube-status-[a-zA-Z0-9]{6}", path):
        raise ValueError(f"unexpected temporary reader path {path!r}")
    try:
        execute("cp", f"/proc/{pid}/root/daemon", path)
        execute("chmod", "0700", path)
        yield lambda: parse_status(execute(path, "--service-status"))
    finally:
        execute("rm", "-f", path)


def wait_for(description, check, timeout=90):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if check():
            return
        time.sleep(2)
    raise RuntimeError(f"timed out waiting for {description}")


def check(cluster):
    node = f"{cluster}-control-plane"
    platform = "misokube-system"
    kubectl = ["kubectl", "--context", f"kind-{cluster}", "--request-timeout=12s"]

    def kube(*args, manifest=None):
        return subprocess.check_output([*kubectl, *args], input=manifest, text=True, timeout=18).strip()

    def get(*args):
        return json.loads(kube("get", *args, "-o", "json"))

    def control_agent():
        pods = get("pods", "-n", platform, "-l", "app=daemon", "--field-selector", f"spec.nodeName={node}")
        return pods["items"]

    def live_status():
        agent, = control_agent()
        return parse_status(kube("-n", platform, "exec", agent["metadata"]["name"],
                                 "-c", "daemon", "--", "/daemon", "--service-status"))

    def dns_ready():
        # CoreDNS may run on the control plane. Its readiness probes can
        # fail while the agent is down and recover after Pod admission does.
        deployment = get("deployment", "coredns", "-n", "kube-system")
        if deployment["status"].get("readyReplicas", 0) != deployment["spec"]["replicas"]:
            return False
        status = live_status()
        return status["leaseActive"] and all(f"{protocol}/{dns}:53" in status["hostFrontends"]
                                             for protocol in ("udp", "tcp"))

    def patch(changes):
        kube("-n", platform, "patch", "daemonset/daemon", "--type=json", "-p", json.dumps(changes))

    nodes = set(subprocess.check_output(["kind", "get", "nodes", "--name", cluster], text=True).split())
    if node not in nodes or nodes != {item["metadata"]["name"] for item in get("nodes")["items"]}:
        raise ValueError("the kind nodes must match the selected host context")
    if kube("get", "daemonset", "kube-proxy", "-n", "kube-system", "--ignore-not-found", "-o", "name"):
        raise ValueError("expected a proxy-free cluster")
    webhook, = get("mutatingwebhookconfiguration", "misokube-pod-admission")["webhooks"]
    if webhook["failurePolicy"] != "Fail" or "daemon-set-controller" not in webhook["matchConditions"][0]["expression"]:
        raise ValueError("install the protected NodeAgent recovery condition before testing an outage")
    binding = get("validatingadmissionpolicybinding", "misokube-platform-workloads")
    if binding["spec"]["policyName"] != "misokube-platform-workloads" or "Deny" not in binding["spec"]["validationActions"]:
        raise ValueError("platform admission policy must be enforced")
    ds = get("daemonset", "daemon", "-n", platform)
    spec = ds["spec"]["template"]["spec"]
    if not proxy_free(ds):
        raise ValueError("expected a proxy-free NodeAgent")
    original, = control_agent()
    before = live_status()
    if not before["leaseActive"]:
        raise ValueError("expected an active, bounded control-plane Service lease")
    dns = get("service", "kube-dns", "-n", "kube-system")["spec"]["clusterIP"]
    wait_for("ready CoreDNS replicas and host DNS routes before the outage", dns_ready)
    # Both dry runs must work when the webhook is available. The second
    # request copies the agent's identity but comes from the test user.
    metadata = {k: original["metadata"][k] for k in ("labels", "generateName", "ownerReferences")}
    copied = json.dumps({"apiVersion": "v1", "kind": "Pod", "metadata": metadata, "spec": spec})
    probes = [
        ("ordinary Pod", ["-n", "default", "run", "agent-recovery-probe", "--image=busybox:1.36",
                          "--dry-run=server", "--restart=Never"], None),
        ("copied NodeAgent", ["-n", platform, "create", "--dry-run=server", "-f", "-"], copied),
    ]
    for _, probe, manifest in probes:
        kube(*probe, manifest=manifest)

    # Exclude just the control plane. OnDelete keeps the worker agents running
    # throughout the test. Restore the exact previous strategy and affinity.
    path = "/spec/template/spec/affinity/nodeAffinity/requiredDuringSchedulingIgnoredDuringExecution/nodeSelectorTerms"
    term, = spec["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
    narrowed = {**term, "matchExpressions": [*term["matchExpressions"],
                {"key": "node-role.kubernetes.io/control-plane", "operator": "DoesNotExist"}]}
    strategy = "/spec/updateStrategy"
    identity = {"op": "test", "path": "/metadata/uid", "value": ds["metadata"]["uid"]}
    with independent_reader(node, original) as read:
        pinned = read()
        if not pinned["leaseActive"] or pinned["mapID"] != before["mapID"]:
            raise RuntimeError("independent reader did not find the active NodeAgent maps")
        patch([identity, {"op": "test", "path": "/metadata/resourceVersion", "value": ds["metadata"]["resourceVersion"]},
               {"op": "replace", "path": strategy, "value": {"type": "OnDelete"}},
               {"op": "replace", "path": path, "value": [narrowed]}])
        try:
            wait_for("control-plane agent to stop", lambda: not control_agent())
            print(f"Waiting past the {before['leaseSeconds']}s host routing lease", flush=True)
            time.sleep(before["leaseSeconds"] + 2)
            expired = read()
            if control_agent() or expired["leaseActive"] or expired["mapID"] != before["mapID"]:
                raise RuntimeError("expected the original pinned Service maps with an expired host lease")
            for label, probe, manifest in probes:
                denied = subprocess.run([*kubectl, *probe], input=manifest, text=True, capture_output=True, timeout=18)
                if not denied.returncode or 'failed calling webhook "pods.misokube.com"' not in denied.stderr:
                    raise RuntimeError(f"expected fail-closed admission for {label}, got {denied.stderr}")
                print(f"Expired host lease blocked {label} admission", flush=True)
        finally:
            patch([identity, {"op": "test", "path": path, "value": [narrowed]},
                   {"op": "replace", "path": path, "value": [term]},
                   {"op": "replace", "path": strategy, "value": ds["spec"]["updateStrategy"]}])

    def recovered():
        pods = control_agent()
        if len(pods) != 1 or pods[0]["metadata"]["uid"] == original["metadata"]["uid"]:
            return False
        status = pods[0].get("status", {})
        return any(c["type"] == "Ready" and c["status"] == "True" for c in status.get("conditions", []))

    wait_for("replacement control-plane agent", recovered, timeout=150)
    wait_for("new host Service lease", lambda: live_status()["leaseActive"])
    for _, probe, manifest in probes:
        kube(*probe, manifest=manifest)
    if get("mutatingwebhookconfiguration", "misokube-pod-admission")["webhooks"] != [webhook]:
        raise RuntimeError("Pod admission configuration changed during recovery")
    print("A replacement agent restored Pod admission with the original fail-closed webhook")
    wait_for("ready CoreDNS replicas and restored host DNS routes", dns_ready)
    print("CoreDNS replicas and both host DNS routes recovered")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--disposable", required=True, metavar="CLUSTER")
    name = parser.parse_args().disposable
    if not name.startswith("misokube-"):
        parser.error("use a disposable misokube-* kind lab")
    check(name)
