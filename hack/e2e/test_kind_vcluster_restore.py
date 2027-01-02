"""Exercise PVC restore ordering with fake kind nodes and NodeAgent snapshots."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

with patch.object(sys, "path", [str(Path(__file__).parent), *sys.path]):
    from test_service_status import status_fixture


class VClusterRestore(unittest.TestCase):
    def restore(self, mode, withdrawn):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            for name, body in {
                "sleep": "exit 0",
                "docker": """
case "$1 $2" in
    inspect*) echo lab ;;
    'exec -i') cat > /dev/null; echo original > "$TMPDIR/marker" ;;
    'exec lab-worker') echo snapshot ;;
    *) exit 2 ;;
esac""",
                "kubectl": r"""
case " $* " in
    *spec.nodeName\}*) echo lab-worker ;;
    *spec.replicas*) echo 1 ;;
    *spec.volumeName*) echo pvc-data ;;
    *spec.hostPath*) echo /var/local-path-provisioner/pvc-123 ;;
    *spec.clusterIP*) echo 10.96.0.4 ;;
    *status.podIP*) echo 10.244.0.8 ;;
    *' get pods -l app=daemon '*) echo pod/agent ;;
    *' /daemon --service-status '*)
        if [[ -f $TMPDIR/paused ]]; then echo "$WITHDRAWN"; else echo "$ACTIVE"; fi ;;
    *--replicas=0*) touch "$TMPDIR/paused" ;;
    *--replicas=1*) rm -f "$TMPDIR/paused" ;;
    *' patch configmap '*) echo changed > "$TMPDIR/marker" ;;
    *' get configmap '*) cat "$TMPDIR/marker" ;;
    *' wait '*|*' create configmap '*|*' delete configmap '*|*' get namespace '*) ;;
    *) echo "Unexpected kubectl $*" >&2; exit 2 ;;
esac""",
            }.items():
                tool = root / name
                tool.write_text("#!/bin/bash\nset -eu\n" + body)
                tool.chmod(0o700)
            script = Path(__file__).with_name("kind-vcluster-restore.sh")
            result = subprocess.run(["bash", script, "kind-lab", "release-c", "test.config"], timeout=15,
                                    capture_output=True, text=True, env={
                                        **os.environ, "PATH": f"{root}:{os.environ['PATH']}", "TMPDIR": temp,
                                        "MISOKUBE_KUBE_PROXY_MODE": mode, "ACTIVE": json.dumps(status_fixture()),
                                        "WITHDRAWN": json.dumps(withdrawn)})
            self.assertFalse((root / "paused").exists(), "failed restore left the vCluster paused")
            return result

    def test_native_restore_waits_for_each_withdrawal_and_republication(self):
        result = self.restore("none", status_fixture(sources=[], generations={}))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.count("grant active"), 3)
        self.assertEqual(result.stdout.count("grant withdrawn"), 2)

    def test_expired_lease_or_stale_grant_does_not_count_as_withdrawal(self):
        for stale in (status_fixture(sources=[], generations={}, leaseActive=False), status_fixture(sources=[])):
            result = self.restore("none", stale)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("did not become withdrawn", result.stderr)

    def test_legacy_modes_do_not_require_native_policy(self):
        for mode in ("nftables", "iptables"):
            result = self.restore(mode, {})
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertNotIn("Native API", result.stdout)
