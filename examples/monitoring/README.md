# Monitor native Services

The NodeAgent can expose Prometheus metrics on each node in
[kube-proxy-free mode](../../docs/ebpf-service-proxy.md). Metrics are
disabled by default. These examples use port **9965**.

## Enable and check the endpoint

Add these settings to the site's Helm values, keeping the other
[installation settings](../../docs/production-install.md#kube-proxy-mode).

```yaml
network:
  kubeProxyMode: "none"
  serviceMetricsPort: 9965
```

For the direct installer or `make kind-e2e`, export
`MISOKUBE_KUBE_PROXY_MODE=none` and `MISOKUBE_SERVICE_METRICS_PORT=9965`
before deployment. Choose an unused TCP port from 1024 through 65535 on
every node. Set the port to `0` to disable metrics sampling and the listener.

Run this on the node. For kind, prefix the command with
`docker exec "${KIND_CLUSTER_NAME}-worker"`.

```bash
curl --noproxy '*' -fsS http://127.0.0.1:9965/metrics
```

The endpoint serves plain HTTP without authentication on IPv4 loopback.
Host processes and Pods sharing the host network can read node and tenant
names, usage and drops. Ordinary Pods have their own loopback. No Kubernetes
Service is created. Keep access to stored metrics and dashboards restricted.
If the port is busy, the agent logs the error and retries every 30 seconds
while policy reconciliation continues.

## Scrape and alert

Run Prometheus in the node's network namespace. The single-node
[configuration](prometheus.yml) scrapes `127.0.0.1:9965` under the job
`misokube-nodeagent`. Both scrapes and [rule evaluations](alerts.yml)
run every 15 seconds. Change the target if you chose another port. From
this directory, validate the files and run the [rule tests](alerts.test.yml).

```bash
promtool check config prometheus.yml
promtool check rules alerts.yml
promtool test rules alerts.test.yml
```

From the repository root, `python3 hack/ci/test-monitoring.py` runs the
checks and validates the dashboard queries with `promtool`.

For a local trial, start Prometheus with a temporary data directory.

```bash
prometheus --config.file=prometheus.yml --web.listen-address=127.0.0.1:9090 \
  --storage.tsdb.path="$(mktemp -d)"
```

Check that `up{job="misokube-nodeagent"}` is 1 in Prometheus at
`http://127.0.0.1:9090`. Configure Alertmanager separately
for notifications. For multiple nodes, scrape locally on each node and
forward to a shared store with a unique external label per scraper.
This keeps targets such as `up` distinct even though the loopback address
is identical. Monitor scraper availability independently.

| Alert condition | Trigger |
| --- | --- |
| Scrape fails or a collector reports incomplete data | For 1 minute |
| Lease inactive or last successful policy refresh over 30 seconds ago | For 15 seconds |
| Map occupancy above 90% | For 5 minutes |
| Tenant or node quota drop, state error, withdrawal error or failed flow cleanup | Counter increases over 5 minutes |
| Repeated agent restarts | At least two observed start time changes in 10 minutes |

A scrape can succeed while collection fails. Check
`misokube_service_collection_success` for both collectors before
interpreting gaps as recovery. An alert can arrive after the 45-second
Service lease expires.

## Read the dashboard

Import [grafana.json](grafana.json) in Grafana. Select a Prometheus data
source with a 15-second scrape interval, then choose a node and optionally
a tenant. All `misokube_service_*` series carry the `node` label. The tenant
filter applies only to series with a `tenant` label. Compare policy events
and lease health with packet drops and map pressure on the same node.

* **Freshness.** Scrapes read cached BPF data. The `stats` collector
  samples lease, counters and quotas every 5 seconds. The `maps` collector
  estimates occupancy every 30 seconds. Samples expire after two intervals.
  Failed reads can leave gaps or partial map results. Lease time counts
  down between samples. Brief interruptions can pass between scrapes.
* **Capacity.** Solid usage lines compare against ordinary limits. Dashed
  lines include the extra [DNS and API allowance](../../docs/ebpf-service-proxy.md#dns-and-api-capacity).
  Reservations include retiring ports. Combined tenant usage excludes
  host traffic. Concurrent changes can make totals differ across samples.
  Drops count packets, including retries.
* **Resets.** Policy, sampling and garbage collection counters restart
  with the process. Packet and lifecycle counters survive while their
  pinned maps are reused. Recreating maps or rebooting resets them.
  The agent removes empty tenant accounts on startup, so a tenant series
  can disappear and its drop count can restart. Use `rate` or `increase`
  on individual counters before aggregating.

Metrics omit individual connections. To investigate a specific flow,
[inspect the node](../../docs/ebpf-service-proxy.md#inspect-a-node) and
verify an actual request. Scraping does not renew the Service lease.
