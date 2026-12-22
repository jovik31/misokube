"""Offline tests of rollout images, runtime evidence and the pre-probe gate."""
import json
import os
import subprocess
import tempfile
import unittest
from copy import deepcopy
from pathlib import Path
from unittest.mock import patch

import verify_images

NAMES = ("daemon", "cni", "orchestrator", "tenant-api")
DIGESTS = {name: f"sha256:{index:064x}" for index, name in enumerate(NAMES, 1)}
IMAGES = {key: f"docker.io/example/misokube@{digest}" for key, digest in DIGESTS.items()}
VARIABLES = {f"MISOKUBE_{key.upper().replace('-', '_')}_IMAGE": value for key, value in IMAGES.items()}


def managed(kind, name, parent=None):
    metadata = {"name": name, "uid": name + "-uid"}
    if parent:
        metadata["ownerReferences"] = [{"controller": True, "kind": parent["kind"],
                                        "uid": parent["metadata"]["uid"]}]
    return {"kind": kind, "metadata": metadata}


def rollout():
    objects = {}
    for app, count in (("daemon", 2), ("orchestrator", 2), ("tenant-api", 1)):
        spec = {"containers": [{"name": app, "image": IMAGES[app]}]}
        status = {"phase": "Running", "containerStatuses": [
            {"name": app, "imageID": IMAGES[app], "image": "sha256:" + "f" * 64,
             "state": {"running": {}}, "ready": True}]}
        if app == "daemon":
            parent = controller = managed("DaemonSet", app)
            controller["status"] = {"desiredNumberScheduled": count}
            spec["initContainers"] = [{"name": "install-cni-plugin", "image": IMAGES["cni"]}]
            status["initContainerStatuses"] = [
                {"name": "install-cni-plugin", "imageID": IMAGES["cni"], "state": {"terminated": {"exitCode": 0}}}]
        else:
            controller = managed("Deployment", app)
            parent = objects[app + "-rs"] = managed("ReplicaSet", app + "-rs", controller)
        controller["spec"] = {"template": {"spec": spec}}
        if app != "daemon":
            controller["spec"]["replicas"] = count
        objects[app] = controller
        for index in range(count):
            name = f"{app}-{index}"
            pod = objects[name] = managed("Pod", name, parent)
            pod["metadata"]["labels"] = {"app": app}
            pod["spec"] = dict(deepcopy(spec), nodeName=f"worker-{index}")
            pod["status"] = deepcopy(status)
    return objects


