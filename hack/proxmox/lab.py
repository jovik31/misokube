#!/usr/bin/env python3
"""Publish MisoKube, install on an existing Kubernetes lab, and test two vClusters."""
import argparse
import base64
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
import time

sys.dont_write_bytecode = True
HERE = Path(__file__).resolve().parent
INSTALL = HERE.parent / "install"
sys.path.insert(0, str(INSTALL))
import dockerhub  # noqa: E402 - shared with the standalone installer in the operator ZIP

ROOT = HERE.parents[1]
PLATFORM = "misokube-system"
PULL_SECRET = "misokube-dockerhub"
TENANTS = Path.home() / ".kube/misokube"
ADDONS = {
    "storage": ("https://raw.githubusercontent.com/rancher/local-path-provisioner/v0.0.32/deploy/local-path-storage.yaml",
                "1389a68e17a3035b7be0fdada9a9ecc7063cc2e5fee88fcbf9bfd87c0e30a38c"),
    "metrics": ("https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.8.0/components.yaml",
                "ff64d1a13b9ac3b0635f0dd985815fb44c23eed4706c04e5db1daadf6bc0a83b"),
}


def run(*cmd, capture=False, **kwargs):
    if capture:
        kwargs["stdout"] = subprocess.PIPE
    result = subprocess.run(cmd, check=True, text=True, **kwargs)
    return result.stdout.strip() if capture else None


def kubectl(args, *cmd, **kwargs):
    return run("kubectl", "--context", args.context, *cmd, **kwargs)


def get(args, *resource):
    return json.loads(kubectl(args, "get", *resource, "-o", "json", capture=True))


def lab_certificates(directory):
    """Keep the signing key on the operator machine. Reuse the same files on retries."""
    if directory.exists():
        return
    with tempfile.TemporaryDirectory(dir=directory.parent) as tmp:
        stage = Path(tmp) / "tls"
        stage.mkdir()
        key_args = ["-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes"]
        run("openssl", "req", "-x509", *key_args, "-days", "365", "-subj", "/CN=MisoKube VM lab CA",
            "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign,cRLSign",
            "-keyout", "ca.key", "-out", "ca.crt", cwd=stage)
        for service in ("misokube-webhook", "tenant-api"):
            dns = f"{service}.{PLATFORM}.svc"
            run("openssl", "req", "-new", *key_args, "-subj", f"/CN={dns}",
                "-keyout", f"{service}.key", "-out", "request.csr", cwd=stage)
            (stage / "extensions").write_text(
                f"subjectAltName=DNS:{dns},DNS:{dns}.cluster.local\nextendedKeyUsage=serverAuth\n")
            run("openssl", "x509", "-req", "-in", "request.csr", "-CA", "ca.crt", "-CAkey", "ca.key",
                "-CAcreateserial", "-days", "90", "-extfile", "extensions", "-out", f"{service}.crt", cwd=stage)
        (stage / "token").write_text(secrets.token_hex(32))
        stage.rename(directory)


def install_secrets(args, directory, pull_config):
    for name in ("misokube-webhook", "tenant-api"):
        run("openssl", "verify", "-CAfile", directory / "ca.crt", "-verify_hostname",
            f"{name}.{PLATFORM}.svc", directory / f"{name}.crt")

    def create(name, *options):
        if not kubectl(args, "-n", PLATFORM, "get", "secret", name, "--ignore-not-found", "-o", "name", capture=True):
            kubectl(args, "-n", PLATFORM, "create", "secret", "generic", name, *options)
    create("misokube-webhook-tls", f"--from-file=ca.crt={directory}/ca.crt",
           f"--from-file=tls.crt={directory}/misokube-webhook.crt", f"--from-file=tls.key={directory}/misokube-webhook.key")
    create("tenant-api-tls", "--type=kubernetes.io/tls", f"--from-file=tls.crt={directory}/tenant-api.crt",
           f"--from-file=tls.key={directory}/tenant-api.key")
    create("tenant-api-auth", f"--from-file=token={directory}/token")
    if pull_config is None:
        return
    # Server-side apply keeps registry credentials out of argv and last-applied annotations.
    secret = {"apiVersion": "v1", "kind": "Secret", "metadata": {"name": PULL_SECRET, "namespace": PLATFORM},
              "type": "kubernetes.io/dockerconfigjson",
              "data": {".dockerconfigjson": base64.b64encode(pull_config.encode()).decode()}}
    kubectl(args, "apply", "--server-side", "--field-manager=misokube-lab", "-f", "-", input=json.dumps(secret))


