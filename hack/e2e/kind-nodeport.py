"""Check the provisioned vCluster API from the release runner outside kind."""

import base64
import http.client
import ipaddress
import json
import os
from pathlib import Path
import ssl
import subprocess
import sys
import time

NAMESPACE_PATH = "/api/v1/namespaces/kube-system"


def kubectl(*args):
    # Capture both streams privately. Even errors from config parsing or the
    # virtual API must never be copied into release logs or archived evidence.
    result = subprocess.run(["kubectl", *args], capture_output=True, check=True, timeout=15,
                            env={**os.environ, "NO_PROXY": "*", "no_proxy": "*"})
    return json.loads(result.stdout)


def nodeport(context, tenant):
    if not context.startswith("kind-"):
        raise ValueError("expected a disposable kind context")
    node = kubectl("--context", context, "get", "node", context[5:] + "-worker", "-o", "json")
    # The release cluster is IPv4 only. Reject an ambiguous primary IP.
    address, = [ipaddress.IPv4Address(item["address"]) for item in node["status"]["addresses"]
                if item["type"] == "InternalIP"]
    if address.is_loopback or address.is_unspecified or address.is_multicast or address.is_link_local:
        raise ValueError("invalid worker address")
    service = kubectl("--context", context, "-n", "misokube-" + tenant, "get", "service", tenant, "-o", "json")
    spec = service["spec"]
    if spec["type"] != "NodePort" or spec["selector"] != {"app": "vcluster", "release": tenant}:
        raise ValueError("unexpected vCluster Service")
    port, = [p["nodePort"] for p in spec["ports"]
             if p["name"] == "https" and p["protocol"] == "TCP" and p["port"] == 443]
    if not 0 < port <= 65535:
        raise ValueError("invalid HTTPS NodePort")
    return str(address), port


def verify_config(config, address, endpoint):
    cluster = config["clusters"][0]["cluster"]
    user = config["users"][0]["user"]
    if (cluster["server"] != endpoint or cluster.get("insecure-skip-tls-verify") or
            cluster.get("proxy-url") or cluster.get("certificate-authority") or
            cluster.get("tls-server-name") not in (None, "", address)):
        raise ValueError("kubeconfig must verify the worker IP directly")
    if (not (user.get("token") or (user.get("client-certificate-data") and user.get("client-key-data"))) or
            user.keys() - {"token", "client-certificate-data", "client-key-data"}):
        raise ValueError("expected self-contained virtual API credentials")
    # Use only the virtual cluster's CA and no client credential for the
    # negative control. TLS must succeed before a 401/403 counts as denial.
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    tls.load_verify_locations(cadata=base64.b64decode(cluster["certificate-authority-data"], validate=True).decode("ascii"))
    return tls


def check(context, tenant, stage, mode):
    if mode not in ("iptables", "nftables", "none"):
        raise ValueError("unknown kube-proxy mode")
    address, port = nodeport(context, tenant)
    endpoint = f"https://{address}:{port}"
    result = json.loads((stage / f"{tenant}.json").read_text())
    if (result["tenant"], result["namespace"], result["endpoint"]) != (tenant, "misokube-" + tenant, endpoint):
        raise ValueError("provisioned endpoint differs from the host Service")
    path = stage / f"{tenant}.kubeconfig"
    with path.open("x") as output:
        output.write(result["kubeconfig"])
    client = ("--kubeconfig", str(path))
    config = kubectl(*client, "config", "view", "--minify", "--raw", "-o", "json")
    tls = verify_config(config, address, endpoint)

    # A ready EndpointSlice can precede local Service programming.
    for attempt in range(12):
        try:
            namespace = kubectl(*client, "--request-timeout=3s", "get", "--raw=" + NAMESPACE_PATH)
            break
        except subprocess.CalledProcessError:
            if attempt == 11:
                raise
            time.sleep(2)
    if namespace["kind"] != "Namespace" or namespace["metadata"]["name"] != "kube-system":
        raise ValueError("unexpected authenticated response")

    connection = http.client.HTTPSConnection(address, port, context=tls, timeout=5)
    try:
        connection.request("GET", NAMESPACE_PATH)
        status = connection.getresponse().status
    finally:
        connection.close()
    if status not in (401, 403):
        raise ValueError("unexpected anonymous read response")
    return {"tenant": tenant, "proxy_mode": mode, "target": "worker-primary-ipv4",
            "https_nodeport_verified": True, "authenticated_read": True, "anonymous_status": status}


if __name__ == "__main__":
    os.umask(0o077)
    try:
        print(json.dumps(check(sys.argv[1], sys.argv[2], Path(sys.argv[3]), os.environ["MISOKUBE_KUBE_PROXY_MODE"])))
    except (OSError, ValueError, IndexError, KeyError, TypeError, subprocess.SubprocessError, http.client.HTTPException) as error:
        # Sensitive inputs and command output can be embedded in error messages.
        raise SystemExit(f"External vCluster NodePort check failed ({type(error).__name__})") from None
