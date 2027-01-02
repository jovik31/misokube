#!/usr/bin/env python3
"""Check the monitoring examples offline with promtool on PATH."""

import json
from pathlib import Path
import subprocess
import tempfile


ROOT = Path(__file__).resolve().parents[2] / "examples" / "monitoring"


def main():
    subprocess.run(["promtool", "check", "config", "prometheus.yml"], cwd=ROOT, check=True)
    subprocess.run(["promtool", "test", "rules", "alerts.test.yml"], cwd=ROOT, check=True)

    # Use Prometheus's rule parser to validate the dashboard's PromQL after
    # substituting Grafana's variables. No running server or Grafana needed.
    dashboard = json.loads((ROOT / "grafana.json").read_text())
    rules = []
    for panel in dashboard["panels"]:
        for target in panel["targets"]:
            expr = target["expr"].replace("$node", ".*").replace("$tenant", ".*").replace("$__rate_interval", "1m")
            if "$" in expr:
                raise ValueError(f"unresolved dashboard variable in {expr}")
            rules.append({"record": f"panel_{panel['id']}_{target['refId']}", "expr": expr})
    if not rules:
        raise ValueError("dashboard has no queries")
    with tempfile.TemporaryDirectory() as work:
        path = Path(work) / "dashboard.yml"
        path.write_text(json.dumps({"groups": [{"name": "dashboard", "rules": rules}]}))
        subprocess.run(["promtool", "check", "rules", str(path)], check=True)


if __name__ == "__main__":
    main()
