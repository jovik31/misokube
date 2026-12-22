"""Stage one installation from local sources or a pinned public bundle."""
import hashlib
import io
import json
import os
import re
import subprocess
import sys
import tarfile
from pathlib import Path

import dockerhub

ROOT = Path(__file__).resolve().parents[2]
INSTALL = ROOT / "hack/install"
INSTALLERS = ("production.sh", "preflight.sh", "dockerhub.py", "release_bundle.py")
BOOTSTRAP = {
    "files/namespace.yaml": "config/production/namespace.yaml",
    "crds/misokube.com_tenants.yaml": "config/crd/bases/misokube.com_tenants.yaml",
    "files/default-tenant.yaml": "tenant-api/tenant-api/deploy/default-tenant.yaml",
}
MANIFESTS = {
    **BOOTSTRAP,
    "files/platform-admission.yaml": "config/admission/platform.yaml",
    "files/runtime.yaml": "config/cluster/local_daemon.yaml",
    "files/vcluster-namespace.yaml": "config/admission/vcluster-namespace.yaml",
    "files/vcluster-services.yaml": "config/admission/vcluster-services.yaml",
    "files/daemon-role.yaml": "config/rbac/daemon/role.yaml",
    "files/orchestrator-role.yaml": "config/rbac/orchestrator/role.yaml",
    "files/tenant-api-rbac.yaml": "tenant-api/tenant-api/deploy/rbac.yaml",
    "files/tenant-api-deployment.yaml": "tenant-api/tenant-api/deploy/deployment.yaml",
    "files/tenant-api-service.yaml": "tenant-api/tenant-api/deploy/service.yaml",
}
CHART_FILES = {"templates/endpoints.yaml", "templates/platform.yaml", "templates/bootstrap.yaml", "templates/NOTES.txt",
               "templates/_network.tpl", "values.yaml", "values.schema.json", "README.md"}
METADATA = "files/release.json"
COMPONENTS = {"daemon": "MISOKUBE_DAEMON_IMAGE", "orchestrator": "MISOKUBE_ORCHESTRATOR_IMAGE",
              "cni": "MISOKUBE_CNI_IMAGE", "tenantAPI": "MISOKUBE_TENANT_API_IMAGE"}


def digest(data):
    return hashlib.sha256(data).hexdigest()


def unique_keys(items):
    result = dict(items)
    if len(result) != len(items):
        raise ValueError("Duplicate JSON key")
    return result


def decode(data):
    return json.loads(data, object_pairs_hook=unique_keys)


def source_revision():
    revision = os.environ.get("MISOKUBE_SOURCE_COMMIT") or None
    # A release rehearsal also packages a git archive outside the checkout.
    # Never infer the revision of an unrelated parent directory.
    if (ROOT / ".git").exists():
        head = subprocess.check_output(["git", "-C", ROOT, "rev-parse", "HEAD"], text=True).strip()
        if revision is not None and revision != head:
            raise ValueError("MISOKUBE_SOURCE_COMMIT conflicts with the installer checkout")
        revision = head
    if revision is not None and not re.fullmatch("[0-9a-f]{40}", revision):
        raise ValueError("Expected a full source commit")
    return revision


def receipt(revision, files):
    return {"source_commit": revision,
            "installer": {name: digest((INSTALL / name).read_bytes()) for name in INSTALLERS},
            "files": {name: digest(data) for name, data in files.items()}}


def package(chart):
    files = {name: (ROOT / path).read_bytes() for name, path in MANIFESTS.items()}
    for name in CHART_FILES:
        files[name] = (ROOT / "charts/misokube" / name).read_bytes()
    # Helm rewrites Chart.yaml. The outer release manifest covers the whole .tgz.
    (chart / METADATA).write_text(json.dumps(receipt(source_revision(), files), sort_keys=True) + "\n")
    for name, data in files.items():
        (chart / name).write_bytes(data)


def unpack_chart(data, revision):
    # Only read fixed, regular members. Never let a tar entry select an output path.
    expected = set(MANIFESTS) | CHART_FILES | {METADATA, "Chart.yaml"}
    files = {}
    remaining = 8 * 1024 * 1024
    with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as archive:
        for member in archive:
            name = member.name.removeprefix("misokube/")
            if (not member.name.startswith("misokube/") or name not in expected or
                    name in files or not member.isfile() or not 0 <= member.size <= remaining):
                raise ValueError("Unexpected chart member")
            files[name] = archive.extractfile(member).read()
            remaining -= member.size
    if set(files) != expected:
        raise ValueError("Incomplete MisoKube chart. Rebuild the package from a matching release")
    del files["Chart.yaml"]
    metadata = decode(files.pop(METADATA))
    commit = metadata.get("source_commit") if isinstance(metadata, dict) else None
    if revision and commit != revision:
        raise ValueError("Chart source commit conflicts with release")
    if commit and source_revision() not in (None, commit):
        raise ValueError("Chart source commit conflicts with checkout")
    if metadata != receipt(commit, files):
        raise ValueError("Chart contents or installer scripts differ from the packaged revision")
    for name, path in BOOTSTRAP.items():
        if files[name] != (ROOT / path).read_bytes():
            raise ValueError(f"Bootstrap manifest {name} differs from the installer checkout")
    return files


