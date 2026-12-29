#!/usr/bin/env bash
set -euo pipefail
umask 077

if [[ $# != 2 || -z "$1" || -z "$2" ]]; then
    printf '%s\n' 'Usage: preflight.sh CONTEXT IPV4_POD_CIDR' >&2
    exit 2
fi

context=$1
pod_cidr=$2
k() { kubectl --context "$context" --request-timeout=15s "$@"; }
workspace=$(mktemp -d)
trap 'rm -rf -- "$workspace"' EXIT

k get nodes -o json > "$workspace/nodes"
k -n default get service kubernetes -o json > "$workspace/api-service"
k get servicecidr kubernetes -o json > "$workspace/service-cidr"
if [[ ${MISOKUBE_KUBE_PROXY_MODE:-auto} == none ]]; then
    # A missing ConfigMap alone does not establish that kube-proxy is absent.
    daemonset=$(k -n kube-system get daemonset kube-proxy --ignore-not-found -o name)
    proxies=$(k -n kube-system get pods -l k8s-app=kube-proxy -o name)
    if [[ -n $daemonset || -n $proxies ]]; then
        echo 'MISOKUBE_KUBE_PROXY_MODE=none requires a cluster without kube-proxy' >&2
        exit 1
    fi
else
    k -n kube-system get configmap kube-proxy -o json > "$workspace/kube-proxy"
fi
k get namespaces -o json > "$workspace/namespaces"
k get pods --all-namespaces -o json > "$workspace/pods"
k get statefulsets,replicasets,deployments --all-namespaces -o json > "$workspace/controllers"
k get endpointslices --all-namespaces -o json > "$workspace/endpoint-slices"

python3 - "$workspace" "$pod_cidr" <<'PY'
import ipaddress
import json
import os
import re
import sys
from pathlib import Path

root = Path(sys.argv[1])
try:
    cluster = ipaddress.IPv4Network(sys.argv[2])
    api_vip = ipaddress.IPv4Address(json.loads((root / "api-service").read_text())["spec"]["clusterIP"])
except ValueError as error:
    sys.exit(f"Invalid cluster IPv4 networking: {error}")
service_cidrs = json.loads((root / "service-cidr").read_text())["spec"]["cidrs"]
ipv4_services = [network for raw in service_cidrs if (network := ipaddress.ip_network(raw)).version == 4]
if len(ipv4_services) != 1 or ipv4_services[0].prefixlen == 0:
    sys.exit("ServiceCIDR kubernetes must provide a specific IPv4 range")
services, = ipv4_services
if services.overlaps(cluster) or api_vip not in services:
    sys.exit(f"Service CIDR {services}, API Service {api_vip}, and Pod CIDR {cluster} are inconsistent")

expected = os.environ.get("MISOKUBE_KUBE_PROXY_MODE") or "auto"
if expected not in ("auto", "iptables", "nftables", "none"):
    sys.exit("MISOKUBE_KUBE_PROXY_MODE must be auto, iptables, nftables or none")

if expected == "none":
    actual = "none"
else:
    proxy = json.loads((root / "kube-proxy").read_text())["data"].get("config.conf", "")
    if not isinstance(proxy, str) or not proxy.strip():
        sys.exit("Cannot read the kube-proxy config.conf")

    # kubeadm emits block YAML with plain top-level keys. Require single-line
    # mode and clusterCIDR values so continuations cannot look like omissions.
    def unique_fields(pairs):
        fields = dict(pairs)
        if len(fields) != len(pairs):
            sys.exit("Duplicate field in kube-proxy config.conf")
        return fields

    if proxy.lstrip().startswith("{"):
        try:
            config = json.loads(proxy, object_pairs_hook=unique_fields)
        except json.JSONDecodeError:
            sys.exit("Invalid JSON in kube-proxy config.conf")
    else:
        fields = []
        for line in proxy.splitlines():
            line = re.sub(r"(^|\s)#.*$", "", line).rstrip()
            if not line or (not fields and line == "---"):
                continue
            if line.startswith((" ", "- ")) and fields and fields[-1][0] not in ("mode", "clusterCIDR"):
                continue
            field = re.fullmatch(r"([a-zA-Z0-9_-]+)[ \t]*:(?=[ \t]|$)(.*)", line)
            if not field:
                sys.exit("Expected kubeadm block YAML in kube-proxy config.conf")
            key, value = field.groups()
            value = value.strip()
            if value in ("~", "null", "Null", "NULL"):
                value = None
            elif len(value) >= 2 and value[0] == value[-1] and value[0] in ('"', "'"):
                value = value[1:-1]
            fields.append((key, value))
        config = unique_fields(fields)
    if not config:
        sys.exit("Cannot read the kube-proxy config.conf")
    actual = config.get("mode")
    if actual is None or actual == "":
        actual = "iptables"
    if actual not in ("iptables", "nftables"):
        sys.exit(f"Unsupported host kube-proxy mode {actual!r}")
    if expected != "auto" and actual != expected:
        sys.exit(f"Expected kube-proxy mode {expected}, found {actual}")
    proxy_cidr = config.get("clusterCIDR")
    if proxy_cidr not in (None, "", str(cluster)):
        sys.exit(f"kube-proxy clusterCIDR {proxy_cidr!r} differs from {cluster}")

nodes = json.loads((root / "nodes").read_text())["items"]
if not nodes:
    sys.exit("No nodes are registered")
allocations = {}
for node in nodes:
    name = node["metadata"]["name"]
    info = node["status"]["nodeInfo"]
    if (info["operatingSystem"], info["architecture"]) != ("linux", "amd64"):
        sys.exit(f"Node {name} has unsupported OS or architecture")
    spec = node["spec"]
    cidrs = spec.get("podCIDRs") or ([spec["podCIDR"]] if spec.get("podCIDR") else [])
    try:
        cidr, = [ipaddress.IPv4Network(value) for value in cidrs]
    except ValueError:
        sys.exit(f"Node {name} needs exactly one assigned IPv4 Pod CIDR")
    if not cidr.subnet_of(cluster) or cidr.prefixlen > 30:
        sys.exit(f"Node {name} Pod CIDR {cidr} is outside {cluster} or too small")
    for peer, existing in allocations.items():
        if cidr.overlaps(existing):
            sys.exit(f"Node {name} Pod CIDR {cidr} overlaps {peer} ({existing})")
    allocations[name] = cidr

def objects(name):
    return json.loads((root / name).read_text())["items"]

# A rolling upgrade needs one extra hostname for the hostNetwork endpoint.
# Estimate scheduling constraints, leaving capacity decisions to Kubernetes.
def webhook_candidate(node):
    spec = node["spec"]
    if node["metadata"].get("deletionTimestamp") or spec.get("unschedulable"):
        return False
    if not any(c["type"] == "Ready" and c["status"] == "True" for c in node["status"].get("conditions", [])):
        return False
    for taint in spec.get("taints", []):
        if taint["effect"] == "NoExecute" or (taint["effect"] == "NoSchedule" and
                taint["key"] not in ("node-role.kubernetes.io/control-plane", "misokube.com/policy-unavailable")):
            return False
    return True

pods = objects("pods")
if any(c["metadata"]["namespace"] == "misokube-system" and c["metadata"]["name"] == "orchestrator"
       and c["kind"] == "Deployment" for c in objects("controllers")):
    occupied = {pod["spec"].get("nodeName") for pod in pods
                if pod.get("status", {}).get("phase") not in ("Succeeded", "Failed") and
                (any(p.get("hostPort") == 8443 and p.get("protocol", "TCP") == "TCP"
                     for c in pod["spec"]["containers"] for p in c.get("ports", [])) or
                 (pod["metadata"]["namespace"] == "misokube-system" and
                  pod["metadata"].get("labels", {}).get("app") == "orchestrator"))}
    hostnames = {node["metadata"]["labels"].get("kubernetes.io/hostname") for node in nodes
                 if node["metadata"]["name"] in occupied}
    eligible = {node["metadata"]["labels"].get("kubernetes.io/hostname") for node in nodes
                if webhook_candidate(node)} - {None, ""}
    if len(eligible) < 3 or not (eligible - hostnames):
        print("Warning: insufficient eligible hostnames or no spare TCP 8443 for the webhook rollout. "
              "Provide a third host before upgrading.", file=sys.stderr)

def owner_of(obj):
    owners = [owner for owner in obj["metadata"].get("ownerReferences", []) if owner.get("controller")]
    return owners[0] if len(owners) == 1 else {}

registered = {
    ns["metadata"]["name"]: ns["metadata"].get("annotations", {}).get("misokube.com/vcluster")
    for ns in objects("namespaces")
}
controllers = {
    (obj["kind"], obj["metadata"]["namespace"], obj["metadata"]["name"]): obj
    for obj in objects("controllers")
}
verified = {}
for pod in pods:
    metadata = pod["metadata"]
    if metadata.get("labels", {}).get("app") != "vcluster":
        continue
    namespace = metadata["namespace"]
    release = registered.get(namespace)
    if not release or metadata["labels"].get("release") != release:
        continue
    owner = owner_of(pod)
    controller = controllers.get((owner.get("kind"), namespace, owner.get("name")))
    native = False
    if controller and controller["metadata"]["uid"] == owner.get("uid") and owner.get("apiVersion") == "apps/v1":
        if owner["kind"] == "StatefulSet":
            native = owner["name"] == release
        elif owner["kind"] == "ReplicaSet":
            parent = owner_of(controller)
            deployment = controllers.get(("Deployment", namespace, release))
            native = deployment is not None and parent.get("kind") == "Deployment" and parent.get("name") == release and parent.get("uid") == deployment["metadata"]["uid"]
    if not native or pod["spec"].get("serviceAccountName") != f"vc-{release}":
        sys.exit(f"Unverified Pod {namespace}/{metadata['name']} matches the registered vCluster API selector")
    ip = pod.get("status", {}).get("podIP")
    if ip:
        verified[(namespace, metadata["name"])] = (metadata["uid"], str(ipaddress.IPv4Address(ip)))

for slice_ in objects("endpoint-slices"):
    metadata = slice_["metadata"]
    namespace = metadata["namespace"]
    release = registered.get(namespace)
    if not release or metadata.get("labels", {}).get("kubernetes.io/service-name") != release:
        continue
    for endpoint in slice_.get("endpoints") or []:
        conditions = endpoint.get("conditions", {})
        if conditions.get("ready") is False and conditions.get("serving") is not True:
            continue
        target = endpoint.get("targetRef") or {}
        expected = verified.get((namespace, target.get("name")))
        addresses = endpoint.get("addresses")
        ports = slice_.get("ports") or []
        if (not expected or target.get("uid") != expected[0] or target.get("kind") != "Pod" or
                target.get("namespace") != namespace or
                slice_.get("addressType") != "IPv4" or addresses != [expected[1]] or
                not ports or any(port.get("protocol", "TCP") != "TCP" or port.get("port") != 8443 for port in ports)):
            sys.exit(f"EndpointSlice {namespace}/{metadata['name']} has an unverified ready vCluster API backend")

print(f"Cluster API preflight passed for {len(nodes)} Linux amd64 nodes, Pod CIDR {cluster} and kube-proxy mode {actual}")
PY