class ImageVerification(unittest.TestCase):
    def test_supply_pins_or_report_consistency_only(self):
        manifest = {"repository": "example/misokube", "digests": DIGESTS}
        with tempfile.TemporaryDirectory() as work, patch.dict(os.environ, {}, clear=True):
            self.assertIsNone(verify_images.expected_images())
            os.environ.update(VARIABLES)
            self.assertEqual(verify_images.expected_images(), IMAGES)
            del os.environ["MISOKUBE_CNI_IMAGE"]
            with self.assertRaisesRegex(ValueError, "MISOKUBE_CNI_IMAGE"):
                verify_images.expected_images()
            path = Path(work) / "images.json"
            path.write_text(json.dumps(manifest))
            os.environ["MISOKUBE_IMAGES_FILE"] = str(path)
            self.assertEqual(verify_images.expected_images(), IMAGES)
            os.environ["MISOKUBE_DAEMON_IMAGE"] = IMAGES["tenant-api"]
            with self.assertRaisesRegex(ValueError, "conflicts"):
                verify_images.expected_images()
            os.environ.clear()
            os.environ["MISOKUBE_IMAGES_FILE"] = str(path)
            self.assertEqual(verify_images.expected_images(), IMAGES)
            path.write_text(json.dumps(dict(manifest, repository="jovik31/misokube")))
            with self.assertRaisesRegex(ValueError, "MISOKUBE_RELEASE_SHA256"):
                verify_images.expected_images()

    def test_controller_pins_and_runtime_id_formats(self):
        objects = rollout()
        objects["daemon-0"]["status"]["containerStatuses"][0]["imageID"] = "docker-pullable://" + IMAGES["daemon"]
        objects["tenant-api-0"]["status"]["containerStatuses"][0]["imageID"] = DIGESTS["tenant-api"]
        for pins in (None, IMAGES):
            self.assertEqual(verify_images.verify(objects.values(), pins),
                             {"daemon": 2, "orchestrator": 2, "tenant-api": 1})
        with self.assertRaisesRegex(ValueError, "supplied image"):
            verify_images.verify(objects.values(), dict(IMAGES, daemon="other@" + DIGESTS["daemon"]))
        objects["orchestrator"]["spec"]["template"]["spec"]["containers"][0]["image"] = "example/app:latest"
        with self.assertRaisesRegex(ValueError, "SHA-256"):
            verify_images.verify(objects.values(), None)

    def test_every_runtime_id_including_cni(self):
        for pod, field in (("daemon-1", "containerStatuses"), ("daemon-1", "initContainerStatuses"),
                           ("orchestrator-1", "containerStatuses"), ("tenant-api-0", "containerStatuses")):
            for value in ("", "example/app:latest", "sha256:" + "a" * 64, IMAGES["cni"] + "-suffix"):
                with self.subTest(pod=pod, field=field, value=value):
                    objects = rollout()
                    objects[pod]["status"][field][0]["imageID"] = value
                    with self.assertRaisesRegex(ValueError, "imageID"):
                        verify_images.verify(objects.values(), IMAGES)

    def test_incomplete_or_unowned_rollouts(self):
        for scenario in ("missing Pod", "duplicate node", "unowned replica", "stale Pod", "unready",
                         "missing installer", "failed installer", "missing status", "unexpected Pod image"):
            with self.subTest(scenario=scenario):
                objects = rollout()
                pod = objects["daemon-1"]
                if scenario == "missing Pod":
                    del objects["orchestrator-0"]
                elif scenario == "duplicate node":
                    pod["spec"]["nodeName"] = "worker-0"
                elif scenario == "unowned replica":
                    objects["orchestrator-rs"]["metadata"]["ownerReferences"][0]["uid"] = "unrelated"
                elif scenario == "stale Pod":
                    pod["metadata"]["deletionTimestamp"] = "2026-01-01T00:00:00Z"
                elif scenario == "unready":
                    pod["status"]["containerStatuses"][0]["ready"] = False
                elif scenario == "missing installer":
                    del pod["spec"]["initContainers"]
                elif scenario == "failed installer":
                    pod["status"]["initContainerStatuses"][0]["state"]["terminated"]["exitCode"] = 1
                elif scenario == "missing status":
                    del pod["status"]["initContainerStatuses"]
                elif scenario == "unexpected Pod image":
                    pod["spec"]["containers"][0]["image"] = IMAGES["cni"]
                with self.assertRaises(ValueError):
                    verify_images.verify(objects.values(), IMAGES)

    def test_script_stops_before_creating_probe(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            kubectl = root / "kubectl"
            kubectl.write_text("""#!/bin/sh
echo "$*" >> "$CAPTURE/requests"
case " $* " in
    *" rollout status "*) exit 0 ;;
    *" get "*) cat "$CAPTURE/list.json" ;;
    *) exit 99 ;;
esac
""")
            kubectl.chmod(0o700)
            objects = rollout()
            objects["daemon-1"]["status"]["initContainerStatuses"][0]["imageID"] = IMAGES["daemon"]
            (root / "list.json").write_text(json.dumps({"items": list(objects.values())}))
            env = dict(VARIABLES, CAPTURE=work, PATH=work + os.pathsep + os.environ["PATH"])
            result = subprocess.run(["bash", Path(__file__).with_name("verify-production.sh"), "fixture"],
                                    text=True, capture_output=True, env=env, check=False)
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn("install-cni-plugin imageID", result.stderr)
            for request in (root / "requests").read_text().splitlines():
                self.assertRegex(request, r"--context fixture .* (get|rollout status) ")


if __name__ == "__main__":
    unittest.main()
