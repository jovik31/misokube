#!/usr/bin/env python3
"""Rehearse just an orchestrator image change on a populated disposable Helm lab."""

import argparse
import json
import os
import re
import subprocess
import sys
import tempfile
import time
import uuid
from contextlib import ExitStack
from pathlib import Path

import yaml

PLATFORM = "misokube-system"
HERE = Path(__file__).resolve().parent
INSTALL = HERE.parent / "install"
PIN = re.compile(r"[a-zA-Z0-9._:/-]+@sha256:[0-9a-f]{64}")


def call(*args, data=None, timeout=100, env=None):
    return subprocess.run(args, text=True, input=data, stdout=subprocess.PIPE,
                          timeout=timeout, check=True, env=env).stdout


def resources(manifest):
    result = {}
    for obj in yaml.safe_load_all(manifest):
        if obj:
            meta = obj["metadata"]
            key = (obj["kind"], meta.get("namespace"), meta["name"])
            if key in result:
                raise ValueError(f"duplicate object {key}")
            result[key] = obj
    return result


def check_transition(current, proposed, previous, candidate):
    if not PIN.fullmatch(previous) or not PIN.fullmatch(candidate) or previous.split("@")[1] == candidate.split("@")[1]:
        raise ValueError("two different pinned orchestrators are required")
    before = resources(current)
    spec = before["Deployment", PLATFORM, "orchestrator"]["spec"]["template"]["spec"]
    container, = spec["containers"]
    if container["name"] != "orchestrator" or container["image"] != previous:
        raise ValueError("unexpected installed orchestrator")
    container["image"] = candidate
    if before != resources(proposed):
        raise ValueError("unsupported transition outside the orchestrator image")


