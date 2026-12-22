"""Verify a production rollout from a namespace-scoped kubectl JSON list."""
import json
import os
import re
import subprocess
import sys
import tarfile
from contextlib import redirect_stdout
from io import StringIO
from pathlib import Path
from tempfile import TemporaryDirectory

import release_bundle

CONTROLLERS = {"daemon": "DaemonSet", "orchestrator": "Deployment", "tenant-api": "Deployment"}
PIN = re.compile(r"[a-zA-Z0-9._:/-]+@(sha256:[a-f0-9]{64})")


def expected_images():
    # Reuse the installer's checks for incomplete pins, conflicts, private
    # image files and public release checksums. Render mode never builds a chart.
    inputs = (*release_bundle.COMPONENTS.values(), "MISOKUBE_IMAGES_FILE",
              "MISOKUBE_RELEASE_SHA256", "MISOKUBE_HELM_CHART")
    if not any(key in os.environ for key in inputs):
        return None
    settings = StringIO()
    with TemporaryDirectory() as work, redirect_stdout(settings):
        release_bundle.stage(Path(work), "render")
    values = dict(line.split("=", 1) for line in settings.getvalue().splitlines())
    return {("tenant-api" if name == "tenantAPI" else name): values[key]
            for name, key in release_bundle.COMPONENTS.items()}


def one(items, name, where):
    matches = [item for item in items if item["name"] == name]
    if len(matches) != 1:
        raise ValueError(f"{where} requires exactly one {name} entry")
    return matches[0]


def owner(obj):
    refs = [ref for ref in obj["metadata"].get("ownerReferences", []) if ref.get("controller") is True]
    if len(refs) != 1:
        return None
    return refs[0]["kind"], refs[0]["uid"]


def containers(app, spec):
    yield app, app, "containers", "containerStatuses"
    if app == "daemon":
        yield "cni", "install-cni-plugin", "initContainers", "initContainerStatuses"
        # Older installations used a separate configuration installer.
        if any(c["name"] == "install-cni-config" for c in spec.get("initContainers", [])):
            yield "cni", "install-cni-config", "initContainers", "initContainerStatuses"


def verify_pod(pod, app, required, images):
    name = pod["metadata"]["name"]
    spec, status = pod["spec"], pod["status"]
    if status.get("phase") != "Running" or pod["metadata"].get("deletionTimestamp"):
        raise ValueError(f"Pod {name} is not stably running")
    if list(containers(app, spec)) != required:
        raise ValueError(f"Pod {name} has unexpected CNI installers")
    for component, container, field, statuses in required:
        where = f"Pod {name} container {container}"
        if one(spec.get(field, []), container, name)["image"] != images[component]:
            raise ValueError(f"{where} differs from its controller image")
        runtime = one(status.get(statuses, []), container, f"{name} {statuses}")
        if field == "initContainers":
            if runtime["state"].get("terminated", {}).get("exitCode") != 0:
                raise ValueError(f"{where} did not complete successfully")
        elif runtime.get("ready") is not True or runtime["state"].get("running") is None:
            raise ValueError(f"{where} is not running and ready")
        # ContainerStatus.image may be a config ID. Only accept the exact
        # pinned digest from imageID, including pullable URI representations.
        image_id = runtime.get("imageID", "")
        digest = images[component].split("@")[1]
        if not re.fullmatch(r"(?:[a-z0-9.-]+://)?(?:[a-zA-Z0-9._:/-]+@)?" + digest, image_id):
            raise ValueError(f"{where} imageID does not establish the pinned digest {digest}")


def verify(items, expected):
    images, required, desired = {}, {}, {}
    deployments, owners = {}, {}
    for app, kind in CONTROLLERS.items():
        matches = [o for o in items if o["kind"] == kind and o["metadata"]["name"] == app]
        if len(matches) != 1 or matches[0]["metadata"].get("deletionTimestamp"):
            raise ValueError(f"Expected a single active {kind}/{app}")
        controller = matches[0]
        uid = controller["metadata"]["uid"]
        spec = controller["spec"]["template"]["spec"]
        required[app] = list(containers(app, spec))
        for component, name, field, _ in required[app]:
            image = one(spec.get(field, []), name, app)["image"]
            if not PIN.fullmatch(image) or images.setdefault(component, image) != image:
                raise ValueError(f"{app} requires a consistent SHA-256 pin for {component}")
            if expected is not None and image != expected[component]:
                raise ValueError(f"{app} template differs from the supplied image for {component}")
        if kind == "DaemonSet":
            desired[app] = controller["status"]["desiredNumberScheduled"]
            owners[kind, uid] = app
        else:
            desired[app] = controller["spec"]["replicas"]
            deployments[kind, uid] = app
    if len({image.split("@")[1] for image in images.values()}) != 4:
        raise ValueError("Expected four distinct MisoKube image digests")

    # Bind Pods to the current controllers by UID, including the intermediate
    # ReplicaSet. Labels alone cannot prove that the correct Pods were checked.
    for obj in items:
        if obj["kind"] == "ReplicaSet":
            app = deployments.get(owner(obj))
            if app:
                owners["ReplicaSet", obj["metadata"]["uid"]] = app
    seen = {app: set() for app in CONTROLLERS}
    for pod in items:
        if pod["kind"] != "Pod":
            continue
        app = owners.get(owner(pod))
        label = pod["metadata"].get("labels", {}).get("app")
        if not app and label not in CONTROLLERS:
            continue
        if app != label:
            raise ValueError(f"Pod {pod['metadata']['name']} has an unexpected controller or app label")
        verify_pod(pod, app, required[app], images)
        key = pod["spec"]["nodeName"] if app == "daemon" else pod["metadata"]["uid"]
        if not key or key in seen[app]:
            raise ValueError(f"Duplicate or missing placement for {app}")
        seen[app].add(key)
    for app, count in desired.items():
        if count < 1 or len(seen[app]) != count:
            raise ValueError(f"Expected {count} {app} Pods, checked {len(seen[app])}")
    return desired


if __name__ == "__main__":
    try:
        expected = expected_images()
        counts = verify(json.load(sys.stdin)["items"], expected)
        if expected is None:
            print("Controller consistency only. No independent release pins supplied.")
        else:
            print("Controller templates match the supplied release pins.")
        print(f"Verified running image IDs for {counts['daemon']} agents and CNI installers, "
              f"{counts['orchestrator']} orchestrators and {counts['tenant-api']} Tenant API Pods.")
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError, subprocess.CalledProcessError) as error:
        sys.exit(f"Image verification failed. {error}")
