# Native Service scale and recovery in kind

These are local observations from 2 January 2027 on the eBPF datapath
at `dd4b526`. The test host ran WSL2 Linux 6.18.58.1 with eight logical
CPUs and 7.4 GiB of RAM. The kind cluster used Kubernetes v1.36.4, one
control plane, three workers, no kube-proxy and vCluster 0.37.8. The
Helm install used locally built Linux amd64 binaries, the checked-in
eBPF objects and a loopback registry. The same cluster was reused across
phases. These runs did not use the release Buildx pipeline.

## Service and Pod turnover

Each tenant ran three clients and three echo backends across the workers,
with three single-backend Services and one fan-out Service. Each round
removed one Service per tenant, checked the withdrawn VIPs, then replaced
its backend Pod and recreated the Service. The test checked actual
backend logs as well as replies. Matrix totals include baseline, two
withdrawal phases and a final restored phase.

| Active vClusters | Workload Pods | Services | Allowed probes | Expected denials | Failures | Churn time |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 3 initial | 18 | 12 | 1,872 | 1,260 | 0 | 69.7 s |
| 3 repeat | 18 | 12 | 1,872 | 1,260 | 0 | 98.5 s |

The repeat used the revised probes described below after stopping the
three extra virtual control planes and restoring default settings on the
first three. No active virtual control plane restarted during the repeat.

Each tenant also sent three fresh requests per second per protocol to
one stable cross-worker Service throughout both rounds. Times include
socket setup, delivery and the application echo. The achieved rates sum
individual client rates and include the first and last control requests.
These are single observations at fixed load. They do not measure saturation
or provide a comparison with another proxy.

| Active vClusters | Protocol | Successful requests | Failed | Requests/s | p50 ms | p95 ms | p99 ms |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 3 initial | TCP | 631 | 0 | 9.03 | 1.232 | 4.135 | 13.606 |
| 3 initial | UDP | 630 | 0 | 9.03 | 0.823 | 2.346 | 5.010 |
| 3 repeat | TCP | 891 | 0 | 9.01 | 2.029 | 10.416 | 25.278 |
| 3 repeat | UDP | 891 | 0 | 9.01 | 1.246 | 6.838 | 20.320 |

TCP connection setup alone took 0.396 ms at p50, 0.927 ms at p95
and 3.034 ms at p99 in the initial run. The repeat measured 0.599,
3.167 and 8.955 ms respectively.

### Six-vCluster capacity checks

All six virtual APIs passed the external HTTPS check. Two attempts
with the default virtual control planes failed before the baseline
traffic matrix completed. On the first attempt a DNS subprocess timed
out. The harness now makes DNS queries inside the probe process, uses
idle `sleep` clients and limits larger runs to three concurrent matrix
clients. On the second attempt a vCluster API refused connections during
fixture creation. Several virtual API servers restarted and the Linux
ten-second full memory stall percentage reached 50.85%. The sampler
missed some node metrics and observed unhealthy agent or lease samples
in both attempts. These runs give no passing throughput or isolation
result at six tenants with the default settings.

For a third attempt only, each virtual control plane used `GOGC=30`
and `GOMAXPROCS=2`. Five of six restarted at least once. After convergence,
the baseline passed all 972 allowed and 1,530 denied probes. With one
Service withdrawn per tenant, all 1,566 denials held, but 27 of 900
allowed probes failed. That includes 16 Service probes, seven direct Pod
probes and four DNS probes. The test stopped before replacing the Pods.
Over the interrupted 155.1-second interval, 35 of 2,392 continuous TCP
requests and 38 of 2,423 UDP requests failed. No payload was observed at
an unintended backend.

The sampler reported inactive Service leases on all four nodes during
setup and on one worker during withdrawal. The highest sampled tenant
usage was 6.01% of the flow limit and 5.33% of the reservation limit.
These observations do not establish which component caused the failed
probes. Repeat six and ten tenants on a larger runner with the default
control planes. The ten-tenant profile was checked offline only.

## Worker loss and recovery

With three vClusters, a temporary fourth worker joined before each test.
The application had a single replica. The test confirmed that the same
Service UID and VIP served TCP and UDP after the backend moved. During
the abrupt case the host controller removed the orphaned Pod after Node
deletion. Its replacement started on a surviving worker. The new fourth
worker reused the lost worker's host IP with a distinct name, Node UID
and Pod CIDR. The test recreated fixtures and reran the matrix there.

| Scenario | Allowed probes | Expected denials | Failures |
| --- | ---: | ---: | ---: |
| Graceful drain and removal | 1,716 | 1,170 | 0 |
| Abrupt loss, removal and fresh worker join | 2,460 | 1,674 | 0 |

These checks sampled traffic before and after the move. An interval
without a usable backend is possible. The separate PVC restore test
observed the API grant disappear on both shutdowns and return on both
starts. The restored API returned the original value of the test marker.

## Peak resource observations

Each value is the highest observed on any one of the four original
kind nodes. Peaks may occur at different times. CPU and memory cover
the full node, including workloads and page cache. The sampler ran about
every five seconds. The exporter refreshed map occupancy every 30 seconds,
so brief peaks could fall between scans.

| Phase | Samples per node | CPU cores | MiB | Selector rows | Forward flows | Port reservations |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Three vClusters | 23 | 1.32 | 1,173 | 269 | 505 | 757 |
| Graceful drain | 29 | 1.28 | 1,208 | 315 | 532 | 1,033 |
| Abrupt loss and replacement | 69 | 1.19 | 1,205 | 315 | 205 | 695 |
| Three active vClusters, repeat | 29 | 1.69 | 1,301 | 311 | 590 | 1,019 |

See the [reproduction steps and artifact guide](../ebpf-service-proxy.md#scale-and-worker-recovery).
