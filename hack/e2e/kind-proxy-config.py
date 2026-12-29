"""Render a new kind cluster profile with the requested kube-proxy mode."""

import argparse
import os
from pathlib import Path
import sys

import yaml


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("profile", type=Path)
    args = parser.parse_args()
    mode = os.environ.get("MISOKUBE_KUBE_PROXY_MODE") or "nftables"
    if mode not in ("iptables", "nftables", "none"):
        parser.error("MISOKUBE_KUBE_PROXY_MODE must be iptables, nftables or none")
    try:
        profile = yaml.safe_load(args.profile.read_text())
    except (OSError, yaml.YAMLError) as error:
        parser.error(str(error))
    if not isinstance(profile, dict) or profile.get("kind") != "Cluster":
        parser.error("expected a kind Cluster profile")
    networking = profile.setdefault("networking", {})
    if not isinstance(networking, dict):
        parser.error("expected a networking mapping")
    networking["kubeProxyMode"] = mode
    yaml.safe_dump(profile, sys.stdout, sort_keys=False)


if __name__ == "__main__":
    main()
