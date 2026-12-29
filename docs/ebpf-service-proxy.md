# Tenant-aware Services without kube-proxy

This experimental mode targets fresh Linux amd64 IPv4 clusters. The
NodeAgent supplies Service selection, NAT and policy. The existing
`nftables` and `iptables` kube-proxy modes remain available. Automatic
detection still requires one of those two modes.

## Try it locally

Use a new kind name and a private kubeconfig. Keep the environment
variables set for every make invocation. The host needs Docker with BuildKit, kind,
kubectl, Go, OpenSSL and Python with PyYAML. Check the
[kind host requirements](production-install.md#kube-proxy-mode)
and the Docker host's inotify capacity before starting. On a disposable
Linux Docker host, the following matches the CI minimum until reboot.

```bash
if (( $(sysctl -n fs.inotify.max_user_instances) < 1024 )); then
    sudo sysctl -w fs.inotify.max_user_instances=1024
fi
```

```bash
export KIND_CLUSTER_NAME=misokube-ebpf
export KUBECONFIG="$(mktemp -d)/kubeconfig"
export MISOKUBE_KUBE_PROXY_MODE=none
make kind-e2e
make kind-e2e-fixtures
make kind-ebpf-service-test
make kind-service-revocation-test
make kind-service-vip-reuse-test
```

The kind renderer sets
`networking.kubeProxyMode` to `none`. Before installing the platform,
preflight rejects a standard kube-proxy DaemonSet or Pods with
`k8s-app=kube-proxy`. It cannot detect every third-party proxy or stale
NAT rule. Do not remove kube-proxy from a running cluster to try this mode.

For a source-built chart, use `network.kubeProxyMode: "none"`, the
cluster's configured Pod range and a reachable `network.kubernetesAPIIPv4`
on port 6443. Build the runtime images and chart from the same revision.
The installer supplies a direct API endpoint to the host-networked
components so that the NodeAgent can start before Service routing works.
The kind installer reads that endpoint from the Kubernetes EndpointSlice.

## Packet path

1. The existing Service watcher verifies Namespace ownership, local CNI
   attachments, Service allocations and ready EndpointSlice backends.
   It creates separate access groups for each tenant, shared DNS and
   the CoreDNS bootstrap grant. A group ID is local to one snapshot.
2. On the host side of a Pod veth, TC eBPF checks the source IP, interface
   and attached tenant. It looks up the VIP, protocol and port, then
   verifies that the source belongs to the corresponding group. The
   packet hash selects a one-based backend slot. TC clears any slot
   supplied by a Pod before selection.
3. On the first packet, the MisoKube nftables prerouting NAT chain at
   priority -100 maps the original tuple and slot to a backend address
   and port. Linux conntrack retains the choice and reverses the translation
   on replies. A Pod selected as its own backend uses hairpin masquerading.
4. The existing guard at priority -90 checks the original and translated
   tuples, live source lease, allocation generation and applicable local
   veth bindings. A missing slot leaves a new request untranslated and
   the guard drops it. Established connections still pass through policy
   checks on every packet.
5. The NodeAgent replaces the NAT and authorization rules together before
   swapping the eBPF map. During the short interval between updates, the
   current authorization rules decide which tuples may pass. Failed
   refreshes trigger policy withdrawal. The 45-second kernel lease bounds
   stale access if the agent stalls.

Host-network clients and external clients have no managed source veth.
Separate nftables chains handle their limited set of destinations, with
their own lease, backend verification and allocation generations.

## Coverage and limits

| Caller | Available destinations |
| --- | --- |
| Managed Pod | Same-tenant selector-backed IPv4 TCP and UDP ClusterIPs. Local traffic policy requires a verified local attachment. The registered vCluster API also exposes its HTTPS VIP. |
| Managed DNS client | Shared CoreDNS on port 53 under the existing Namespace rules. Registered vClusters require host DNS opt-in. Verified CoreDNS Pods can use the host API VIP. |
| Host network | Kubernetes API, CoreDNS, MisoKube webhook, Tenant API and the host-networked Metrics Server. |
| External client | Registered vCluster HTTPS NodePort on the primary node IPv4 InternalIP with cluster-wide external traffic policy. Restrict ingress to authorized networks. |

The supported paths use unfragmented IPv4. ClientIP session affinity,
general NodePort and LoadBalancer Services, external IPs, SCTP, IPv6
and topology-aware preferences are outside this first implementation.
Services requesting ClientIP affinity receive no translation. Headless
Services continue to use direct Pod routing.

Reserve packet mark bits 16–27 for the transient slot in addition to
bits 28–29 used by forwarding. Reserve conntrack mark bits 15–31.
The selector map holds up to 65,536 frontend and membership entries
combined, with up to 4,095 slots per frontend. A publication error
fences the worker. Keep the existing Pod, routing and policy limits in mind.

## Verification and recovery

The isolated tests require a disposable Linux Docker host with BPF
support. They use private network namespaces and temporary BPF maps.

```bash
make kind-node-image
bash hack/e2e/test-ebpf.sh
bash hack/e2e/test-service-proxy.sh
```

The isolated socket test uses synthetic Kubernetes objects, real CNI veths,
TC programs, nftables and conntrack. It checks TCP and UDP, hairpin routing,
tenant denial, protocol withdrawal, delayed replies, VIP reuse, unsupported
affinity, local-only routing, the host API and a registered HTTPS NodePort.

`make kind-ebpf-service-test` checks every kind node for absent kube-proxy
workloads and rules, active selector maps, NAT and filter priorities, TLS to
the API VIP and TCP and UDP DNS. It checks Service isolation from two
tenants. For each transport it sends 32 fresh flows to a two-worker
Service and 32 to a local-only Service. Backend logs must account for
every token exactly once, with no delivery to the wrong worker or tenant.

In a disposable lab, `make kind-ebpf-restart-test` also rolls the daemon
DaemonSet and repeats the distribution and isolation checks with the same
Pod UIDs. Full CI runs this variant, grant revocation and VIP reuse.
These tests use host-native tenants. They do not provision vClusters.

`make kind-connectivity-test` also checks general Internet access. The
HTTP probe requires a reachable upstream resolver for `example.com`.
Docker can translate the kind gateway's DNS address to a loopback socket.
The guard denies that unregistered DNAT path. If needed, use a reachable
upstream for this test domain in the disposable lab's CoreDNS configuration.
Keep the guard enabled.

On a test worker inspect `nft -t list table ip misokube_service` and
`bpftool map show pinned /sys/fs/bpf/misokube/tc/tc_svc_select`.
Compare the `pod_dnat` and `authorize_service_request` counters with the
drop counters and NodeAgent policy decisions. Check that the direct API
endpoint remains reachable if the worker has been fenced.

The control-plane NodeAgent supplies the admission webhook's Service
route. If that agent disappears and its host lease expires, fail-closed
admission can prevent Kubernetes from recreating the agent. Recovery
from this failure is unqualified. Keep this mode in disposable labs.
To remove the lab, confirm the cluster name and run
`make kind-cluster-delete` with the same environment.
