"""Exercise the OCI handoff with no registry or credentials."""
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import publish_oci as publisher


class ChartPublication(unittest.TestCase):
    version = "0.2.0-rc.1"
    digest = "sha256:" + "a" * 64

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.chart = Path(directory.name) / f"misokube-{self.version}.tgz"
        self.chart.write_bytes(b"tested")
        # Helm 4 names a digest pull differently from a version pull.
        self.digest_name = f"misokube@{self.digest.replace(':', '-')}.tgz"
        self.pulled = {self.digest_name: b"tested"}
        self.calls = []
        self.login = None

    def helm(self, env, *args, password=None):
        self.calls.append(args[0])
        self.assertNotIn("DOCKERHUB_TOKEN", env)
        self.assertNotIn("fixture", " ".join(args))
        config = Path(env["HELM_REGISTRY_CONFIG"])
        if args[0] == "registry":
            self.assertEqual(args[-1], "--password-stdin")
            self.assertEqual(password, "fixture\n")
            self.login = config
            return ""
        self.assertIsNone(password)
        if args[0] == "push":
            self.assertEqual(config, self.login)
            self.assertEqual(args[2], "oci://registry-1.docker.io/jovik31")
            return f"Digest: {self.digest}\n"
        self.assertEqual(args[0], "pull")
        self.assertFalse(self.login.parent.exists())
        self.assertNotEqual(config, self.login)
        self.assertEqual(args[1], publisher.CHART + "@" + self.digest)
        destination = Path(args[-1])
        self.assertFalse(list(destination.iterdir()))
        for name, content in self.pulled.items():
            path = destination / name
            if content is None:
                path.symlink_to(self.chart)
            else:
                path.write_bytes(content)
        return ""

    def promote(self, *lookups):
        with patch.object(publisher, "resolve", side_effect=lookups), patch.object(publisher, "helm", self.helm):
            return publisher.publish(self.chart, self.version, "fixture")

    def test_round_trip(self):
        self.assertEqual(self.promote(None, self.digest), self.digest)
        self.assertEqual(self.calls, ["registry", "push", "pull"])

    def test_version_filename(self):
        self.pulled = {self.chart.name: b"tested"}
        self.assertEqual(self.promote(None, self.digest), self.digest)

    def test_invalid_pull_output(self):
        for output in ({}, {self.digest_name: None}, {self.digest_name: b"tested", self.chart.name: b"tested"}):
            with self.subTest(output=output), self.assertRaisesRegex(RuntimeError, "one regular"):
                self.pulled = output
                self.promote(None, self.digest)

    def test_stop_before_login(self):
        for version in ("latest", "1.2.3+build", "../1.0", "0.0.1-rc.0", "0.0." + "1" * 128):
            with self.assertRaises(ValueError):
                publisher.resolve(version)
        with self.assertRaisesRegex(ValueError, "overwrite"):
            self.promote(self.digest)
        with self.assertRaises(OSError):
            self.promote(OSError("registry unavailable"))
        self.assertEqual(self.calls, [])

    def test_stop_on_mismatch(self):
        with self.assertRaisesRegex(RuntimeError, "digest"):
            self.promote(None, "sha256:" + "b" * 64)
        self.pulled = {self.digest_name: b"unexpected"}
        with self.assertRaisesRegex(RuntimeError, "differs"):
            self.promote(None, self.digest)


if __name__ == "__main__":
    unittest.main()
