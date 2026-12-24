# Indexed Service authorization with nftables and iptables kube-proxy

New MisoKube kind clusters use Kubernetes 1.36.4 and native nftables
kube-proxy by default. Existing iptables installations can stay on
iptables. The [installer and Helm hooks](production-install.md#kube-proxy-mode)
detect either mode unless you pin one. They leave the host proxy untouched.

In both modes Kubernetes selects the Service backend and performs DNAT.
MisoKube checks the original VIP and actual backend in its own nftables
table. Both modes use the same authorization index and the same
[deployment gates](threat-model.md#deployment-gates).

For the ordinary local cluster choose one command. Use distinct names
if you want both clusters. Profiles passed with `KIND_CONFIG` retain their
proxy mode unless you choose an explicit override.

```sh
make kind-cluster
MISOKUBE_KUBE_PROXY_MODE=iptables make kind-cluster KIND_CLUSTER_NAME=misokube-iptables
```

## Create the local cluster

Use the local kind build prerequisites, Python 3 with PyYAML, and a
[Linux kernel supporting nftables kube-proxy](https://kubernetes.io/docs/reference/networking/virtual-ips/#proxy-mode-nftables)
(5.13 or later). Keep iptables installed for MisoKube's outbound masquerade rule.
From the repository root, create a fresh lab and check its configuration.

```sh
make kind-nftables-e2e
make kind-nftables-check
```

The setup creates `misokube-nftables` with its own kubeconfig in `bin/` and
refuses to create a second cluster of the same name. The read-only check
matches the Kubernetes nodes to the named kind cluster and verifies the
proxy ConfigMap. On every node it checks for a populated `ip kube-proxy`
`service-ips` map and verifies that DNAT runs at PREROUTING priority −100
before the MisoKube guard at −90.

The hook check is a snapshot. On a local Kubernetes 1.33.12 image it passed,
then kube-proxy reported nftables sync failures and the admission Service
remained unreachable after its endpoints became ready. Use the pinned image
and exercise live Service creation and withdrawal before interpreting results.

Run the existing tenant isolation, withdrawal and VIP reuse checks in the lab.

```sh
(
  set -e
  export KUBECONFIG="$PWD/bin/misokube-nftables.kubeconfig"
  export KIND_CLUSTER_NAME=misokube-nftables
  export KIND_CONTEXT=kind-misokube-nftables
  make kind-e2e-fixtures
  make kind-service-policy-test
  make kind-service-revocation-test
  make kind-service-vip-reuse-test
)
```

Remove the disposable cluster when finished.

```sh
kind delete cluster --name misokube-nftables --kubeconfig "$PWD/bin/misokube-nftables.kubeconfig"
```

## Release rehearsal

Full CI runs isolation and recovery for each proxy mode on Kubernetes
1.36.4. Recovery includes a Helm upgrade with no proxy field in the site
file, a check that kube-proxy configuration stayed unchanged, graceful
and abrupt worker removal, and vCluster restore. The nftables job also
checks hook order on joined workers. The nftables isolation job stages
the candidate for promotion after a manual release request.

Each run checks the provisioned vCluster API via the first worker's
primary IPv4 and assigned HTTPS NodePort. The client runs on the Docker
host outside the kind nodes. It verifies the certificate, reads a namespace
using tenant credentials and checks that an anonymous read is denied.
The provisioning API uses a separate loopback port-forward. This test
does not exercise a site's external load balancer or perimeter firewall.

Run either suite from a clean checkout with a new artifact directory.

```sh
bash hack/e2e/kind-release.sh --recovery /tmp/misokube-nft-recovery
MISOKUBE_KUBE_PROXY_MODE=iptables bash hack/e2e/kind-release.sh --isolation /tmp/misokube-ipt-isolation
```

## Initial local benchmark

The [Service guard](forwarding.md#what-happens-on-a-stream) now indexes
grants by original ClusterIP on requests and replies. The index applies
with either proxy mode. The comparison below separates the two changes.
The sequential guard came from `2928aa6`. This first comparison used the
index in `e4e9ee6`, before consolidating the single-VIP sets.

Each cell gives the median of six batch means in microseconds per 64-byte
UDP echo round trip. Lower is better. First and last refer to the active
grant's position in the input policy.

| Grant groups and position | iptables, sequential | nftables, sequential | iptables, indexed | nftables, indexed |
|---|---:|---:|---:|---:|
| 1 | 23.61 | 22.42 | 24.00 | 22.62 |
| 16, first | 22.90 | 22.49 | 23.92 | 22.25 |
| 16, last | 26.56 | 24.71 | 24.54 | 22.96 |
| 128, first | 23.01 | 22.28 | 23.53 | 22.73 |
| 128, last | 45.83 | 45.50 | 23.85 | 22.60 |

With 128 groups the late match cost about twice as much as the first
match under either proxy with the sequential guard. Indexing removed most
of that difference. Early matches showed little improvement and some
regressions. The four configurations ran separately, so small differences
may reflect scheduling or run order.

The isolated lab ran kube-proxy v1.33.12, the Service-aware veth TC
programs and the production guard on WSL2 Linux 6.18.58.1. A local API
fixture supplied one Service and one ready endpoint. Three Pod-like
network namespaces connected to one worker namespace. Only the guard
had extra inactive grants. Each batch used one socket, 200 warmups and
5,000 measured echoes on CPU 2. Grant counts and positions rotated within
each configuration. Counters confirmed one authorized request and four
generation checks per echo. Each configuration also tested a foreign
source, withdrawal with a reply in flight and recovery.

These measurements cover an established flow to a local backend. They
exclude connection setup, multi-worker VXLAN, reconciliation cost and
throughput under concurrent load. The isolated lab is separate from the
kind acceptance tests above.

## Service scale and publication

The follow-up lab used the same kernel and kube-proxy v1.33.12 with 100,
500 or 1,000 Services. It compared the sequential guard in `2928aa6` with
the consolidated index in `5b09255`. Each synthetic tenant group had one
source, a distinct VIP and grants for TCP and UDP. One
client and one local backend exchanged traffic. The additional groups were
inactive. This tests the cost of more rules on one worker. It does not
simulate 1,000 simultaneously active tenants.

The table shows the last grant in policy order. Rates are median received
payload across three 450 ms uploads. Latencies are microseconds for 3,600
individual 64-byte echoes on established sockets. CPU is the sum of both
endpoint processes' CPU time per delivered byte, excluding work charged
elsewhere on the host. Publication measures one expansion from a small
control policy to a full snapshot, including generation storage and the
nftables transaction.

| Groups | Guard and proxy | TCP Gbit/s | TCP p50 / p95 / p99 µs | TCP CPU ns/B | UDP Mbit/s | UDP p50 / p95 / p99 µs | UDP CPU ns/B | UDP loss | Publish ms |
|---:|---|---:|---|---:|---:|---|---:|---:|---:|
| 100 | sequential, iptables | 3.96 | 254 / 431 / 651 | 3.06 | 133.5 | 250 / 403 / 630 | 80.5 | 0.2% | 139 |
| 100 | indexed, iptables | 14.75 | 146 / 312 / 890 | 0.85 | 516.0 | 141 / 267 / 456 | 22.4 | 2.4% | 64 |
| 100 | indexed, nftables | 16.76 | 142 / 306 / 738 | 0.87 | 567.3 | 135 / 256 / 530 | 20.4 | 2.8% | 61 |
| 500 | sequential, iptables | 1.23 | 627 / 1264 / 3270 | 7.55 | 85.6 | 575 / 1160 / 2931 | 112.1 | 0.0% | 2,373 |
| 500 | indexed, iptables | 7.94 | 178 / 605 / 1625 | 1.45 | 508.9 | 166 / 507 / 1629 | 22.2 | 7.7% | 424 |
| 500 | indexed, nftables | 13.52 | 158 / 300 / 648 | 0.97 | 494.7 | 163 / 411 / 1265 | 23.3 | 2.3% | 416 |
| 1,000 | sequential, iptables | 0.23 | 1334 / 2292 / 4437 | 37.26 | 26.1 | 1242 / 1879 / 3067 | 354.2 | 0.0% | 21,486 |
| 1,000 | indexed, iptables | 9.61 | 108 / 532 / 2803 | 1.01 | 522.4 | 106 / 345 / 2758 | 18.5 | 16.1% | 460 |
| 1,000 | indexed, nftables | 12.79 | 139 / 227 / 332 | 1.02 | 584.8 | 127 / 251 / 521 | 19.5 | 2.7% | 433 |

The largest improvement came from indexing late matches. With 1,000 groups
the first TCP match already delivered 7.61 Gbit/s on the baseline. The
indexed iptables and nftables runs delivered 9.23 and 15.67 Gbit/s for
that first match. Unpaced UDP loss reached 20.55% in the first-match tests.
WSL2 host contention, short trials, and UDP loss
limit comparisons between proxy modes. These results do not justify
changing the default proxy or promising a production speedup.

At 1,000 groups the sequential guard and the first version of the index
both failed a separate five-second publication test. The consolidated
index passed in 357 ms with iptables and 417 ms with nftables. The timed
traffic runs used unrestricted publication so the baseline could run.
Peak child process RSS during expansion fell from 65 MiB on the baseline
to about 38 MiB in both indexed runs. Go allocations fell from 20.6 to
15.1 MiB. RSS is per process and excludes kernel table memory.

The five-second worker deadline also covers reading and compiling the
policy, updating DNS and reporting health. These measurements cover only
`Guard.Replace`. Overlapping grants and groups with many distinct VIPs
still require separate sets. Measure those policy shapes and end-to-end
refresh times before setting a tenant capacity target.
