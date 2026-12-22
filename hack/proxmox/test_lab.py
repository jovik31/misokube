"""Offline regression checks. Real kubectl for local config and Kustomize only."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import lab
from lab import dockerhub


def release():
    return {"repository": "example/misokube",
            "digests": {n: "sha256:" + str(i) * 64 for i, n in enumerate(dockerhub.COMPONENTS)}}


class ServiceCLI(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        home = Path(work.name)
        self.log = home / "log"
        self.env = dict(os.environ, HOME=str(home), PATH=f"{home}:{os.environ['PATH']}",
                        REAL_KUBECTL=shutil.which("kubectl"), LOG=str(self.log))
        self.env.pop("KUBECONFIG", None)
        self.env.pop("MISOKUBE_PROBE_IMAGE", None)
        store = home / ".kube/misokube"
        store.mkdir(parents=True)
        self.config = store / "blue.yaml"
        data = {"apiVersion": "v1", "kind": "Config", "current-context": "tenant",
                "contexts": [{"name": n, "context": {"cluster": n}} for n in ("tenant", "host")],
                "clusters": [{"name": n, "cluster": {"server": f"https://{n}.invalid"}} for n in ("tenant", "host")]}
        self.config.write_text(json.dumps(data))
        data["current-context"] = "host"
        (store.parent / "config").write_text(json.dumps(data))
        shim = home / "kubectl"
        shim.write_text("""#!/usr/bin/env bash
set -eu
if [[ $1 == config || ${3:-} == config ]]; then exec "$REAL_KUBECTL" "$@"; fi
echo "$*" >>"$LOG"
case " $* " in
  *' api-resources '*)
    if [[ " $* " == *' --context host '* ]]; then echo tenants.misokube.com; fi ;;
  *' create namespace '*) echo owned ;;
  *' create -f - '*) cat >/dev/null ;;
  *' get namespace '*) echo "${NAMESPACE_UID:-owned}" ;;
  *' get pods -l '*) echo 10.244.1.2 ;;
  *' get service web '*) echo 10.96.2.3 ;;
  *' exec client '*) echo misokube-ok ;;
