# Local nftables kube-proxy experiment

The experimental [kind profile](../config/cluster/kind_cluster_nftables.yaml)
uses the same control plane and two workers as the local iptables profile.
Kubernetes still selects the Service backend and performs DNAT. MisoKube
checks the original VIP and actual backend in its own nftables table.
The default kind cluster, production preflights and release rehearsals
continue to use iptables kube-proxy.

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

## Local benchmark

The [Service guard](forwarding.md#what-happens-on-a-stream) now indexes
grants by original ClusterIP on requests and replies. The index applies
with either proxy mode. The comparison below separates the two changes.
The sequential guard came from `2928aa6`.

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
