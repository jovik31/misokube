"""Render the local runtime for a kind cluster created without kube-proxy."""

import argparse
import ipaddress
import os
from pathlib import Path
import subprocess
import sys

import yaml


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--preflight", action="store_true", help="check the host before installing platform resources")
    parser.add_argument("context")
    parser.add_argument("manifest", type=Path)
    args = parser.parse_args()
    if not args.context.startswith("kind-") or os.getenv("MISOKUBE_KUBE_PROXY_MODE") != "none":
        parser.error("Use a kind context and MISOKUBE_KUBE_PROXY_MODE=none")

    def limit(name, default, minimum, maximum, *, allow_disabled=False):
        value = os.getenv(name) or str(default)
        if allow_disabled and value == "0":
            return None
        if (not value.isascii() or not value.isdecimal() or value.startswith("0")
                or len(value) > len(str(maximum)) or not minimum <= int(value) <= maximum):
            disabled = "0 (disabled) or " if allow_disabled else ""
            parser.error(f"{name} must be {disabled}between {minimum} and {maximum}")
        return {"name": name, "value": value}

    flows = limit("MISOKUBE_SERVICE_TENANT_FLOW_LIMIT", 8192, 1, 65535)
    reservations = limit("MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT", 16384, int(flows["value"]), 131071)
    metrics = limit("MISOKUBE_SERVICE_METRICS_PORT", 0, 1024, 65535, allow_disabled=True)
    objects = list(yaml.safe_load_all(args.manifest.read_text()))
    containers = {container["name"]: container for obj in objects
                  if obj and obj["kind"] in ("DaemonSet", "Deployment")
                  for container in obj["spec"]["template"]["spec"]["containers"]}
    daemon = containers["daemon"]["env"]
    if args.preflight:
        cidr = next(env["value"] for env in daemon if env["name"] == "CLUSTER_POD_CIDR")
        preflight = Path(__file__).resolve().parents[1] / "install" / "preflight.sh"
        subprocess.run(["bash", preflight, args.context, cidr], stdout=sys.stderr, check=True)
    # The kind API server publishes a single IPv4 endpoint before CNI startup.
    endpoint = subprocess.check_output([
        "kubectl", "--context", args.context, "-n", "default", "get", "endpointslice", "kubernetes",
        "-o", 'jsonpath={.endpoints[0].addresses[0]}{" "}{.ports[0].port}',
    ], text=True).split()
    if len(endpoint) != 2:
        parser.error("Expected a kind API server IPv4 address and port")
    address, port = endpoint
    try:
        ip = ipaddress.IPv4Address(address)
    except ipaddress.AddressValueError as error:
        parser.error(str(error))
    if ip.is_loopback or ip.is_link_local or ip.is_multicast or ip.is_unspecified or ip.is_reserved:
        parser.error("Expected the kind API server IPv4 address")
    if not port.isascii() or not port.isdecimal() or not 0 < int(port) <= 65535:
        parser.error("Expected the kind API server port")
    if args.preflight:
        return
    for name in ("daemon", "orchestrator"):
        containers[name]["env"].extend([
            {"name": "KUBERNETES_SERVICE_HOST", "value": address},
            {"name": "KUBERNETES_SERVICE_PORT", "value": port},
        ])
    daemon.extend([{"name": "MISOKUBE_KUBE_PROXY_MODE", "value": "none"}, flows, reservations])
    if metrics:
        daemon.append(metrics)
    for probe, failures in (("startupProbe", 36), ("livenessProbe", 3)):
        containers["daemon"][probe] = {
            "exec": {"command": ["/daemon", "--check-live"]}, "periodSeconds": 5, "timeoutSeconds": 2,
            "failureThreshold": failures, "terminationGracePeriodSeconds": 2,
        }
    yaml.safe_dump_all(objects, sys.stdout, sort_keys=False)


if __name__ == "__main__":
    main()
