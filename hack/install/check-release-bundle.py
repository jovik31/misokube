"""Offline publication fixture. Cluster access is replaced by a bootstrap recorder."""
import io
import json
import os
import shutil
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

import yaml

import package_oci
import public_release
import release_bundle as bundle

RECORDER = """#!/usr/bin/env bash
set -eu
echo "$*" >> "$CAPTURE/requests"
while (( $# )); do
    if [[ "$1" == -f ]]; then
        shift
        # The source tree is only consulted during verification.
        [[ $1 != "$SOURCE/"* ]]
        cp "$1" "$CAPTURE/"
    fi
    shift
done
"""


def repack(original, changed, replacement):
    result = io.BytesIO()
    with tarfile.open(fileobj=io.BytesIO(original), mode="r:gz") as src, \
            tarfile.open(fileobj=result, mode="w:gz") as dst:
        for member in src:
            data = src.extractfile(member).read()
            if member.name == "misokube/" + changed:
                data = replacement
                member.size = len(data)
            dst.addfile(member, io.BytesIO(data))
    return result.getvalue()


def check_automatic_bootstrap(rendered):
    resources = [doc for doc in yaml.safe_load_all(rendered) if doc]
    if b"PRIVATE KEY" in rendered or any(obj["kind"] == "Secret" for obj in resources):
        raise RuntimeError("The chart must keep credentials outside Helm history")
    default = next(obj for obj in resources if obj["kind"] == "Tenant" and obj["metadata"]["name"] == "default")
    if default["metadata"]["annotations"].get("helm.sh/resource-policy") != "keep":
        raise RuntimeError("Default Tenant must survive release removal")
    for action, hook in (("setup", "pre-install,pre-upgrade"), ("test", "test")):
        objects = [obj for obj in resources if obj["metadata"]["name"] == f"misokube-helm-{action}"]
        pod = next(obj for obj in objects if obj["kind"] == "Pod")
        spec = pod["spec"]
        if (pod["metadata"]["annotations"]["helm.sh/hook"] != hook or not spec["hostNetwork"]
                or not spec["containers"][0]["securityContext"]["runAsNonRoot"]):
            raise RuntimeError(f"Incorrect bootstrap hook for {action}")
        if action == "test":
            for obj in objects:
                for rule in obj.get("rules", []):
                    if set(rule["verbs"]) - {"get", "list"} or {"secrets", "*"} & set(rule["resources"]):
                        raise RuntimeError("Helm test requires read-only checks without Secret access")