def exercise(args, stack, temp):
    context = "kind-" + args.disposable
    host = ["kubectl", "--context", context]
    helm = ["helm", "--kube-context", context, "-n", PLATFORM]
    guest = ["kubectl", "--kubeconfig", args.tenant_config, "--request-timeout=8s", "-n", "default"]
    name = "mk-rollout-" + uuid.uuid4().hex[:10]
    ns = [*host, "-n", name]
    state = [sys.executable, "-B", HERE / "rollout_state.py"]
    chart = temp / "candidate.tgz"
    chart.write_bytes(args.chart.read_bytes())
    status = json.loads(call(*helm, "status", "misokube", "-o", "json"))
    if status["info"]["status"] != "deployed":
        raise ValueError("need a stable starting revision")
    revision = str(status["version"])
    values = call(*helm, "get", "values", "misokube", "-o", "json")
    images = json.loads(values)["images"]
    previous = images["orchestrator"]
    options = ["-f", "-", "--set-string", "images.orchestrator=" + args.candidate]
    check_transition(call(*helm, "get", "manifest", "misokube"),
                     call(*helm, "template", "misokube", chart, *options, data=values),
                     previous, args.candidate)

    def objects():
        return call(*host, "-n", PLATFORM, "get", "daemonsets,deployments,replicasets,pods", "-o", "json")

    def verified(image):
        env = {k: v for k, v in os.environ.items() if not k.startswith("MISOKUBE_")}
        env.update(MISOKUBE_ORCHESTRATOR_IMAGE=image, MISOKUBE_DAEMON_IMAGE=images["daemon"],
                   MISOKUBE_CNI_IMAGE=images["cni"], MISOKUBE_TENANT_API_IMAGE=images["tenantAPI"])
        print(call(sys.executable, "-B", INSTALL / "verify_images.py", data=objects(), env=env).strip(), flush=True)

    verified(previous)
    call(*guest, "create", "configmap", name, "--from-literal=value=" + name)
    stack.callback(call, *guest, "delete", "configmap", name)

    def marker():
        obj = json.loads(call(*guest, "get", "configmap", name, "-o", "json"))
        return obj["metadata"]["uid"], obj["data"]["value"]

    def volume():
        namespace = "misokube-" + args.tenant
        pvc = json.loads(call(*host, "-n", namespace, "get", "pvc", "data-" + args.tenant + "-0", "-o", "json"))
        if pvc["status"]["phase"] != "Bound":
            raise RuntimeError("unbound vCluster PVC")
        return pvc["metadata"]["uid"], pvc["spec"]["volumeName"]

    original, pvc = marker(), volume()
    if original[1] != name:
        raise RuntimeError("initial tenant marker mismatch")
    call(*host, "create", "-f", "-", data=json.dumps({"apiVersion": "misokube.com/v1", "kind": "Tenant",
                                                     "metadata": {"name": name}, "spec": {"zones": 2}}))
    stack.callback(call, *host, "delete", "tenant", name, "--timeout=80s")
    call(*host, "wait", "tenant/" + name, "--for=condition=Assigned", "--timeout=80s")
    client, server = json.loads(call(*host, "get", "tenant", name, "-o", "json"))["status"]["assignedNodes"]
    labels = {"misokube.com/tenant": name, "misokube.com/managed": "true",
              "pod-security.kubernetes.io/enforce": "baseline"}
    call(*host, "create", "-f", "-", data=json.dumps({"apiVersion": "v1", "kind": "Namespace",
                                                     "metadata": {"name": name, "labels": labels}}))
    stack.callback(call, *host, "delete", "ns", name, "--timeout=90s")

    def pod(key, worker):
        spec = {"nodeSelector": {"kubernetes.io/hostname": worker}, "automountServiceAccountToken": False,
                "terminationGracePeriodSeconds": 1}
        cmd = ["sleep", "1800"]
        if key == "echo":
            cmd = ["sh", "-ec", f"echo {name} >/tmp/index.html && exec httpd -f -p 8080 -h /tmp"]
        call(*ns, "run", key, "--image=busybox:1.37.0", "--labels=app=" + key, "--restart=Never",
             "--overrides", json.dumps({"spec": spec}), "--command", "--", *cmd)
        call(*ns, "wait", "--for=condition=Ready", "pod/" + key, "--timeout=80s")

    pod("client", client)
    pod("echo", server)
    call(*ns, "create", "service", "clusterip", "echo", "--tcp=8080:8080")
    ip = call(*ns, "get", "pod", "echo", "-o", "jsonpath={.status.podIP}")
    vip = call(*ns, "get", "service", "echo", "-o", "jsonpath={.spec.clusterIP}")

    def continuity():
        if marker() != original:
            raise RuntimeError("tenant data changed")
        for address in (ip, vip):
            reply = call(*ns, "exec", "client", "--", "wget", "-qO-", "-T", "3",
                         f"http://{address}:8080", timeout=12)
            if reply.splitlines() != [name]:
                raise RuntimeError("incorrect Pod or Service response")

    # Allow initial EndpointSlice publication before testing continuity.
    # Once the rollout starts, every failed request is a test failure.
    for attempt in range(20):
        try:
            continuity()
            break
        except subprocess.CalledProcessError:
            if attempt == 19:
                raise
            time.sleep(1)

    upgrade = ["upgrade", "misokube", chart, "--skip-crds", *options]
    rollback = ["rollback", "misokube", revision]
    for operation, target in [(upgrade, args.candidate), (rollback, previous), (upgrade, args.candidate)]:
        pod("retire", client)
        baseline = call(*state, "capture", args.disposable, name)
        continuity()
        mixed = False
        probes = 0
        deadline = time.monotonic() + 240
        # The Helm command may finish before the old Pod leaves the cluster.
        # Sample while the old and new processes coexist, then wait for drain.
        with subprocess.Popen([*helm, *operation, "--wait", "--timeout", "180s"],
                              stdin=subprocess.PIPE, text=True, stdout=subprocess.DEVNULL) as proc:
            if operation == upgrade:
                proc.stdin.write(values)
            proc.stdin.close()
            while time.monotonic() < deadline:
                pods = [obj for obj in json.loads(objects())["items"] if obj["kind"] == "Pod"
                        and obj["metadata"].get("labels", {}).get("app") == "orchestrator"]
                ready = {p["spec"]["containers"][0]["image"] for p in pods
                         if any(c.get("ready") and c["name"] == "orchestrator"
                                for c in p["status"].get("containerStatuses", []))}
                if not ready:
                    raise RuntimeError("no ready admission replica during rollout")
                mixed |= ready == {previous, args.candidate}
                continuity()
                print(call(*state, "verify", args.disposable, name, data=baseline).strip(), flush=True)
                probes += 1
                if proc.poll() is not None:
                    if proc.returncode:
                        raise RuntimeError(f"Helm {operation[0]} failed")
                    if len(pods) == 2 and ready == {target} and all(
                            not p["metadata"].get("deletionTimestamp") for p in pods):
                        break
                time.sleep(1)
            else:
                raise RuntimeError("timed out draining old replicas")
        if not mixed or volume() != pvc:
            raise RuntimeError("missing mixed-version observation or changed storage")
        verified(target)
        print(f"{operation[0]} passed with mixed versions, stable PVC, and {probes} continuity checks", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--disposable", required=True, metavar="KIND_CLUSTER")
    parser.add_argument("--tenant", required=True)
    parser.add_argument("--tenant-config", required=True, type=Path)
    parser.add_argument("--chart", required=True, type=Path)
    parser.add_argument("--candidate", required=True)
    args = parser.parse_args()
    if not re.fullmatch("misokube-[a-z0-9-]+", args.disposable) or not re.fullmatch("[a-z0-9][a-z0-9-]+", args.tenant):
        parser.error("use a disposable misokube-* cluster and a provisioned tenant")
    if not PIN.fullmatch(args.candidate):
        parser.error("supply the new orchestrator image by digest")
    with tempfile.TemporaryDirectory() as work, ExitStack() as stack:
        temp = Path(work)
        host = temp / "config"
        host.write_text(call("kind", "get", "kubeconfig", "--name", args.disposable))
        os.environ["KUBECONFIG"] = str(host)
        exercise(args, stack, temp)


if __name__ == "__main__":
    main()
