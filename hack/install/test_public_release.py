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
DIGESTS = {name: f"sha256:{i:064x}" for i, name in enumerate(IDS, 11)}
TAGS = {name: f"{name}-{value[7:]}" for name, value in IDS.items()}


class PublicRelease(unittest.TestCase):
    def setUp(self):
        self.existing = {}
        self.pushed = []
        self.pulled = []
        self.ids = IDS.copy()
        self.remote_ids = IDS.copy()
        for obj, func, impl in [(release, "docker", self.docker), (release.dockerhub, "request", self.request)]:
            mock = patch.object(obj, func, side_effect=impl)
            mock.start()
            self.addCleanup(mock.stop)

    def request(self, host, path, **kwargs):
        if host == "hub.docker.com":
            return METADATA
        if host == "auth.docker.io":
            return {"token": "anonymous"}
        self.assertEqual(host, "registry-1.docker.io")
        self.assertTrue(kwargs["head"])
        self.assertEqual(kwargs["authorization"], "Bearer anonymous")
        ref = path.rsplit("/", 1)[1]
        if ref in DIGESTS.values():
            return ref
        self.assertTrue(kwargs["allow_missing"])
        name = next(name for name, tag in TAGS.items() if tag == ref)
        return self.existing.get(name)

    def docker(self, *args):
        self.assertNotIn("fixture", " ".join(map(str, args)))
        ref = args[-1]
        if args[:2] == ("image", "inspect"):
            if ref.startswith("localhost/"):
                name = next(key for key in IDS if ref == release.candidate(key, COMMIT))
                image = self.ids[name]
            else:
                name = next(key for key, digest in DIGESTS.items() if ref.endswith("@" + digest))
                image = self.remote_ids[name]
            return f"{image} linux/amd64"
        if args[0] == "tag":
            self.assertIn(args[1], IDS.values())
            return
        config = Path(args[1]) / "config.json"
        if args[2] == "push":
            self.assertTrue(config.is_file())
            name = next(key for key, tag in TAGS.items() if ref == f"docker.io/{release.REPOSITORY}:{tag}")
            self.pushed.append(name)
            return f"tag: digest: {DIGESTS[name]} size: 123"
        self.assertEqual(args[2], "pull")
        self.assertFalse(config.exists())
        self.pulled.append(ref)

    def test_require_manual_dispatch_on_main(self):
        for event, ref, repo in [("push", "main", release.REPOSITORY), ("workflow_dispatch", "feature", release.REPOSITORY),
                                 ("workflow_dispatch", "main", "fork/misokube")]:
            with patch("sys.argv", ["public_release.py", "publish"]), \
                    patch.dict(os.environ, GITHUB_REPOSITORY=repo, GITHUB_EVENT_NAME=event,
                               GITHUB_REF=f"refs/heads/{ref}"), self.assertRaisesRegex(SystemExit, "manual run"):
                release.main()

    def test_stage_rejects_unrelated_digest(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            (path / "daemon.ref").write_text(f"localhost:5005/misokube/cni@{IDS['daemon']}")
            with self.assertRaisesRegex(ValueError, "Unexpected rehearsal reference"):
                release.stage(path, path / "candidate")
            release.docker.assert_not_called()

    def test_refuse_missing_credentials_or_wrong_visibility(self):
        with self.assertRaisesRegex(ValueError, "DOCKERHUB_TOKEN"):
            release.publish(IDS, COMMIT, "")
        release.dockerhub.request.assert_not_called()
        for response in ({}, dict(METADATA, is_private=True), dict(METADATA, namespace="another"),
                         dict(METADATA, name="another")):
            with patch.object(release.dockerhub, "request", return_value=response), \
                    self.assertRaisesRegex(RuntimeError, "public Docker Hub"):
                release.plan(IDS)
        release.docker.assert_not_called()

    def test_verify_every_image_before_first_push(self):
        self.ids["tenant-api"] = IDS["daemon"]
        with self.assertRaisesRegex(RuntimeError, "tested on kind"):
            release.publish(IDS, COMMIT, "fixture")
        self.assertEqual(self.pushed, [])

    def test_refuse_mismatched_pull(self):
        self.remote_ids["daemon"] = IDS["cni"]
        with self.assertRaisesRegex(RuntimeError, "differs"):
            release.publish(IDS, COMMIT, "fixture")

    def test_do_not_overwrite_unexpected_public_content(self):
        self.existing["daemon"] = DIGESTS["daemon"]
        self.remote_ids["daemon"] = IDS["cni"]
        with self.assertRaisesRegex(RuntimeError, "differs"):
            release.publish(IDS, COMMIT, "fixture")
        self.assertEqual(self.pushed, [])

    def test_push_only_missing_content_and_reuse_the_rest(self):
        self.existing = DIGESTS.copy()
        del self.existing["cni"]
        result = release.publish(IDS, COMMIT, "fixture")
        self.assertEqual(self.pushed, ["cni"])
        self.assertEqual(result["digests"], DIGESTS)
        self.assertCountEqual(self.pulled, release.dockerhub.release_images(result).values())

    def test_no_publication_job_when_every_image_exists(self):
        with tempfile.TemporaryDirectory() as tmp, patch("sys.argv", ["public_release.py", "plan"]), \
                patch.dict(os.environ, GITHUB_REPOSITORY=release.REPOSITORY, GITHUB_EVENT_NAME="workflow_dispatch",
                           GITHUB_REF="refs/heads/main", GITHUB_SHA=COMMIT, RUNNER_TEMP=tmp,
                           GITHUB_OUTPUT=tmp + "/output", GITHUB_STEP_SUMMARY=tmp + "/summary"):
            candidate = Path(tmp) / "candidate"
            candidate.mkdir()
            (candidate / "source-commit").write_text(COMMIT)
            (candidate / "tested.json").write_text(json.dumps(IDS))
            self.existing = DIGESTS.copy()
            release.main()
            self.existing.pop("tenant-api")
            release.main()
            self.assertEqual((Path(tmp) / "output").read_text(), "changed=false\nchanged=true\n")
            self.assertEqual(self.pushed, [])
            (candidate / "source-commit").write_text("b" * 40)
            with self.assertRaisesRegex(SystemExit, "different commit"):
                release.main()

    def test_helm_and_installer_use_identical_verified_digests(self):
        result = release.publish(IDS, COMMIT, "fixture")
        self.assertEqual(self.pushed, list(IDS))
        self.assertEqual(result["tags"], TAGS)
        self.assertCountEqual(self.pulled, release.dockerhub.release_images(result).values())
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


class RegistryErrors(unittest.TestCase):
    def test_only_confirmed_missing_tag_returns_none(self):
        with patch("http.client.HTTPSConnection") as client:
            response = client.return_value.getresponse.return_value
            response.status = 404
            request = release.dockerhub.request
            self.assertIsNone(request("registry-1.docker.io", "/tag", head=True, allow_missing=True))
            with self.assertRaisesRegex(RuntimeError, "404"):
                request("registry-1.docker.io", "/tag", head=True)
            for code in (401, 403, 429, 500, 503):
                response.status = code
                with self.assertRaisesRegex(RuntimeError, str(code)):
                    request("registry-1.docker.io", "/tag", head=True, allow_missing=True)
            response.status = 200
            response.getheader.return_value = None
            with self.assertRaisesRegex(RuntimeError, "valid digest"):
                request("registry-1.docker.io", "/tag", head=True, allow_missing=True)


if __name__ == "__main__":
    unittest.main()