def check(chart, work):
    # Simulate the operator's source archive. Only bootstrap and installer
    # files are present, so a direct render must use the packaged manifests.
    source = work / "source"
    scripts = source / "hack/install"
    scripts.mkdir(parents=True)
    for name in bundle.INSTALLERS:
        shutil.copyfile(bundle.INSTALL / name, scripts / name)
    for path in bundle.BOOTSTRAP.values():
        (source / path).parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(bundle.ROOT / path, source / path)
    recorder = work / "kubectl"
    recorder.write_text(RECORDER)
    recorder.chmod(0o700)

    package = chart.read_bytes()
    with tarfile.open(chart) as archive:
        metadata = json.load(archive.extractfile("misokube/" + bundle.METADATA))
    # An unversioned local build can still exercise the public gate without
    # ever publishing a fixture revision in the actual chart artifact.
    if metadata["source_commit"] is None:
        metadata["source_commit"] = "1" * 40
        package = repack(package, bundle.METADATA, json.dumps(metadata).encode())
    commit = metadata["source_commit"]
    release = {
        "repository": public_release.REPOSITORY,
        "source_commit": commit,
        "digests": {name: f"sha256:{i:064x}" for i, name in enumerate(bundle.dockerhub.COMPONENTS, 1)},
    }
    refs = bundle.dockerhub.release_images(release)
    values = {"images": {name: refs[key] for name, key in bundle.COMPONENTS.items()}}
    original = {"source-commit": f"{commit}\n".encode(), "images.json": json.dumps(release).encode(),
                "images-values.json": json.dumps(values).encode(), chart.name: package}
    manifest = work / "images.json"
    sums = work / "SHA256SUMS"
    requests = work / "requests"

    def stage(files):
        lines = []
        for name, data in files.items():
            (work / name).write_bytes(data)
            label = "./" + name if name == chart.name else name
            lines.append(f"{bundle.digest(data)}  {label}\n")
        sums.write_text("".join(lines))
        return bundle.digest(sums.read_bytes())

    def run(mode, *, expect=None, **options):
        env = dict(os.environ, MISOKUBE_IMAGES_FILE=str(manifest), CAPTURE=str(work), SOURCE=str(source),
                   MISOKUBE_POD_CIDR="10.244.0.0/16", VCLUSTER_HOST_API_IP="10.80.1.10",
                   VCLUSTER_EXTERNAL_HOST="vclusters.example.invalid")
        for key in (*bundle.COMPONENTS.values(), "MISOKUBE_SOURCE_COMMIT", "MISOKUBE_HELM_CHART",
                    "MISOKUBE_IMAGE_PULL_SECRET"):
            env.pop(key, None)
        env["MISOKUBE_RELEASE_SHA256"] = bundle.digest(sums.read_bytes())
        env.update(options)
        args = ["bash", scripts / "production.sh", mode]
        if mode not in ("render", "render-helm"):
            env["PATH"] = str(work) + os.pathsep + env["PATH"]
            args.append("offline")
        requests.unlink(missing_ok=True)
        result = subprocess.run(args, env=env, text=True, capture_output=True, check=False)
        if expect is not None:
            if not result.returncode or expect not in result.stderr or requests.exists():
                raise RuntimeError(f"{mode} expected rejection before cluster access ({expect}): {result.stderr}")
        elif result.returncode:
            raise RuntimeError(f"{mode} failed: {result.stderr}")
        return result.stdout

    pin = stage(original)
    with tempfile.TemporaryDirectory() as output:
        target = Path(output)
        version = "0.2.0-rc.1"

        def pack(**changes):
            args = dict(release=work, pin=pin, version=version, destination=target)
            return package_oci.package(**(args | changes))

        for invalid in (dict(pin="0" * 64), dict(version="latest"), dict(destination=work)):
            try:
                pack(**invalid)
            except ValueError:
                continue
            raise RuntimeError(f"Unexpected OCI package for {invalid}")
        if any(target.iterdir()):
            raise RuntimeError("Failed OCI validation left a package behind")
        artifact = pack()
        if artifact.name != f"misokube-{version}.tgz":
            raise RuntimeError("Unexpected OCI chart version")
        rendered = package_oci.template(artifact)
        check_automatic_bootstrap(rendered)
        if rendered != package_oci.template(work / chart.name, "-f", work / "images-values.json"):
            raise RuntimeError("OCI chart needs external image values")
        try:
            pack()
        except FileExistsError:
            pass
        else:
            raise RuntimeError("OCI packaging overwrote a release")
        print("Verified OCI chart defaults, manifest parity and rejection of unsafe release inputs")

    for mode in ("render", "render-helm"):
        output = run(mode)
        if any(output.count(ref) != 1 for ref in refs.values()):
            raise RuntimeError(f"{mode} omitted a released image")
    run("bootstrap", MISOKUBE_HELM_CHART=str(work / chart.name))
    if requests.read_text().count(" apply ") != 2:
        raise RuntimeError("Expected Namespace and CRD, followed by default Tenant")
    for name, path in bundle.BOOTSTRAP.items():
        if (work / Path(name).name).read_bytes() != (bundle.ROOT / path).read_bytes():
            raise RuntimeError(f"Incorrect bootstrap file {name}")

    for mode in ("bootstrap", "apply", "install-helm"):
        run(mode, expect="conflicts", MISOKUBE_CNI_IMAGE=refs["MISOKUBE_DAEMON_IMAGE"])
        run(mode, expect="trusted", MISOKUBE_RELEASE_SHA256="")
        run(mode, expect="does not match", MISOKUBE_RELEASE_SHA256="0" * 64)
    manifest.write_bytes(original["images.json"] + b"\n")
    run("install-helm", expect="checksum mismatch")
    values["images"]["cni"] = refs["MISOKUBE_DAEMON_IMAGE"]
    stage({**original, "images-values.json": json.dumps(values).encode()})
    run("apply", expect="does not match", MISOKUBE_RELEASE_SHA256=pin)
    run("install-helm", expect="references conflict")
    bad_revision = "1" * 40 if commit != "1" * 40 else "2" * 40
    stage({**original, "source-commit": bad_revision.encode(),
           "images.json": json.dumps(dict(release, source_commit=bad_revision)).encode()})
    run("install-helm", expect="Chart source commit")
    stage(original)
    for name, path in bundle.BOOTSTRAP.items():
        changed = (source / path).read_bytes() + b"# different revision\n"
        (source / path).write_bytes(changed)
        run("install-helm", expect="Bootstrap manifest")
        shutil.copyfile(bundle.ROOT / path, source / path)
        alternate = work / "alternate.tgz"
        alternate.write_bytes(repack(package, name, changed))
        run("bootstrap", expect="conflicts", MISOKUBE_HELM_CHART=str(alternate))
        stage({**original, chart.name: alternate.read_bytes()})
        run("install-helm", expect="differ from the packaged revision")
        stage(original)
    with (scripts / "preflight.sh").open("a") as script:
        script.write("# installer drift\n")
    run("apply", expect="differ from the packaged revision")
    print("Verified staged bootstrap, pinned release, source archive and rejection before cluster access")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory:
        check(Path(sys.argv[1]), Path(directory))