def public_chart(path, manifest, release, images, pin):
    # The operator obtains the pin independently of the downloaded archive.
    if path.name != "images.json" or not re.fullmatch(r"[a-f0-9]{64}", pin):
        raise ValueError("A public release requires images.json and the trusted MISOKUBE_RELEASE_SHA256 pin")
    checksums = (path.parent / "SHA256SUMS").read_bytes()
    if digest(checksums) != pin:
        raise ValueError("Release SHA256SUMS does not match MISOKUBE_RELEASE_SHA256")
    hashes = {}
    for line in checksums.decode("ascii").splitlines():
        match = re.fullmatch(r"([a-f0-9]{64}) [ *](?:\./)?([a-zA-Z0-9._+-]+)", line)
        if not match or match[2] in hashes:
            raise ValueError("Malformed or duplicate release checksum")
        hashes[match[2]] = match[1]
    names = {"images.json", "images-values.json", "source-commit"}
    charts = set(hashes) - names
    if not names.issubset(hashes) or len(charts) != 1:
        raise ValueError("Expected three release files and exactly one chart in SHA256SUMS")
    chart, = charts
    if not re.fullmatch(r"misokube-[A-Za-z0-9._+-]+\.tgz", chart):
        raise ValueError("Invalid release chart name")
    payloads = {name: manifest if name == "images.json" else (path.parent / name).read_bytes() for name in hashes}
    for name, data in payloads.items():
        if digest(data) != hashes[name]:
            raise ValueError(f"Release checksum mismatch for {name}")
    revision = payloads["source-commit"].decode("ascii").strip()
    if not re.fullmatch("[0-9a-f]{40}", revision) or release.get("source_commit") != revision:
        raise ValueError("Image source commit conflicts with release")
    expected = {"images": {name: images[key] for name, key in COMPONENTS.items()}}
    if decode(payloads["images-values.json"]) != expected:
        raise ValueError("Helm image references conflict with images.json")
    return payloads[chart], revision


def stage(directory, mode):
    chart = os.environ.get("MISOKUBE_HELM_CHART")
    manifest = os.environ.get("MISOKUBE_IMAGES_FILE")
    pin = os.environ.get("MISOKUBE_RELEASE_SHA256", "")
    images = {}
    data = revision = None
    # A release archive must not silently take the loose local chart path.
    if not manifest and chart and (Path(chart).parent / "images-values.json").is_file():
        manifest = str(Path(chart).parent / "images.json")
        if not pin:
            raise ValueError("A bundled chart requires the trusted MISOKUBE_RELEASE_SHA256 pin")
    if manifest:
        path = Path(manifest)
        raw = path.read_bytes()
        release = decode(raw)
        images = dockerhub.release_images(release)
        if pin or "source_commit" in release or "tags" in release or release["repository"] == "jovik31/misokube":
            data, revision = public_chart(path, raw, release, images, pin)
    elif pin:
        raise ValueError("MISOKUBE_RELEASE_SHA256 requires MISOKUBE_IMAGES_FILE")
    for key, value in images.items():
        if os.environ.get(key) and os.environ[key] != value:
            raise ValueError(f"{key} conflicts with MISOKUBE_IMAGES_FILE")
    if not images and mode != "bootstrap":
        for key in COMPONENTS.values():
            value = os.environ.get(key, "")
            if not re.fullmatch(r"[a-zA-Z0-9._:/-]+@sha256:[a-f0-9]{64}", value):
                raise ValueError(f"{key} must specify an image by SHA-256 digest")
            images[key] = value
        if len({value.split("@")[1] for value in images.values()}) != len(COMPONENTS):
            raise ValueError("Expected four distinct MisoKube image digests")
    if chart:
        package_path = Path(chart)
        if not package_path.is_file() or package_path.suffix != ".tgz":
            raise ValueError("MISOKUBE_HELM_CHART must point to a readable local chart package (.tgz)")
        supplied = package_path.read_bytes()
        if data is not None and data != supplied:
            raise ValueError("MISOKUBE_HELM_CHART conflicts with the verified release")
        data = supplied
    if data is None and mode in ("render-helm", "install-helm"):
        build = directory / "package"
        subprocess.run(["bash", INSTALL / "package-chart.sh", build], stdout=sys.stderr, check=True)
        built, = build.glob("misokube-*.tgz")
        data = built.read_bytes()
    if data is not None:
        files = unpack_chart(data, revision)
        (directory / "release.tgz").write_bytes(data)
    else:
        selected = BOOTSTRAP if mode == "bootstrap" else MANIFESTS
        files = {name: (ROOT / path).read_bytes() for name, path in selected.items()}
    for name in MANIFESTS.keys() & files.keys():
        (directory / Path(name).name).write_bytes(files[name])
    for key, value in images.items():
        print(f"{key}={value}")


if __name__ == "__main__":
    try:
        if len(sys.argv) == 3 and sys.argv[1] == "package":
            package(Path(sys.argv[2]))
        elif len(sys.argv) == 4 and sys.argv[1] == "stage":
            stage(Path(sys.argv[2]), sys.argv[3])
        else:
            sys.exit("Usage: release_bundle.py package CHART_DIR | stage STAGING_DIR MODE")
    except (OSError, ValueError, tarfile.TarError, subprocess.CalledProcessError) as error:
        sys.exit(f"Invalid installation inputs. {error}")
