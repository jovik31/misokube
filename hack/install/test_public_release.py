"""Offline tests for the public Docker Hub handoff. No registry or Docker access."""
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import public_release as release


COMMIT = "a" * 40
METADATA = {"name": "misokube", "namespace": "jovik31", "is_private": False}
IDS = {name: f"sha256:{i:064x}" for i, name in enumerate(release.dockerhub.COMPONENTS, 1)}


class PublicRelease(unittest.TestCase):
    def test_require_manual_dispatch_on_main(self):
        for event, ref in [("push", "main"), ("workflow_dispatch", "feature")]:
            with patch("sys.argv", ["public_release.py", "publish"]), \
                    patch.dict(os.environ, GITHUB_REPOSITORY=release.REPOSITORY, GITHUB_EVENT_NAME=event,
                            GITHUB_REF=f"refs/heads/{ref}"), self.assertRaisesRegex(SystemExit, "manual run"):
                release.main()

    def test_stage_rejects_unrelated_digest(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(release, "docker") as docker:
            path = Path(tmp)
            (path / "daemon.ref").write_text(f"localhost:5005/misokube/cni@{IDS['daemon']}")
            with self.assertRaisesRegex(ValueError, "Unexpected rehearsal reference"):
                release.stage(path, path / "candidate")
            docker.assert_not_called()

    def test_refuse_missing_credentials_or_wrong_visibility(self):
        with patch.object(release, "docker") as docker, patch.object(release.dockerhub, "request") as request:
            with self.assertRaisesRegex(ValueError, "DOCKERHUB_TOKEN"):
                release.publish(IDS, COMMIT, "1-1", "")
            request.assert_not_called()
            for response in ({}, dict(METADATA, is_private=True), dict(METADATA, namespace="another"),
                             dict(METADATA, name="another")):
                request.return_value = response
                with self.assertRaisesRegex(RuntimeError, "public Docker Hub"):
                    release.publish(IDS, COMMIT, "1-1", "fixture")
            docker.assert_not_called()

    def test_verify_every_image_before_first_push(self):
        with patch.object(release, "docker") as docker, patch.object(release.dockerhub, "request", return_value=METADATA), \
                patch.object(release, "image_id", side_effect=IDS.values()):
            with self.assertRaisesRegex(RuntimeError, "tested on kind"):
                release.publish(dict(IDS, cni=IDS["daemon"]), COMMIT, "1-1", "fixture")
            docker.assert_not_called()

    def simulate(self, pulled):
        pushes, pulls = [], []

        def docker(*args):
            self.assertNotIn("fixture", " ".join(map(str, args)))
            if args[0] == "tag":
                self.assertIn(args[1], IDS.values())
                return
            config = Path(args[1]) / "config.json"
            if args[2] == "push":
                self.assertTrue(config.is_file())
                pushes.append(args[-1])
                return f"tag: digest: sha256:{len(pushes) + 10:064x} size: 123"
            self.assertEqual(args[2], "pull")
            self.assertFalse(config.exists())
            pulls.append(args[-1])

        with patch("builtins.print"), patch.object(release.dockerhub, "request", return_value=METADATA), \
                patch.object(release.dockerhub, "verify_pulls") as verify, \
                patch.object(release, "docker", side_effect=docker), \
                patch.object(release, "image_id", side_effect=[*IDS.values(), *pulled]):
            result = release.publish(IDS, COMMIT, "234-1", "fixture")
            verify.assert_called_once_with(result)
            self.assertEqual(pushes, [f"docker.io/{release.REPOSITORY}:{name}-{COMMIT}-234-1" for name in IDS])
            self.assertEqual(pulls, list(release.dockerhub.release_images(result).values()))
            return result

    def test_refuse_mismatched_pull(self):
        with self.assertRaisesRegex(RuntimeError, "differs"):
            self.simulate([IDS["cni"]])

    def test_helm_and_installer_use_identical_verified_digests(self):
        result = self.simulate(IDS.values())
        with tempfile.TemporaryDirectory() as tmp:
            output = Path(tmp) / "release"
            release.write_release(output, result)
            images = json.loads((output / "images.json").read_text())
            helm = json.loads((output / "images-values.json").read_text())["images"]
            self.assertEqual(images["source_commit"], COMMIT)
            for name, digest in images["digests"].items():
                key = "tenantAPI" if name == "tenant-api" else name
                self.assertEqual(helm[key], f"docker.io/{release.REPOSITORY}@{digest}")
            self.assertNotIn("fixture", json.dumps([images, helm]))


if __name__ == "__main__":
    unittest.main()
