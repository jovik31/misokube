"""Validate Docker Hub release references and verify anonymous pull access."""
import http.client
import json
from pathlib import Path
import re
import sys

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


def request(host, path, *, authorization=None, head=False, allow_missing=False):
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
        method = "HEAD" if head else "GET"
        client.request(method, path, headers=headers)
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


def docker_config(auth):
    return json.dumps({"auths": {REGISTRY: {"auth": auth}}})


def verify_pulls(release):
    release_images(release)
    repo = release["repository"]
    result = request("auth.docker.io", f"/token?service=registry.docker.io&scope=repository:{repo}:pull")
    for digest in release["digests"].values():
        actual = request("registry-1.docker.io", f"/v2/{repo}/manifests/{digest}",
                         authorization="Bearer " + result["token"], head=True)
        if actual != digest:
            raise RuntimeError(f"Docker Hub did not confirm {repo}@{digest}")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("Usage: dockerhub.py IMAGES_JSON")
    try:
        images = release_images(json.loads(Path(sys.argv[1]).read_text()))
    except (OSError, ValueError) as error:
        sys.exit(f"Invalid release file. {error}")
    for key, image in images.items():
        print(f"{key}={image}")