def addon_manifest(name, directory, args):
    folder = directory / name
    folder.mkdir()
    manifest = folder / "upstream.yaml"
    url, digest = ADDONS[name]
    run("curl", "-q", "--proto", "=https", "-fsSL", "--max-time", "90", "-o", manifest, url)
    if hashlib.sha256(manifest.read_bytes()).hexdigest() != digest:
        raise ValueError(f"{name} manifest failed SHA-256 verification")
    patches = []
    def patch(kind, target, changes):
        patches.append({"target": {"kind": kind, "name": target}, "patch": json.dumps(changes)})
    spec = "/spec/template/spec"
    if name == "storage":
        patch("StorageClass", "local-path", [
            {"op": "add", "path": "/metadata/annotations", "value": {"storageclass.kubernetes.io/is-default-class": "true"}}])
        # The controller needs the direct host API instead of the guarded Service VIP.
        patch("Deployment", "local-path-provisioner", [
            {"op": "add", "path": spec + "/containers/0/env/-", "value": {"name": key, "value": value}}
            for key, value in (("KUBERNETES_SERVICE_HOST", args.api_ip), ("KUBERNETES_SERVICE_PORT", "6443"),
                               ("KUBERNETES_SERVICE_PORT_HTTPS", "6443"))])
    else:
        verify = ("--kubelet-insecure-tls" if args.insecure_kubelet_tls else
                  "--kubelet-certificate-authority=/var/run/secrets/kubernetes.io/serviceaccount/ca.crt")
        patch("Deployment", "metrics-server", [
            {"op": "add", "path": spec + "/hostNetwork", "value": True},
            {"op": "replace", "path": spec + "/containers/0/args/1", "value": "--secure-port=4443"},
            {"op": "add", "path": spec + "/containers/0/args/-", "value": verify},
            {"op": "replace", "path": spec + "/containers/0/ports/0/containerPort", "value": 4443}])
    (folder / "kustomization.yaml").write_text(json.dumps({"resources": ["upstream.yaml"], "patches": patches}))
    return run("kubectl", "kustomize", folder, capture=True)


def missing_addons(args):
    classes = get(args, "storageclasses")["items"]
    default = [item for item in classes if any(
        item["metadata"].get("annotations", {}).get(key) == "true" for key in
        ("storageclass.kubernetes.io/is-default-class", "storageclass.beta.kubernetes.io/is-default-class"))]
    if len(default) > 1:
        raise ValueError("Select one default StorageClass before installation")
    missing = []
    if not default:
        if any(item["metadata"]["name"] == "local-path" for item in classes):
            raise ValueError("Review the existing local-path StorageClass and configure a default first")
        missing.append("storage")
    if not kubectl(args, "get", "apiservice", "v1beta1.metrics.k8s.io", "--ignore-not-found", "-o", "name", capture=True):
        missing.append("metrics")
    if missing and not args.lab_addons:
        raise ValueError(f"Missing {', '.join(missing)}. Supply the prerequisites or select --lab-addons.")
    return missing


def ready(node):
    return any(c["type"] == "Ready" and c["status"] == "True" for c in node["status"].get("conditions", []))


def worker(node):
    return "node-role.kubernetes.io/control-plane" not in node["metadata"].get("labels", {})


def eligible(node):
    labels = node["metadata"].get("labels", {})
    return (worker(node) and ready(node) and not node["spec"].get("unschedulable")
            and not node["metadata"].get("deletionTimestamp")
            and all(labels.get(f"misokube.com/{key}-ready") == "true" for key in ("vtep", "policy"))
            and not any(t["effect"] in ("NoSchedule", "NoExecute") for t in node["spec"].get("taints", [])))


