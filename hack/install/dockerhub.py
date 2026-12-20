"""Validate Docker Hub releases, verify pull access and publish private lab builds."""
import base64
import getpass
import http.client
import json
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[2]
COMPONENTS = ("daemon", "orchestrator", "cni", "tenant-api")
REGISTRY = "https://index.docker.io/v1/"


def repository_name(value):
    if not isinstance(value, str) or not re.fullmatch(r"[a-z0-9][a-z0-9_-]*/[a-z0-9][a-z0-9._-]*", value):
        raise ValueError("Use a Docker Hub repository in the form owner/repository")
    return value


def release_images(release):
    if not isinstance(release, dict):
        raise ValueError("Expected a MisoKube release object")
    repo = repository_name(release.get("repository"))
    digests = release.get("digests")
    if not isinstance(digests, dict) or set(digests) != set(COMPONENTS) or any(
        not isinstance(digest, str) or not re.fullmatch(r"sha256:[a-f0-9]{64}", digest) for digest in digests.values()
    ) or len(set(digests.values())) != len(COMPONENTS):
        raise ValueError("Expected four distinct MisoKube image digests")
    return {"MISOKUBE_" + name.upper().replace("-", "_") + "_IMAGE":
            f"docker.io/{repo}@{digests[name]}" for name in COMPONENTS}


def request(host, path, *, authorization=None, data=None, head=False, allow_missing=False):
    # Never follow redirects with credentials or print the response body on failure.
    client = http.client.HTTPSConnection(host, timeout=30)
    headers = {"Content-Type": "application/json"}
    if authorization:
        headers["Authorization"] = authorization
    if head:
        headers["Accept"] = ", ".join((
            "application/vnd.docker.distribution.manifest.v2+json",
            "application/vnd.docker.distribution.manifest.list.v2+json",
            "application/vnd.oci.image.manifest.v1+json",
            "application/vnd.oci.image.index.v1+json",
        ))
    try:
        method = "POST" if data else "HEAD" if head else "GET"
        client.request(method, path, json.dumps(data) if data else None, headers)
        response = client.getresponse()
        if head and allow_missing and response.status == 404:
            return None
        if response.status != 200:
            raise RuntimeError(f"Docker Hub {method} {host}{path} returned HTTP {response.status}. Check repository and token access.")
        if not head:
            return json.load(response)
        digest = response.getheader("Docker-Content-Digest")
        if not re.fullmatch(r"sha256:[a-f0-9]{64}", digest or ""):
            raise RuntimeError(f"Docker Hub did not return a valid digest for {path}")
        return digest
    finally:
        client.close()


def credentials(username, token_file, purpose):
    if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_-]*", username):
        raise ValueError("Supply the Docker Hub account name")
    if token_file:
        token = token_file.read_text().strip()
    elif sys.stdin.isatty():
        token = getpass.getpass(f"Docker Hub {purpose} token for {username}: ")
    else:
        raise ValueError("Use a private token file when running without a terminal")
    if not token or any(char.isspace() for char in token):
        raise ValueError("Expected one non-empty Docker Hub token")
    auth = base64.b64encode(f"{username}:{token}".encode()).decode()
    return token, auth


def docker_config(auth):
    return json.dumps({"auths": {REGISTRY: {"auth": auth}}})


def check_private(repo, username, token):
    login = request("hub.docker.com", "/v2/auth/token", data={"identifier": username, "secret": token})
    owner, name = repo.split("/")
    metadata = request("hub.docker.com", f"/v2/namespaces/{owner}/repositories/{name}",
                       authorization="Bearer " + login["access_token"])
    if metadata.get("is_private") is not True:
        raise RuntimeError(f"Refusing to publish. Create {repo} as a private Docker Hub repository first.")


def publish(args):
    repo = repository_name(args.repository)
    if not (ROOT / "Dockerfile").is_file() or not (ROOT / "tenant-api/tenant-api/deploy/Dockerfile").is_file():
        raise ValueError("Publishing needs the full lab ZIP or the repository checkout. Use install in the operator ZIP.")
    if args.output.exists() or args.output.is_symlink():
        raise ValueError(f"{args.output} already exists. Choose a new --output.")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    subprocess.run(["docker", "buildx", "version"], check=True)
    token, auth = credentials(args.username, args.token_file, "read/write")
    check_private(repo, args.username, token)
    tag = secrets.token_hex(8)
    release = {"repository": repo, "digests": {}}
    with tempfile.TemporaryDirectory() as tmp:
        config = Path(tmp)
        (config / "config.json").write_text(docker_config(auth))
        for name in COMPONENTS:
            ref = f"docker.io/{repo}:{name}-{tag}"
            print(f"Building and pushing {ref}", flush=True)
            meta = config / f"{name}.json"
            build = ["docker", "--config", config, "buildx", "build", "--platform", "linux/amd64",
                     "--push", "--metadata-file", meta, "--tag", ref]
            if name == "tenant-api":
                context = ROOT / "tenant-api/tenant-api"
                build.extend(["-f", context / "deploy/Dockerfile", context])
            else:
                build.extend(["--build-arg", f"BINARY={name}", ROOT])
            subprocess.run(build, check=True)
            release["digests"][name] = json.loads(meta.read_text())["containerimage.digest"]
    release_images(release)
    with args.output.open("x") as stream:
        json.dump(release, stream, indent=2)
        stream.write("\n")
    print(f"Published all four images. Transfer {args.output} to the cluster operator.")


def verify_pulls(release, authorization=None):
    release_images(release)
    repo = release["repository"]
    result = request("auth.docker.io", f"/token?service=registry.docker.io&scope=repository:{repo}:pull",
                     authorization=authorization)
    for digest in release["digests"].values():
        actual = request("registry-1.docker.io", f"/v2/{repo}/manifests/{digest}",
                         authorization="Bearer " + result["token"], head=True)
        if actual != digest:
            raise RuntimeError(f"Docker Hub did not confirm {repo}@{digest}")


def pull_config(release, username, token_file):
    _, auth = credentials(username, token_file, "read-only")
    verify_pulls(release, "Basic " + auth)
    return docker_config(auth)


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("Usage: dockerhub.py IMAGES_JSON")
    try:
        images = release_images(json.loads(Path(sys.argv[1]).read_text()))
    except (OSError, ValueError) as error:
        sys.exit(f"Invalid release file. {error}")
    for key, image in images.items():
        print(f"{key}={image}")