esac
""")
        shim.chmod(0o700)

    def cli(self, *args, status=0):
        proc = subprocess.run(["bash", lab.HERE / "create-service.sh", *args],
                              env=self.env, capture_output=True, text=True)
        self.assertEqual(proc.returncode, status, proc.stderr)
        return proc.stdout + proc.stderr

    def test_bad_arguments_are_local_errors(self):
        for argv, message in (
            ([], "tenant vCluster kubeconfig"),
            (["--kubeconfig", "--cleanup"], "requires a value"),
            (["--context", "absent"], "Cannot select context"),
            (["--tenant", "../escape"], "tenant name"),
            (["--tenant", "blue", "--context", "host"], "Use --tenant alone"),
            (["--unknown"], "Unknown option"),
            ([self.config.with_name("missing.kubeconfig")], "filesystem root"),
            (["--kubeconfig", lab.ROOT / "hack/e2e/fixtures/tenant-a.yaml"], "Tenant manifest"),
        ):
            with self.subTest(argv=argv):
                self.assertIn(message, self.cli(*argv, status=2))
                self.assertFalse(self.log.exists())

    def test_implicit_host_blocked(self):
        self.assertIn("host Tenant CRD", self.cli("--context", "host", status=2))
        self.assertNotIn("create", self.log.read_text())

    def test_select_tenant_and_cleanup(self):
        for argv in (["--tenant", "blue"], ["--context", "tenant"], ["--kubeconfig", self.config],
                     ["--context", "tenant", "--kubeconfig", self.config], [self.config]):
            with self.subTest(argv=argv):
                self.log.write_text("")
                self.assertEqual(self.cli("--cleanup", *argv).count("PASS "), 3)
                calls = self.log.read_text()
                self.assertTrue(all("--context tenant " in line for line in calls.splitlines()))
                self.assertIn("delete namespace mk-demo-", calls)
        self.env["KUBECONFIG"] = str(self.config)
        self.log.write_text("")
        self.assertIn("Cleanup: kubectl --context tenant", self.cli("--context", "tenant"))
        self.assertNotIn("delete namespace", self.log.read_text())

    def test_does_not_delete_replaced_namespace(self):
        self.env["NAMESPACE_UID"] = "new"
        self.assertIn("Skipping deletion", self.cli("--tenant", "blue", "--cleanup", status=1))
        self.assertNotIn("delete namespace", self.log.read_text())


class LabWorkflow(unittest.TestCase):
    def test_public_or_unknown_repo_refused(self):
        for response in ({"is_private": False}, {}):
            with patch.object(dockerhub, "request", side_effect=[{"access_token": "fixture"}, response]):
                with self.assertRaises(RuntimeError):
                    dockerhub.check_private("example/misokube", "example", "fixture")

    def test_private_publish(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "images.json"
            for file in ("Dockerfile", "tenant-api/tenant-api/deploy/Dockerfile"):
                fixture = Path(tmp) / file
                fixture.parent.mkdir(parents=True, exist_ok=True)
                fixture.touch()
            args = SimpleNamespace(username="example", repository="example/misokube", token_file=None, output=out)
            builds = []
            def fake_build(command, **kwargs):
                if "--push" in command:
                    builds.append(command)
                    metadata = Path(command[command.index("--metadata-file") + 1])
                    self.assertTrue((metadata.parent / "config.json").is_file())
                    metadata.write_text(json.dumps({"containerimage.digest": "sha256:" + str(len(builds)-1)*64}))
            with patch("builtins.print"), patch.object(dockerhub, "ROOT", Path(tmp)), \
                 patch.object(dockerhub, "request", side_effect=[{"access_token": "fixture"}, {"is_private": True}]), \
                 patch.object(dockerhub, "credentials", return_value=("private-fixture", "encoded-fixture")), \
                 patch.object(subprocess, "run", side_effect=fake_build):
                dockerhub.publish(args)
            self.assertEqual(json.loads(out.read_text()), release())
            self.assertEqual(len(builds), 4)
            self.assertNotIn("fixture", str(builds))
            self.assertFalse(Path(builds[0][2]).exists())

    def test_registry_checks_exact_digests(self):
        with patch.object(dockerhub, "credentials", return_value=("", "fixture")), \
             patch.object(dockerhub, "request", side_effect=[{"token": "test"}, "different"]):
            with self.assertRaises(RuntimeError):
                dockerhub.pull_config(release(), "reader", None)

    def test_preflight_guards(self):
        args = SimpleNamespace(lab_addons=False)
        with patch.object(lab, "get", return_value={"items": []}), patch.object(lab, "kubectl", return_value=""):
            with self.assertRaisesRegex(ValueError, "storage, metrics"):
                lab.missing_addons(args)
            args.lab_addons = True
            self.assertEqual(lab.missing_addons(args), ["storage", "metrics"])

    def test_public_pulls_without_credentials(self):
        manifest = release()
        with patch.object(dockerhub, "request", side_effect=[{"token": "anonymous"}, *manifest["digests"].values()]) as req:
            dockerhub.verify_pulls(manifest)
            self.assertIsNone(req.call_args_list[0].kwargs["authorization"])
            self.assertEqual(req.call_count, 5)
        with patch.object(lab, "run"), patch.object(lab, "kubectl", return_value="") as k:
            lab.install_secrets(SimpleNamespace(), Path("/unused"), None)
            self.assertFalse(any("apply" in call.args for call in k.call_args_list))
            self.assertEqual(sum("create" in call.args for call in k.call_args_list), 3)

    def test_reserved_names(self):
        for args in ([lab.INSTALL / "enroll-tenant.sh", "host", "misokube-system", "system"],
                     [lab.INSTALL / "enroll-tenant.sh", "host", "misokube-blue", "blue"],
                     [lab.HERE / "create-tenant.sh", "--context", "host", "--tenant", "system"]):
            cmd = subprocess.run(["bash", *args], capture_output=True, text=True)
            self.assertEqual(cmd.returncode, 2)
            self.assertRegex(cmd.stderr, "reserved|Usage")

    def test_release_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            images = Path(tmp) / "images.json"
            images.write_text(json.dumps(release()))
            env = dict(os.environ, MISOKUBE_IMAGES_FILE=str(images), MISOKUBE_POD_CIDR="10.244.0.0/16",
                       VCLUSTER_HOST_API_IP="192.0.2.11", VCLUSTER_EXTERNAL_HOST="192.0.2.12")
            for name in dockerhub.release_images(release()):
                env.pop(name, None)
            cmd = ["bash", lab.INSTALL / "production.sh", "render"]
            output = subprocess.run(cmd, check=True, capture_output=True, text=True, env=env).stdout
            for ref in dockerhub.release_images(release()).values():
                self.assertEqual(output.count(ref), 1)
            env["MISOKUBE_CNI_IMAGE"] = "different"
            self.assertIn("conflicts", subprocess.run(cmd, capture_output=True, text=True, env=env).stderr)
            del env["MISOKUBE_CNI_IMAGE"]
            for malformed in ([], {}, dict(release(), digests=None), dict(release(), repository="bad\nname")):
                images.write_text(json.dumps(malformed))
                self.assertNotEqual(subprocess.run(cmd, capture_output=True, env=env).returncode, 0)

    def test_render_pull_secret(self):
        env = dict(os.environ, **dockerhub.release_images(release()), MISOKUBE_POD_CIDR="10.244.0.0/16",
                   VCLUSTER_HOST_API_IP="192.0.2.11", VCLUSTER_EXTERNAL_HOST="192.0.2.12")
        for secret, expected in (("", 0), ("misokube-dockerhub", 3)):
            env["MISOKUBE_IMAGE_PULL_SECRET"] = secret
            manifest = lab.run("bash", lab.INSTALL / "production.sh", "render", capture=True, env=env)
            self.assertEqual(manifest.count("imagePullSecrets:"), expected)
            self.assertEqual(manifest.count("- name: misokube-dockerhub"), expected)
            for image in dockerhub.release_images(release()).values():
                self.assertIn(image, manifest)

    def test_public_bundle_requires_pin_before_cluster_or_registry(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ):
            os.environ.pop("MISOKUBE_RELEASE_SHA256", None)
            images = Path(tmp) / "images.json"
            images.write_text(json.dumps(dict(release(), source_commit="a" * 40)))
            args = SimpleNamespace(images=images, context="host", pod_cidr="10.244.0.0/16", public=True,
                                   api_ip="192.0.2.11", external_host="192.0.2.12")
            original = lab.run

            def render_only(*cmd, **kwargs):
                self.assertEqual(cmd[2], "render")
                return original(*cmd, **kwargs, stderr=subprocess.PIPE)

            with patch.object(lab, "run", side_effect=render_only), patch.object(lab, "kubectl") as kube, \
                    patch.object(dockerhub, "verify_pulls") as registry:
                with self.assertRaises(subprocess.CalledProcessError) as failure:
                    lab.install(args, Path(tmp) / "state")
                self.assertIn("MISOKUBE_RELEASE_SHA256", failure.exception.stderr)
                kube.assert_not_called()
                registry.assert_not_called()

    def test_refuse_networked_cluster_before_registry_or_writes(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ):
            root = Path(tmp)
            images = root / "images.json"
            images.write_text(json.dumps(release()))
            args = SimpleNamespace(images=images, context="host", pod_cidr="10.244.0.0/16", public=False,
                                   api_ip="192.0.2.11", external_host="192.0.2.12")
            nodes = [{"metadata": {"labels": labels}, "status": {"conditions": [{"type": "Ready", "status": "True"}]}}
                     for labels in ({"node-role.kubernetes.io/control-plane": "true"}, {}, {})]
            original = lab.run

            def local_only(*cmd, **kwargs):
                if cmd[1] == lab.INSTALL / "preflight.sh":
                    return
                self.assertEqual(cmd[2], "render")
                return original(*cmd, **kwargs)

            with patch.object(lab, "run", side_effect=local_only), patch.object(lab, "get", return_value={"items": nodes}), \
                 patch.object(lab, "kubectl", return_value=""), patch.object(dockerhub, "pull_config") as registry:
                with self.assertRaisesRegex(ValueError, "primary CNI"):
                    lab.install(args, root / "state")
                registry.assert_not_called()
                self.assertFalse((root / "state").exists())

    def test_demo_reuses_only_own_configs(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            state = root / ".lab-example"
            args = SimpleNamespace(context="host", blue="blue", red="red", cleanup=True)
            steps = []
            def run(command, **kwargs):
                steps.append(command[1].name)
                if command[1].name == "create-tenant.sh":
                    (root / (command[5]+".yaml")).write_text("fixture")
                return subprocess.CompletedProcess(command, 0)
            with patch.object(lab, "TENANTS", root), patch.object(subprocess, "run", side_effect=run), patch("builtins.print"):
                lab.demo(args, state, 2)
                self.assertEqual(steps, ["test-services.sh", "create-tenant.sh", "create-tenant.sh",
                                         "test-services.sh", "create-service.sh", "create-service.sh"])
                steps.clear()
                lab.demo(args, state, 2)
                self.assertNotIn("create-tenant.sh", steps)
                (root / "red.yaml").write_text("different")
                with self.assertRaises(ValueError):
                    lab.demo(args, state, 2)


if __name__ == "__main__":
    unittest.main()
