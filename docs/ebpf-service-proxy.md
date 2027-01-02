# Tenant-aware Services without kube-proxy

On a fresh Linux amd64 IPv4 cluster, set `network.kubeProxyMode` to
`none` to try the experimental Service datapath. The MisoKube NodeAgent
installs traffic control (TC) eBPF programs on every node, including
the control plane. They authorize traffic, choose backends, translate
requests and reverse the translation on replies. Pinned BPF maps hold
the flow state. TC also masquerades eligible outbound Pod traffic. This mode
installs no iptables or nftables rules.

Use a disposable cluster without another Service proxy or stale proxy
rules. Preflight rejects the standard kube-proxy DaemonSet and Pods
labelled `k8s-app=kube-proxy`. It cannot detect every conflicting proxy
or rule. In-place conversion is unsupported. The installer default
`auto` still expects [iptables or nftables kube-proxy](production-install.md#kube-proxy-mode).

## Try it locally

Use a new kind name and a private kubeconfig. The host needs Docker with
BuildKit, kind, kubectl, Go, OpenSSL and Python with PyYAML. Check the
[Docker host's inotify capacity](production-install.md#rehearse-on-kind-with-a-local-registry)
before starting. Keep these exports for all make commands.
The native programs use BPF v3 atomic instructions. The kernel must
support `bpf_for_each_map_elem` and running a TC program through
`BPF_PROG_TEST_RUN` for flow collection.

```bash
export KIND_CLUSTER_NAME=misokube-ebpf
export KUBECONFIG="$(mktemp -d)/kubeconfig"
export MISOKUBE_KUBE_PROXY_MODE=none
make kind-e2e
make kind-e2e-fixtures
make kind-ebpf-egress-test
make kind-ebpf-resilience-test
make kind-ebpf-service-test
make kind-service-revocation-test
make kind-service-vip-reuse-test
```

The kind renderer sets `networking.kubeProxyMode` to `none`. The installer
reads the host API endpoint from the Kubernetes EndpointSlice. For Helm,
build the chart and images from the same revision. Supply the cluster's
`network.clusterPodCIDR`, a reachable `network.kubernetesAPIIPv4` on TCP
6443 and `network.tenantKubeconfigHost` alongside `network.kubeProxyMode: "none"`.
The bootstrap job, NodeAgent, orchestrator and Tenant API reach the host
API directly so they can start before VIP routing works.

## Supported paths

| Caller | Available destinations |
| --- | --- |
| Managed Pod | Same-tenant selector-backed IPv4 TCP and UDP ClusterIPs. The registered vCluster API also exposes its HTTPS VIP. |
| Managed DNS client | Shared CoreDNS on port 53 under the Namespace rules. Registered vClusters require host DNS opt-in. Verified CoreDNS Pods can use the host API VIP. |
| Host network | Kubernetes API, CoreDNS, MisoKube webhook, Tenant API and the host-networked Metrics Server. |
| External client | Registered vCluster HTTPS NodePort on the primary node IPv4 InternalIP with cluster-wide external traffic policy. Restrict ingress to authorized networks. |

Only unfragmented IPv4 TCP and UDP are supported. General NodePort and
LoadBalancer Services, external IPs, SCTP, IPv6 and topology-aware
preferences are outside this implementation. Headless Services use
direct Pod routing. Keep workers and the VXLAN underlay trusted.

## Packet path

1. The NodeAgent checks Namespace ownership, local CNI attachments,
   Service allocations and ready EndpointSlice backends. It publishes
   one snapshot of sources, grant groups, VIPs, backend slots and
   allocation generations by swapping the inner map of `tc_svc_select`.
2. On the host side of a Pod veth, TC verifies the source IP, interface
   and tenant. The VIP, protocol and port identify a frontend. Its grant
   group determines which sources can use it. A new flow hashes to an
   eligible backend unless a valid ClientIP binding selects one.
   `internalTrafficPolicy: Local` requires a verified local attachment.
3. TC claims a distinct source port, records both directions in
   `tc_svc_fwd` and `tc_svc_rev`, and rewrites addresses, ports and
   checksums. A local Pod backend receives the packet directly. Remote
   Pods use VXLAN. Hairpin traffic and external NodePort requests use
   source NAT, so a backend can see a node or tunnel address.
4. Requests and replies must still match the active lease, flow mapping,
   backend grant, allocation generation and applicable veth bindings.
   Replies to Pod clients also require current source membership. A
   delayed reply cannot regain access just because its flow is cached.
5. The NodeAgent checks the pinned maps, route and hook identities when
   renewing the Service lease. The 45 seconds start before the API read.
   The Service and direct Pod policies share the same absolute deadline.
   Expiry blocks Service traffic even if the agent is unable to withdraw it.

Host clients and external clients have separate grants. A unicast
Service CIDR route via `lo` sets the node IP as preferred source and the
MTU to 1450. TC ingress on `lo` handles host requests. Verified host
replies return through loopback so reverse-path filtering can stay on.
Ingress on the node IP and default-route interfaces handles registered
NodePorts and replies from the underlay.

## NodeAgent recovery

The native DaemonSet uses two independent checks on the local Unix socket.

| Probe | Meaning | Response to failure |
| --- | --- | --- |
| `/daemon --check-ready` | The worker can admit new Pod attachments. | Kubernetes marks the Pod unready. |
| `/daemon --check-live` | The process answers and its local reconciliation work is progressing. | After startup, three consecutive failures cause kubelet to restart the container. |

Both startup and liveness use `--check-live` every five seconds with a
two-second timeout. Startup allows 36 failures for the socket to become
available. Once the Service loop starts, a 15-second stall fails liveness.
The same threshold covers an active local routing or endpoint reconciliation.
Waiting for informer sync, a Node metadata write or free endpoint capacity
does not run those local timers. A failed policy refresh that returns to the
loop still counts as progress.

For a transient connection error, throttling or a temporary API server
failure during the read-only part of a snapshot, the native watcher blocks
new CNI ADDs and can retry the entire read once within the original
five-second window. The existing policy keeps its original expiry during
the retry. Only a successful refresh can renew it. A changed worker
identity, a failed attachment reconciliation or a publication error
skips the retry. An unsuccessful refresh triggers withdrawal of the
Service and direct grants, DNS permissions and scheduling heartbeat.

After two consecutive failures verifying or publishing pinned native
state, including a lost Service route or TC hook, the agent exits.
Kubelet restarts it in the same Pod. Startup first blocks grants, then
restores the owned hooks, route and surviving flow state. Conflicting
routes or filters may require operator intervention. Inspect
`kubectl logs -p` for the previous container's error and verify the
[current node state](#inspect-a-node).

Restarts can interrupt new connections and packets on existing sockets.
Pinned mappings can survive when both ends, their grants and the map
entries are still valid. Repeated failures can trigger kubelet backoff
longer than the remaining lease. Applications should retry failed requests.

## Outbound Pod masquerading

Set `network.clusterPodCIDR` to the entire cluster Pod range. The daemon
reads it from `CLUSTER_POD_CIDR` or `--cluster-pod-cidr`. Omitting the
optional daemon setting leaves Pod addresses unchanged for routed networks.

1. The Pod veth checks the current source identity and egress permission.
   Enrolled native Pods and infrastructure keep their ordinary egress
   access. A registered vCluster syncer has only its verified direct TCP
   API exception. Masquerading grants no additional access.
2. Linux selects the outgoing interface and applies forwarding policy.
   The `misokube_svc_masq` TC egress hook on the uplink rechecks the
   source and translates eligible Pod traffic leaving the cluster Pod
   range to the node's primary IPv4 InternalIP. TCP and UDP get a distinct
   source port. ICMP echo gets a translated identifier. Host traffic,
   Pod-to-Pod traffic and node-local delivery retain their existing paths.
3. TC ingress on the uplink checks the reverse mapping, current policy,
   Pod attachment, generation and tenant before restoring the original
   destination and delivering the reply to the Pod. Service and outbound
   translations share the port allocator, tenant budgets and expiration
   rules. ICMP echo uses the UDP idle timeout.

Use unfragmented IPv4 TCP, UDP or ICMP echo. Unsupported outbound
protocols and fragments are dropped on the managed uplinks. ICMP errors
including path MTU feedback are not translated. Verify MTUs and return
routes before deployment. The agent attaches to the primary node IPv4
interface and main-table default-route interfaces. Use networks where
outbound and return traffic traverse these links and the primary IPv4
address is routable. Additional policy-routed uplinks are outside this
configuration. Avoid other Pod SNAT rules that run before TC egress.

Fresh native installs and normal restarts need no iptables invocation.
When upgrading an older native installation, the daemon fences the old
policy and removes only its tagged `misokube-pod-egress` rule for the
configured Pod CIDR. Keep the CIDR unchanged during this upgrade. Existing
connections translated by netfilter have no eBPF mapping and may need to
reconnect. Deployments with kube-proxy keep the original iptables rule.

## Flow lifetime

Only an initial TCP SYN or a UDP datagram can create a mapping. A SYN
retransmission keeps its translation while the backend and grant remain
valid. A fresh TCP connection can reuse its client port. If an endpoint
disappears, the next authorized UDP datagram on the same socket can select
a new backend. TCP applications must reconnect after backend loss.
An ACK or data segment cannot create a connection to a different backend.

TC checks expiry on each packet using time since the last accepted packet
in either direction. A FIN closes one direction. The peer can finish
sending and the final ACK can still pass. A reset blocks further traffic
on that mapping immediately.

| Observed state | Idle limit |
| --- | ---: |
| TCP opening, no reply | 60 seconds |
| TCP active, reply seen | 2 hours |
| TCP half-closed, one FIN | 5 minutes |
| TCP closing, both FINs | 30 seconds |
| TCP reset, retained for cleanup | 5 seconds |
| UDP | 120 seconds |

Every 15 seconds the NodeAgent runs an unattached BPF program that
rechecks expiry and removes idle forward mappings. Once it observes a
missing or superseded pair, it reserves the old reply tuple for another
120 seconds. During this interval TC rejects delayed replies even if
the reverse LRU entry disappears. The agent adopts surviving reverse
mappings at startup without shortening an existing hold.

These are bounded protections. A new TCP mapping remembers the preceding
SYN sequence number when replacing a live mapping and checks client close
packets against cumulative backend acknowledgments. Endpoints still
handle TCP sequence windows and retransmission. Very late packets may
be indistinguishable after the reservation expires and a tuple is reused.

### Affinity and capacity

For selector-backed tenant ClusterIPs, `sessionAffinity: ClientIP` defaults
to 10,800 seconds. Set `sessionAffinityConfig.clientIP.timeoutSeconds` to
1–86,400 to override it. Infrastructure and NodePort paths do not support
affinity. Each binding includes the client IP and veth index, VIP, protocol,
port and allocation identity. TC resolves the cached backend against the
current eligible Pods. A slot reorder or agent restart can preserve a
binding. Timeout, eviction, a new attachment or allocation, or backend
removal can change it.

The selector snapshot holds 65,536 entries total and supports up to 4,095
backends per frontend. Source memberships, frontend and backend records,
affinity indexes and infrastructure grants share that budget. An oversized
snapshot fails publication.

Each of `tc_svc_fwd`, `tc_svc_rev`, `tc_svc_return` and `tc_svc_affinity`
is a 65,536-entry LRU map per node. Eviction can interrupt connections
before their idle limits. The non-evicting `tc_svc_ports` map holds up
to 131,072 active and retiring reply tuples per node. These limits are
shared across tenants. The translator probes up to 64 candidates. Ordinary
traffic uses 10000–27999. Verified Pod infrastructure and host traffic
first try 32 ordinary candidates. If those are taken they try 32 more
in 28000–28999 and 29000–29999 respectively. These ranges apply per
translated source address, backend address and port, and protocol.
The translator drops a new request if it cannot claim a unique tuple.
Heavy churn can exhaust reservations before the next cleanup.

### Per-tenant limits

Each node applies the same two ordinary admission limits to every tenant.
The defaults allow one tenant to use up to an eighth of each node-wide
map's nominal capacity for forward flows and reservations.

| Resource | Default | Helm value | Installer and kind environment variable |
| --- | ---: | --- | --- |
| Active Service and masqueraded flows | 8,192 | `network.serviceTenantFlowLimit` | `MISOKUBE_SERVICE_TENANT_FLOW_LIMIT` |
| Active and retiring port reservations | 16,384 | `network.serviceTenantReservationLimit` | `MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT` |

Use 1–65,535 flows and at least as many reservations, up to 131,071.
Leave room for churn while old ports are held. Changing the settings
requires a NodeAgent rollout. Lowering a ceiling preserves existing
connections and blocks admissions that need more of that resource.

Pod requests, including shared DNS, count against the verified source
tenant in `tc_podIDs`. External vCluster NodePorts count against the
registered backend Pod's tenant. The full tenant name identifies the
account across policy changes and agent restarts. Host-originated
Service traffic is exempt. Direct Pod connections use separate policy.

### DNS and API capacity

The following thresholds apply to new translations. Each request must fit
both its tenant's budget and the combined tenant usage on its node.

| Scope | Ordinary flows | Ordinary reservations | Additional infrastructure flows | Additional infrastructure reservations |
| --- | ---: | ---: | ---: | ---: |
| One tenant, default settings | 8,192 | 16,384 | 256 | 512 |
| All tenants on a node | 57,344 | 114,688 | 4,096 | 8,192 |

Both classes count toward the same totals. For example, with 64 flows
configured, a tenant using 64 ordinary flows can still open a new DNS
connection. At 65 flows it cannot open an ordinary connection until its
usage falls below 64. The extra amounts are fixed, including for custom
tenant limits. They never override the combined node ceilings.

Only the verified shared DNS Service, CoreDNS access to the Kubernetes API,
Pod access to a registered vCluster API Service, and the syncer's exact
direct API exception can use the additional capacity. The NodeAgent
marks eligible Pod frontends in the same snapshot as the grants. No
port number by itself qualifies. External NodePorts and ordinary outbound
masquerading use the ordinary limits. Host requests remain exempt.

Each admitted translation uses one flow slot and one reservation.
Replacing it for the same tenant transfers the flow slot and claims
another reservation. Transfers require usage at or below the applicable
flow limit. If admission fails, the existing mapping stays in place.
Replacement removes the old reverse entry immediately. Collection removes
broken or expired pairs and returns flow slots. The old port reservation
alone blocks late replies and stays charged during the 120-second quiet
period, even if the VIP or NodePort is reassigned to another tenant.

These are admission thresholds on shared maps. The final 4,096 flow
slots and 8,192 reservations provide room for host traffic and concurrent
updates. Host traffic, LRU eviction, port contention, or exhaustion of
the shared infrastructure reserve can still interrupt requests. The limits
do not cover affinity entries, direct-traffic return grants or selector rows.

## Inspect a node

To monitor lease health, recovery events, map occupancy and quota
pressure over time, export `MISOKUBE_SERVICE_METRICS_PORT=9965` before
`make kind-e2e`. [NodeAgent metrics](../examples/monitoring/README.md)
are available on each node's loopback interface. For individual flows,
use `/daemon --service-status`.

In kind, select the agent on the affected node. Use `default` for the local
make deployment or `misokube-system` for Helm.

```bash
platform=default
node="${KIND_CLUSTER_NAME}-worker"
agent=$(kubectl -n "$platform" get pods -l app=daemon \
  --field-selector "spec.nodeName=$node,status.phase=Running" -o name)
kubectl -n "$platform" exec "$agent" -c daemon -- /daemon --service-status
docker exec "$node" ip -4 route show table main proto 197
docker exec "$node" tc filter show dev lo ingress
docker exec "$node" tc filter show dev eth0 ingress
docker exec "$node" tc filter show dev eth0 egress
```

The read-only JSON reports the `tc_svc_stats` map ID, lease activity and
configured duration, Pod VIP generations, source IPs, host frontends and
cached Pod flows with `tcpState` for TCP. Compare changes in
`authorize_service_request`, `drop_tenant_mismatch` and `drop_unknown_vip`
with NodeAgent logs and receiver evidence.
A cached flow can outlive its grant. Missing maps or failed reads make
the command fail.

The `tc_svc_life` counters distinguish `flow_created` and `flow_replaced`.
After traffic stops, check for increases in `flow_expired`, followed by
`port_released` after the hold. `port_probes_exhausted` counts searches
that ran out of candidates. `port_reservation_failed` indicates a map
insertion error, including a full table. `flow_update_busy` counts
requests dropped during concurrent changes. Check NodeAgent logs for
`Service flow collection failed` if capacity does not recover.

`masqueradeFlows` lists each translated Pod client, external destination,
protocol and translated source. For ICMP echo the port field represents
the identifier, with zero for the external destination.

`tenantLimits` reports the configured ordinary limits. Under `tenantQuotas`, look up
the tenant name to see `flows`, `reservations`, `flowDrops` and
`reservationDrops`. The `nodeQuota` field reports the ordinary limits,
usage and drops for all tenant traffic on this node. A refusal at the
node limit increments only the node drop counter. Check
`tenantInfrastructureReserve` and `nodeInfrastructureReserve` for the
additional amounts. Drops count rejected packets, including retries.
Rising reservation drops with spare flow slots often indicate rapid
connection turnover. The agent rebuilds usage from pinned charges on
restart and retains drop counts for accounts with reservations. It
removes empty accounts during startup. When upgrading an earlier
proxy-free build, it adopts live translations whose owner can still be
identified. If the agent cannot verify the owner of an older active
mapping, it retires the mapping and the client must reconnect. Older
holds without an identifiable owner drain normally.

Look for `misokube_svc_host` on `lo` and `misokube_svc_edge` on each
underlay interface at TC ingress. Check `misokube_svc_masq` on those
underlays at TC egress. All use priority 19787 and handle `0x4d4b`. A
conflicting filter or a route for the same Service CIDR or a more
specific prefix can prevent startup. Check direct API reachability and resolve ownership
conflicts before restarting the affected agent to restore its hooks.
Verify a fresh lease and working API and DNS requests afterwards.

## Verification and recovery

On a disposable Linux Docker host with BPF support, run the isolated
kernel and socket tests in private network namespaces.

```bash
make kind-node-image
bash hack/e2e/test-ebpf.sh
bash hack/e2e/test-service-proxy.sh
```

The kernel tests exercise SYN reuse, half-closes, resets, idle expiry,
loss of either mapping, and recovery from two pressure cases. One fills
all 20,000 translated ports for a backend. The other fills the entire
node reservation map. The quota tests race 64 new connections against
an eight-flow limit, reassign a NodePort to another tenant, lower the
limits during recovery and check that missing pins cannot strand a charge.
The churn test rotates load across three tenants for 12 cycles and checks
3,843 translations. It advances flow timestamps to exercise expiry,
delayed replies, port reuse and complete cleanup without waiting for
each idle period.

The Service socket test uses synthetic Kubernetes objects and real veths,
TC programs and pinned maps. It checks TCP and UDP, hairpin routing,
tenant denial, protocol withdrawal, delayed replies, VIP reuse, ClientIP
affinity, local-only routing, the host API and HTTPS NodePort reuse.
It keeps a UDP socket open across endpoint and allocation changes.
It also checks TCP, UDP and ICMP echo against an external peer, including
permission withdrawal and Pod identity reuse, with empty netfilter rules.

`make kind-ebpf-egress-test` sends TCP and UDP from two Pods on one
worker using the same source port to a disposable Docker peer outside
the cluster. The receiver's observations must match the pinned translations.

Run `make kind-ebpf-resilience-test` only on a disposable two-worker
`misokube-*` kind lab with both tenants assigned and ordinary default
limits. It pauses a worker's NodeAgent, waits for automatic replacement,
then removes that worker's owned Service route and checks its restoration.
Two tenants continuously open TCP and UDP sockets to remote backends.
The test reports timeouts, checks the original TCP sessions and requires
fresh TCP and UDP replies after each recovery. Full CI runs this test.

`make kind-ebpf-service-test` checks each node for absent kube-proxy
workloads and netfilter Service rules, active maps, TC hooks, a live
lease, TLS to the API VIP and TCP and UDP DNS. For each transport it
sends 32 fresh flows to each of three Services with cluster-wide,
local-only and ClientIP routing. Backend logs must account for every
token exactly once, with no delivery to the wrong worker or tenant.
One connected UDP client follows a selector change across workers.
`make kind-ebpf-restart-test` also keeps a cross-worker TCP connection
open while rolling the DaemonSet and repeats distribution and isolation
checks with the same Pod UIDs and ClientIP selections. Full CI runs
this variant, grant revocation and VIP reuse.

To exercise quota isolation, start a separate disposable lab with small limits.
The test fills one tenant's budget, checks established sockets and new
connections for the second tenant, and requires fresh UDP and TCP DNS
answers for the saturated tenant. It repeats after a worker agent restart.
To check the worker's metrics against the pinned counters as well, export
`MISOKUBE_SERVICE_METRICS_PORT=9965` before running these commands.

```bash
export KIND_CLUSTER_NAME=misokube-quota
export KUBECONFIG="$(mktemp -d)/kubeconfig"
export MISOKUBE_KUBE_PROXY_MODE=none
export MISOKUBE_SERVICE_TENANT_FLOW_LIMIT=64
export MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT=96
make kind-e2e
make kind-e2e-fixtures
make kind-ebpf-quota-test
```

For the reservation test, wait until the first tenant's UDP flows
expire, about 135 seconds after the first run. Confirm in
`--service-status` that more than 32 reservations are still held and
the flow count is near zero. During that hold run
`python3 hack/e2e/kind-tenant-quota.py --context "kind-$KIND_CLUSTER_NAME" --expect-reservation-limit`.
Append `--metrics-port 9965` if you enabled metrics on that port.
Unset both tenant limit overrides to restore the defaults in a new lab.

For Helm and two real vClusters, use a clean checkout with Helm and
Docker Buildx in addition to the tools above. The release test creates
its own kind host and deletes it on exit.

```bash
MISOKUBE_KUBE_PROXY_MODE=none bash hack/e2e/kind-release.sh --services "$(mktemp -d)/results"
```

This is the `ebpf-services` job in full CI. It checks external API access,
control-plane agent recovery and 17 Service, DNS and direct traffic cases.

### Scale and worker recovery

See [local kind results](benchmarks/ebpf-native-kind.md) for measured
latency, resource use and recovery observations.

The `ebpf-scale` and `ebpf-recovery` jobs use separate three-worker kind
hosts. Run these [release rehearsals](production-install.md#continuous-integration)
from a clean checkout. Each creates a new cluster, starts a local registry
on port 5005 and writes results to a new directory. Allow space for the
images and one persistent volume per virtual control plane. Run one
rehearsal at a time on a shared Docker host.

```bash
(
  set -e
  mkdir -p artifacts
  export MISOKUBE_KUBE_PROXY_MODE=none
  for n in 3 6 10; do
    MISOKUBE_SCALE_TENANTS="$n" bash hack/e2e/kind-release.sh --scale "artifacts/ebpf-scale-$n"
  done
  bash hack/e2e/kind-release.sh --recovery artifacts/ebpf-recovery
)
```

By default `--scale` provisions three vClusters. A manual **CI** dispatch
with `extended_scale` also runs six and ten on separate runners. All
profiles place a client and a backend per tenant on each worker. This
gives six workload Pods and four Services per tenant. Allow headroom for
the virtual API servers, DNS and storage helpers as well.

* **Traffic.** Every client checks its own Services, Pod addresses, API
  and DNS and verifies that foreign traffic is denied. Two rounds remove a
  Service per tenant, check the old VIPs and replace the backend Pod and
  Service. The test checks both replacement UIDs and repeats the matrix
  after restoration. See `traffic/{baseline,withdrawn,withdrawn-2,restored}.json`
  and `traffic/lifecycle.json`.
* **Timing.** During both rounds each tenant also targets a stable
  cross-worker Service with three fresh TCP and three UDP requests per
  second. Clients time requests inside their Pods. Each unique payload
  must return from the expected VIP and appear once at the intended
  backend. `traffic/continuous.json` reports attempts, failures, successful
  requests per second, TCP connect time and round-trip p50/p95/p99 in
  milliseconds. Rates sum the measured stream rates. These figures
  describe the offered load and include application processing. They
  do not establish maximum throughput or isolate kernel overhead.
* **Resources.** `traffic-metrics.json` and `worker-*-metrics.json` contain
  per-node time series and summaries. The sampler reads the original
  four kind containers at start, approximately every five seconds and at
  completion. CPU is measured in cores and memory in bytes across the
  whole node cgroup, including workloads and page cache. Map scans update
  every 30 seconds, so short spikes can be missed. Check
  `incompleteSamples`, `unhealthySamples` and collector timestamps alongside
  peak map occupancy and quota use. A run requires a complete sample and a
  CPU delta for every original node. Compare `pods-before.txt` and
  `pods-after.txt` from `--scale` for control-plane restarts. On Linux,
  `runnerMemory` includes available RAM, free swap and the ten-second
  memory stall percentages when the kernel exports them. These describe
  the machine running the sampler, which can differ from the Docker host.
* **Recovery.** Each mode joins a temporary fourth worker, validates the
  new agent's Service grants and metrics, and places a Deployment there.
  The graceful case drains that worker. The abrupt case stops it and
  waits for Kubernetes to report the loss before deleting the Node.
  `worker-{graceful,abrupt}/service-reschedule.json` records the backend
  move behind a stable Service. Both modes check TCP and UDP after the
  move and verify withdrawal of the removed Services. After abrupt loss
  a fresh worker with a new Node UID joins. The test restores four-worker
  placement and runs the matrix with new Pods and Services on the replacement.
  The storage test then restores a vCluster's PVC and checks its API state
  and grant withdrawal and recovery in `restore.log`. The worker tests
  verify traffic before and after the move. They do not measure the
  interruption while Kubernetes replaces a backend.

The CI job summary shows measured request rates, latencies and peak node
usage. It also flags a failed workload or changes to virtual control-plane
Pod identities, readiness or restart counts between snapshots. A failed
run may contain only partial measurements. To summarize local artifacts, use
`python3 hack/e2e/kind-scale-report.py artifacts/ebpf-scale-3`.

The control-plane NodeAgent supplies the webhook's Service route. When
its lease expires, ordinary Pod writes fail closed. The protected
[`misokube-system` admission configuration](production-install.md#upgrade-and-recover)
allows the trusted DaemonSet controller to recreate a matching agent.
The local installation in `default` lacks this recovery exception.

To repeat the outage on a disposable Helm lab, run
`python3 hack/e2e/kind-agent-recovery.py --disposable misokube-lab`
with the actual kind name and kubeconfig. The test removes the
control-plane agent from scheduling, waits for lease expiry and verifies
rejection of an ordinary Pod and a user-submitted agent copy. It restores
scheduling and verifies replacement, admission and DNS recovery.

To remove the local lab, confirm the cluster name and run
`make kind-cluster-delete` with the same environment. For a retained
host, follow the [drain and cleanup procedure](production-install.md#uninstall)
to remove the managed Service route, filters and pinned maps.