def install(args, state):
    release = json.loads(args.images.read_text())
    os.environ["MISOKUBE_IMAGES_FILE"] = str(args.images.resolve())
    # Preserve the pin and manifest for the production gate before creating any resources.
    for key, ref in dockerhub.release_images(release).items():
        os.environ.setdefault(key, ref)
    os.environ.update(MISOKUBE_POD_CIDR=args.pod_cidr, VCLUSTER_HOST_API_IP=args.api_ip,
                      VCLUSTER_EXTERNAL_HOST=args.external_host,
                      MISOKUBE_IMAGE_PULL_SECRET="" if args.public else PULL_SECRET)
    print("Checking the existing Kubernetes host and rendering the pinned release", flush=True)
    run("bash", INSTALL / "production.sh", "render", stdout=subprocess.DEVNULL)
    run("bash", INSTALL / "preflight.sh", args.context, args.pod_cidr)
    nodes = get(args, "nodes")["items"]
    if sum(map(worker, nodes)) < 2 or all(map(worker, nodes)):
        raise ValueError("Need a labeled control plane and at least two workers")
    uid = kubectl(args, "get", "namespace", PLATFORM, "--ignore-not-found", "-o", "jsonpath={.metadata.uid}", capture=True)
    marker = state / "platform-uid"
    if uid:
        if not marker.is_file() or marker.read_text() != uid:
            raise ValueError("Existing misokube-system Namespace. Use demo for an installed platform. Refusing to take ownership.")
        if not (state / "tls").exists():
            raise ValueError("Lab certificate directory is missing. Restore the operator's original lab state.")
    elif marker.exists() or any(map(ready, nodes)):
        raise ValueError("Expected a fresh host with no primary CNI. Refusing to replace existing networking or reuse old credentials.")
    if kubectl(args, "-n", "default", "get", "daemonset", "daemon", "--ignore-not-found", "-o", "name", capture=True):
        raise ValueError("Review the existing default/daemon installation before continuing.")
    with tempfile.TemporaryDirectory() as tmp:
        addons = [addon_manifest(name, Path(tmp), args) for name in missing_addons(args)]
    print("Checking read access to all four Docker Hub digests", flush=True)
    if args.public:
        dockerhub.verify_pulls(release)
        config = None
    else:
        config = dockerhub.pull_config(release, args.pull_user, args.pull_token_file)
    state.mkdir(parents=True, exist_ok=True)
    if not uid:
        lab_certificates(state / "tls")
        uid = kubectl(args, "create", "-f", ROOT / "config/production/namespace.yaml",
                      "-o", "jsonpath={.metadata.uid}", capture=True)
        if not uid:
            raise RuntimeError("Could not verify the new platform Namespace")
        marker.write_text(uid)
    install_secrets(args, state / "tls", config)
    print(f"Installing MisoKube on {args.context}", flush=True)
    run("bash", INSTALL / "production.sh", "apply", args.context)
    kubectl(args, "-n", PLATFORM, "rollout", "status", "daemonset/daemon", "--timeout=300s")
    for manifest in addons:
        kubectl(args, "apply", "-f", "-", input=manifest)
    kubectl(args, "wait", "nodes", "--all", "--for=condition=Ready", "--timeout=240s")
    for component in ("orchestrator", "tenant-api"):
        kubectl(args, "-n", PLATFORM, "rollout", "status", f"deployment/{component}", "--timeout=240s")
    print(f"Platform credentials are under {state / 'tls'}. Keep this directory private.", flush=True)


def wait_for_workers(args):
    print("Waiting for worker policy readiness and node metrics", flush=True)
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        nodes = get(args, "nodes")["items"]
        workers = {n["metadata"]["name"] for n in nodes if eligible(n)}
        if len(workers) >= 2:
            try:
                metrics = json.loads(kubectl(args, "--request-timeout=10s", "get", "--raw",
                                             "/apis/metrics.k8s.io/v1beta1/nodes", capture=True))
                if workers <= {m["metadata"]["name"] for m in metrics["items"]}:
                    return len(workers)
            except subprocess.CalledProcessError:
                pass
        time.sleep(5)
    kubectl(args, "get", "nodes", "-L", "misokube.com/vtep-ready,misokube.com/policy-ready")
    raise RuntimeError("Need two eligible workers and metrics for all eligible workers. Check kubectl top nodes and Metrics Server logs.")


