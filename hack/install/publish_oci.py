"""Publish a verified, image-pinned Helm chart from the protected release job."""
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

import dockerhub
import package_oci
import public_release

HOST = "registry-1.docker.io"
CHART = f"oci://{HOST}/{public_release.REPOSITORY}"


def resolve(version):
    package_oci.validate_version(version)
    repo = public_release.REPOSITORY
    auth = dockerhub.request("auth.docker.io", f"/token?service=registry.docker.io&scope=repository:{repo}:pull")
    return dockerhub.request(HOST, f"/v2/{repo}/manifests/{version}", head=True, allow_missing=True,
                             authorization="Bearer " + auth["token"])


def helm(env, *args, password=None):
    return subprocess.run(["helm", *args], env=env, input=password, text=True, stdout=subprocess.PIPE,
                          stderr=subprocess.STDOUT, check=True, timeout=120).stdout


def isolated_env(directory):
    return dict(os.environ, DOCKER_CONFIG=directory, HELM_REGISTRY_CONFIG=str(Path(directory) / "registry.json"))


def verify_pull(chart, digest):
    with tempfile.TemporaryDirectory() as anonymous:
        destination = Path(anonymous) / "download"
        destination.mkdir()
        helm(isolated_env(anonymous), "pull", f"{CHART}@{digest}", "--destination", str(destination))
        # Helm can name the archive after the digest instead of the version.
        archives = list(destination.glob("*.tgz"))
        if len(archives) != 1 or archives[0].is_symlink() or not archives[0].is_file():
            raise RuntimeError(f"Expected one regular .tgz archive from anonymous pull of {CHART}@{digest}")
        if archives[0].read_bytes() != chart.read_bytes():
            raise RuntimeError("Public OCI chart differs from the tested package")


def publish(chart, version, token):
    if not token or any(char.isspace() for char in token):
        raise ValueError("Missing or invalid Docker Hub credential")
    if chart.name != f"misokube-{version}.tgz" or not chart.is_file():
        raise ValueError("Unexpected OCI chart path")
    if resolve(version) is not None:
        raise ValueError(f"Refusing to overwrite an existing chart version {version}")
    with tempfile.TemporaryDirectory() as config:
        env = isolated_env(config)
        helm(env, "registry", "login", HOST, "--username", public_release.OWNER, "--password-stdin",
             password=token + "\n")
        output = helm(env, "push", str(chart), f"oci://{HOST}/{public_release.OWNER}")
    match = re.findall(r"^Digest: (sha256:[a-f0-9]{64})$", output, re.MULTILINE)
    if len(match) != 1 or resolve(version) != match[0]:
        raise RuntimeError("Published chart digest differs from the anonymous version lookup")
    digest = match[0]
    verify_pull(chart, digest)
    return digest


def main():
    public_release.require_dispatch()
    token = os.environ.pop("DOCKERHUB_TOKEN", "")
    version = os.environ["CHART_VERSION"]
    package_oci.validate_version(version)
    runner = Path(os.environ["RUNNER_TEMP"])
    release = runner / "release"
    if (release / "source-commit").read_text().strip() != os.environ["GITHUB_SHA"]:
        raise ValueError("Bundle revision differs from this workflow")
    chart = package_oci.package(release, os.environ["RELEASE_PIN"], version, runner / "oci")
    digest = publish(chart, version, token)
    with open(os.environ["GITHUB_OUTPUT"], "a") as outputs:
        print(f"digest={digest}", file=outputs)
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        print(f"Verified anonymous chart pull for {version} at `{CHART}@{digest}`", file=summary)


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        sys.exit(f"Chart publication failed: {error}")
