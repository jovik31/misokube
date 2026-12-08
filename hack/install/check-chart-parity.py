#!/usr/bin/env python3
"""Compare a production installer render with the packaged Helm chart."""

import argparse
import json
from difflib import unified_diff
from pathlib import Path
import re

import yaml


ENDPOINTS = "tenant-api-endpoints"
INSTALLER_ENDPOINTS = re.compile(r"tenant-api-endpoints-[a-z0-9]{10}")
ENDPOINTS_CHECKSUM = "misokube.com/tenant-api-endpoints-sha256"


def index_resources(path, *, helm):
    objects = {}
    for obj in yaml.safe_load_all(path.read_text()):
        if obj is None:
            continue
        kind = obj["kind"]
        metadata = obj["metadata"]
        name = metadata["name"]
        if (kind, name) in (("Namespace", "misokube-system"), ("Tenant", "default")):
            if helm:
                raise ValueError(f"Helm must leave bootstrap resource {kind}/{name} in place")
            continue
        if kind == "ConfigMap" and INSTALLER_ENDPOINTS.fullmatch(name):
            metadata["name"] = name = ENDPOINTS
        if kind == "Deployment" and name == "tenant-api":
            pod = obj["spec"]["template"]
            if helm:
                annotations = pod["metadata"]["annotations"]
                if not re.fullmatch(r"[a-f0-9]{64}", annotations.pop(ENDPOINTS_CHECKSUM, "")):
                    raise ValueError("Helm must restart the Tenant API when endpoints change")
                if not annotations:
                    del pod["metadata"]["annotations"]
            for container in pod["spec"]["containers"]:
                for env in container.get("env", []):
                    ref = env.get("valueFrom", {}).get("configMapKeyRef", {})
                    if INSTALLER_ENDPOINTS.fullmatch(ref.get("name", "")):
                        ref["name"] = ENDPOINTS
        key = (obj["apiVersion"], kind, metadata.get("namespace", ""), name)
        if key in objects:
            raise ValueError(f"duplicate resource {key}")
        objects[key] = obj
    return [objects[key] for key in sorted(objects)]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("installer", type=Path)
    parser.add_argument("helm", type=Path)
    args = parser.parse_args()
    installer = index_resources(args.installer, helm=False)
    helm = index_resources(args.helm, helm=True)
    if not installer or installer != helm:
        left = json.dumps(installer, indent=2, sort_keys=True).splitlines(keepends=True)
        right = json.dumps(helm, indent=2, sort_keys=True).splitlines(keepends=True)
        print("".join(unified_diff(left, right, fromfile="installer", tofile="helm")), end="")
        raise SystemExit("The installer and Helm manifests differ")
    print(f"Verified parity for {len(helm)} resources")


if __name__ == "__main__":
    main()
