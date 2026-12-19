"""Promote the four kind-tested images from a manual main workflow, without rebuilding."""
import base64
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile

import dockerhub


REPOSITORY = "jovik31/misokube"
OWNER, PROJECT = REPOSITORY.split("/")


def docker(*args):
    return subprocess.run(["docker", *args], check=True, stdout=subprocess.PIPE, text=True).stdout.strip()


def image_id(ref):
    result = docker("image", "inspect", "--format", "{{.Id}} {{.Os}}/{{.Architecture}}", ref)
    if not re.fullmatch(r"sha256:[0-9a-f]{64} linux/amd64", result):
        raise ValueError(f"Expected a single linux/amd64 image for {ref}")
    return result.split()[0]


def candidate(name):
    return f"localhost/misokube/{name}:candidate"


def stage(rehearsal, directory):
    directory.mkdir()
    tested = {}
    for name in dockerhub.COMPONENTS:
        ref = (rehearsal / f"{name}.ref").read_text().strip()
        if not re.fullmatch(rf"localhost:5005/misokube/{name}@sha256:[a-f0-9]{{64}}", ref):
            raise ValueError(f"Unexpected rehearsal reference for {name}")
        tested[name] = image_id(ref)
        docker("tag", tested[name], candidate(name))
    docker("image", "save", "--output", directory / "images.tar", *(candidate(name) for name in tested))
    (directory / "tested.json").write_text(json.dumps(tested))
    chart, = rehearsal.glob("misokube-*.tgz")
    shutil.copy(chart, directory)
    shutil.copy(rehearsal / "source-commit", directory)


def publish(tested, commit, run, token):
    if not re.fullmatch(r"[a-f0-9]{40}", commit) or not re.fullmatch(r"[0-9]+-[0-9]+", run):
        raise ValueError("Invalid source revision or run ID")
    if not token or any(char.isspace() for char in token):
        raise ValueError("Configure DOCKERHUB_TOKEN in the dockerhub-public environment")
    metadata = dockerhub.request("hub.docker.com", f"/v2/namespaces/{OWNER}/repositories/{PROJECT}")
    if (metadata.get("namespace"), metadata.get("name")) != (OWNER, PROJECT) or metadata.get("is_private") is not False:
        raise RuntimeError(f"Cannot confirm public Docker Hub repository {REPOSITORY}")
    local = {name: image_id(candidate(name)) for name in dockerhub.COMPONENTS}
    if local != tested or len(set(local.values())) != len(local):
        raise RuntimeError("The four loaded images must match the distinct images tested on kind")

    tags = {name: f"{name}-{commit}-{run}" for name in local}
    digests = {}
    with tempfile.TemporaryDirectory() as config:
        auth = base64.b64encode(f"{OWNER}:{token}".encode()).decode()
        (Path(config) / "config.json").write_text(dockerhub.docker_config(auth))
        for name, tag in tags.items():
            ref = f"docker.io/{REPOSITORY}:{tag}"
            docker("tag", local[name], ref)
            print(f"Publishing {ref}", flush=True)
            result = docker("--config", config, "push", ref)
            matches = re.findall(r"\bdigest: (sha256:[a-f0-9]{64})\b", result)
            if len(matches) != 1:
                raise RuntimeError(f"Could not identify the pushed digest for {ref}")
            digests[name] = matches[0]

    release = {"repository": REPOSITORY, "source_commit": commit, "tags": tags, "digests": digests}
    dockerhub.verify_pulls(release)
    with tempfile.TemporaryDirectory() as anonymous:
        for name, digest in digests.items():
            ref = f"docker.io/{REPOSITORY}@{digest}"
            docker("--config", anonymous, "pull", "--platform", "linux/amd64", ref)
            if image_id(ref) != local[name]:
                raise RuntimeError(f"Pulled {name} differs from the image tested on kind")
    return release


def write_release(directory, release):
    refs = dockerhub.release_images(release)
    values = {"images": {
        "daemon": refs["MISOKUBE_DAEMON_IMAGE"],
        "orchestrator": refs["MISOKUBE_ORCHESTRATOR_IMAGE"],
        "cni": refs["MISOKUBE_CNI_IMAGE"],
        "tenantAPI": refs["MISOKUBE_TENANT_API_IMAGE"],
    }}
    directory.mkdir()
    for filename, payload in (("images.json", release), ("images-values.json", values)):
        (directory / filename).write_text(json.dumps(payload, indent=2) + "\n")


def main():
    token = os.environ.pop("DOCKERHUB_TOKEN", "")
    if sys.argv[1:] not in (["stage"], ["publish"]):
        sys.exit("Usage: public_release.py stage | publish")
    if (os.getenv("GITHUB_REPOSITORY"), os.getenv("GITHUB_REF"), os.getenv("GITHUB_EVENT_NAME")) != (
            REPOSITORY, "refs/heads/main", "workflow_dispatch"):
        sys.exit("Public promotion requires a manual run on main")
    source = Path(os.environ["RUNNER_TEMP"]) / "candidate"
    if sys.argv[1] == "stage":
        stage(source.parent / "misokube-rehearsal", source)
        return
    commit = os.environ["GITHUB_SHA"]
    if (source / "source-commit").read_text().strip() != commit:
        sys.exit("The rehearsal used a different commit")
    tested = json.loads((source / "tested.json").read_text())
    run = f"{os.environ['GITHUB_RUN_ID']}-{os.environ['GITHUB_RUN_ATTEMPT']}"
    release = publish(tested, commit, run, token)
    write_release(source.parent / "release", release)


if __name__ == "__main__":
    main()
