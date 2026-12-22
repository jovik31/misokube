"""Prepare a Helm OCI package offline from an independently pinned public release."""
import argparse
import json
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile

import yaml

import dockerhub
import public_release
import release_bundle as bundle


def template(chart, *values):
    return subprocess.check_output([
        "helm", "template", "misokube", chart, "--namespace", "misokube-system",
        "--include-crds", "--set-string", "network.clusterPodCIDR=10.244.0.0/16",
        "--set-string", "network.kubernetesAPIIPv4=192.0.2.10",
        "--set-string", "network.tenantKubeconfigHost=tenant.example.invalid", *values,
    ])


def package(release, pin, version, destination):
    if release.resolve() == destination.resolve():
        raise ValueError("Keep the original release and the OCI output separate")
    manifest = release / "images.json"
    raw = manifest.read_bytes()
    record = bundle.decode(raw)
    if not isinstance(record, dict) or record.get("repository") != public_release.REPOSITORY:
        raise ValueError("Expected the public MisoKube image repository")
    refs = dockerhub.release_images(record)
    data, revision = bundle.public_chart(manifest, raw, record, refs, pin)
    return prepare(data, revision, refs, version, destination)


def validate_version(version):
    # Never use the development version implicitly as a public tag.
    if not re.fullmatch(r"(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*)){2}(?:-rc\.[1-9]\d*)?", version, re.ASCII):
        raise ValueError("Expected X.Y.Z or X.Y.Z-rc.N")
    if len(version) > 128:
        raise ValueError("Chart version exceeds the OCI tag length limit")


def prepare(data, revision, refs, version, destination):
    """Same rendering checks for local registry rehearsals and verified releases."""
    validate_version(version)
    files = bundle.unpack_chart(data, revision)
    images = {name: refs[key] for name, key in bundle.COMPONENTS.items()}
    defaults = yaml.safe_load(files["values.yaml"])
    defaults["images"] = images
    files["values.yaml"] = yaml.safe_dump(defaults, sort_keys=False).encode()
    metadata = bundle.receipt(revision, files)
    files[bundle.METADATA] = (json.dumps(metadata, sort_keys=True) + "\n").encode()

    with tempfile.TemporaryDirectory() as work:
        root = Path(work)
        original = root / "original.tgz"
        original.write_bytes(data)
        chart = root / "misokube"
        # Only the fixed set of verified files is copied. Never package
        # site overrides, the operator's directory or an arbitrary symlink.
        for name, content in files.items():
            target = chart / name
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(content)
        info = subprocess.check_output(["helm", "show", "chart", original])
        if yaml.safe_load(info)["name"] != chart.name:
            raise ValueError("Unexpected chart name")
        (chart / "Chart.yaml").write_bytes(info)
        subprocess.run(["helm", "package", chart, "--version", version,
                        "--app-version", revision, "--destination", root],
                       check=True, stdout=subprocess.DEVNULL)
        output = root / f"misokube-{version}.tgz"
        pinned = root / "images-values.json"
        pinned.write_text(json.dumps({"images": images}))
        expected = template(original, "-f", pinned)
        actual = template(output)
        if expected != actual or any(ref.encode() not in actual for ref in images.values()):
            raise ValueError("OCI chart does not render the tested manifests and image pins")
        prepared = output.read_bytes()
        bundle.unpack_chart(prepared, revision)
        destination.mkdir(parents=True, exist_ok=True)
        path = destination / output.name
        with path.open("xb") as stream:
            stream.write(prepared)
        return path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--release", type=Path, required=True, help="Extracted public release directory")
    parser.add_argument("--pin", required=True, help="Trusted SHA-256 of SHA256SUMS")
    parser.add_argument("--version", required=True, help="New chart version")
    parser.add_argument("--output", type=Path, required=True, help="Separate package directory")
    args = parser.parse_args()
    print(package(args.release, args.pin, args.version, args.output))


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, tarfile.TarError, yaml.YAMLError, subprocess.CalledProcessError) as error:
        sys.exit(f"OCI packaging failed: {error}")