def demo(args, state, workers):
    env = os.environ.copy()
    for key, file in (("TENANT_API_CA", "ca.crt"), ("TENANT_API_TOKEN_FILE", "token")):
        if (state / "tls" / file).is_file():
            env[key] = str(state / "tls" / file)
    tenants = []
    new = []
    for name in (args.blue, args.red):
        config = TENANTS / f"{name}.yaml"
        receipt = state / f"{name}.config-sha256"
        if config.exists() or config.is_symlink():
            if not receipt.is_file() or receipt.read_text() != hashlib.sha256(config.read_bytes()).hexdigest():
                raise ValueError(f"Cannot associate {config} with this lab. Choose fresh --blue and --red names or use test-services.sh.")
            print(f"Reusing {name} from this lab", flush=True)
        else:
            new.append((name, config, receipt))
        tenants.extend((name, config))
    run("bash", HERE / "test-services.sh", "host", args.context)
    for name, config, receipt in new:
        provision = subprocess.run(["bash", HERE / "create-tenant.sh", "--context", args.context,
                                    "--tenant", name, "--workers", str(workers)], env=env)
        # Exit 3 preserves a valid config for retry after a NodePort failure.
        if provision.returncode in (0, 3) and config.is_file():
            state.mkdir(parents=True, exist_ok=True)
            receipt.write_text(hashlib.sha256(config.read_bytes()).hexdigest())
        provision.check_returncode()
    run("bash", HERE / "test-services.sh", "tenants", args.context, *tenants)
    for name in (args.blue, args.red):
        run("bash", HERE / "create-service.sh", "--tenant", name, *(["--cleanup"] if args.cleanup else []))
    print("PASS  Host, two vClusters, tenant isolation and both HTTP Services")


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    commands = parser.add_subparsers(dest="command", required=True)
    pub = commands.add_parser("publish", help="Build and push four private Docker Hub images", allow_abbrev=False)
    pub.add_argument("--repository", required=True, metavar="OWNER/REPO")
    pub.add_argument("--username", required=True, help="Docker Hub account with write access")
    pub.add_argument("--token-file", type=Path, help="Read/write token file. Default: hidden prompt")
    pub.add_argument("--output", type=Path, required=True, help="New digest JSON file for the operator")
    deploy = commands.add_parser("install", help="Install MisoKube as primary CNI, provision and test", allow_abbrev=False)
    test = commands.add_parser("demo", help="Provision and test on an existing MisoKube installation", allow_abbrev=False)
    for sub in (deploy, test):
        sub.add_argument("--context", required=True, help="Host admin context")
        sub.add_argument("--kubeconfig", type=Path, help="Host admin file. Defaults to kubectl configuration")
        sub.add_argument("--blue", default="blue", help="First tenant name")
        sub.add_argument("--red", default="red", help="Second tenant name")
        sub.add_argument("--cleanup", action="store_true", help="Remove demo Service Namespaces after testing. Keep vClusters.")
    deploy.add_argument("--images", type=Path, required=True, help="Digest JSON from the release or private publisher")
    access = deploy.add_mutually_exclusive_group(required=True)
    access.add_argument("--public", action="store_true", help="Verify anonymous Docker Hub access and omit pull credentials")
    access.add_argument("--pull-user", help="Docker Hub read-only account")
    deploy.add_argument("--pull-token-file", type=Path, help="Read-only token file. Default: hidden prompt")
    deploy.add_argument("--pod-cidr", required=True, help="Cluster-wide IPv4 Pod CIDR")
    deploy.add_argument("--api-ip", required=True, help="Host API IPv4 accessible on TCP 6443 from workers")
    deploy.add_argument("--external-host", required=True, help="Node IPv4 or DNS name for client access to HTTPS NodePorts")
    deploy.add_argument("--lab-addons", action="store_true", help="Install missing local storage and Metrics Server")
    deploy.add_argument("--insecure-kubelet-tls", action="store_true", help="Lab only. Skip kubelet TLS verification for new Metrics Server")
    deploy.add_argument("--skip-demo", action="store_true", help="Stop after platform readiness")
    args = parser.parse_args()
    if args.command == "publish":
        dockerhub.publish(args)
        return
    if not args.context.strip():
        parser.error("--context must name the host admin context")
    if args.command == "install" and args.public and args.pull_token_file:
        parser.error("--pull-token-file requires --pull-user")
    if args.command == "install" and args.insecure_kubelet_tls and not args.lab_addons:
        parser.error("--insecure-kubelet-tls requires --lab-addons")
    if args.blue == args.red or any(
        not re.fullmatch(r"[a-z0-9]([-a-z0-9]*[a-z0-9])?", t) or len(t) > 53 or
        t in ("default", "system") or t.startswith("kube-") for t in (args.blue, args.red)
    ):
        parser.error("Choose two distinct, non-reserved tenant names of up to 53 characters")
    if args.kubeconfig:
        if not args.kubeconfig.is_file() or ":" in str(args.kubeconfig):
            parser.error("--kubeconfig must be a single host admin file")
        os.environ["KUBECONFIG"] = str(args.kubeconfig.resolve())
    uid = get(args, "namespace", "kube-system")["metadata"]["uid"]
    if not re.fullmatch(r"[a-zA-Z0-9-]+", uid):
        raise ValueError("Cannot identify the host cluster")
    state = TENANTS / f".lab-{uid}"
    if args.command == "install":
        install(args, state)
    else:
        kubectl(args, "-n", PLATFORM, "get", "deployment/tenant-api", "deployment/orchestrator", "daemonset/daemon")
    workers = wait_for_workers(args)
    if args.command == "demo" or not args.skip_demo:
        demo(args, state, workers)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, http.client.HTTPException, subprocess.CalledProcessError) as error:
        sys.exit(f"Lab stopped: {error}")
