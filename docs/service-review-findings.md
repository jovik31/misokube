# Evidence for automated tenant-aware dataplane isolation

The release tests exercise MisoKube's primary contribution by changing the
resources that determine access. After tenant enrollment and provisioning,
the tests create and remove workloads and Services through the virtual APIs.
MisoKube derives the corresponding dataplane permissions from host ownership
and live endpoints. The tenant isolation checks require no separate
`NetworkPolicy` manifests.
[Provisioning fixture](../hack/e2e/kind-release-provision.sh) ·
[Workload fixture](../hack/e2e/vcluster-scale.py) ·
[Architecture](vcluster-service-specification.md#automated-tenant-aware-dataplane-isolation) ·
[Threat model](threat-model.md) · [Evidence limits](#scope-of-the-evidence)

## What the tests establish

The table describes the [archived release](#qualified-kind-release).
Its L2 case exercised kernel expiry. The current runner also requires
[active policy withdrawal and scheduling recovery](vcluster-service-specification.md#worker-eligibility-and-attachment).

| Question | Change exercised | Observed result |
| --- | --- | --- |
| Who determines ownership? | Two tenants created identically named Services. A tenant supplied a misleading tenant label that reached the host. | The host Services had distinct UIDs and VIPs. The registered owner retained access and the foreign client was denied (S11, S12). |
| Does isolation cover both paths? | Clients addressed Pods directly and through ClusterIP, on the same worker and across workers. | Owner probes succeeded. Foreign TCP and UDP probes produced no matching backend payloads (D1, S1–S3). |
| Does access follow the Service? | A tenant deleted a virtual Service. | The agent removed the VIP from the guard. The original backend logged neither the TCP nor the UDP probe to the former VIP (S8). |
| Can old permission survive address reuse? | A new Pod UID acquired a former backend IP under the same Service. | The generation advanced on both placements. The original TCP stream stayed closed while new TCP and UDP requests succeeded (L1). |
| What happens when state goes stale? | One worker lost API access beyond the lease. A separate test deleted a bound Namespace with a running backend. | The isolated worker stopped forwarding the tested traffic and recovered on reconnection. During teardown, direct access stopped while the backend was still running (L2, L4). |

The acceptance runner checks successful same-tenant traffic around denial
probes and matches unique application payloads to backend logs. This catches
both a broken positive path and a request that reached a backend whose reply
was lost. The claim covers managed IPv4 TCP and UDP Pod traffic and supported
selector-backed ClusterIP Services within the host and underlay trust boundary.
[Acceptance cases](vcluster-service-specification.md#acceptance-checks) ·
[Trust assumptions](vcluster-service-specification.md#deployment-trust-boundary)

### Independent receiver check

Run `bash hack/e2e/test-ebpf.sh` on a disposable Linux amd64 Docker host.
[TestIntegrationReceiverDelivery](../pkg/ebpf/loader/receiver_integration_test.go)
attaches the Service-aware node ingress program to loopback in a container
with no external network. The test owns the only ingress filter and uses
private maps. It marks the source as remote and the destination as local.
No Pod filter can account for a denial in this setup.

| Receiver map state | UDP observation | TCP observation | Ingress counters |
| --- | --- | --- | --- |
| Current identities, same tenant | Expected payload arrives | New connection delivers the expected payload | Packets observed, zero drops |
| Current identities, different tenants | No datagram arrives | Dial and accept time out | Every observed packet drops |
| Same tenant, expired source identity | No datagram arrives | Dial and accept time out | Every observed packet drops |

The test restores a valid source and checks delivery on the same listener
after each denial. A timeout without an ingress packet and a matching drop
fails the test. The test logs the kernel program tag for comparison with
`tc filter show dev misokube-vxlan0 ingress` on a worker.

This checks the receiver decision for inner IPv4 packets. A matching tag
does not establish the worker's map contents or prove that a particular
denied packet reached its tunnel. Check live attachment, peer restrictions,
cross-worker delivery and established connections separately.

### Automatic withdrawal and recovery

In case S7 the client, Service and original backend stayed in place. The
test harness used host privileges to add an extra EndpointSlice to Blue's
Service. It advertised a Red Pod and carried an unrecognized manager identity.

```mermaid
sequenceDiagram
    participant H as Host API
    participant A as NodeAgent
    participant G as Service guard
    participant C as Blue client
    C->>G: TCP and UDP probes
    G-->>C: Blue backend replies
    H-->>A: Extra slice observed
    A->>G: Withdraw Blue grant
    C->>G: Repeat probes
    Note over G,C: Neither backend received a probe
    H-->>A: Extra slice removed
    A->>G: Restore verified grant
    C->>G: Repeat probes
    G-->>C: Blue backend replies
```

The NodeAgent logged `invalid_endpointslice_ownership`. The harness checked
the grant in nftables, the client result and both backend logs. Removing the
extra slice was sufficient to restore access. The operator never had to edit
an isolation rule.
[S7 fixture](../hack/e2e/vcluster-service.py) ·
[Endpoint validation](vcluster-service-specification.md#service-endpoint-identity)

## Host network checks at c3554aa

On 12 December 2026 a fresh kind cluster ran
[`c3554aa`](https://github.com/jovik31/misokube/commit/c3554aaba7d4a9c4a26658604163654c1578fca4)
with the worker policy changes and the UDP forwarding fix from `63cf39d`.
The cluster used Kubernetes 1.36.4, two workers, iptables kube-proxy and
the packaged Helm chart. The [readiness check](../hack/install/verify-production.sh)
passed tenant admission, cross-worker Pod IP access, Service access and DNS.

The [host fixture](../hack/e2e/service-policy.py) used two tenants assigned
to both workers. For local and remote backends, all 16 authorized TCP and
UDP requests over Pod IPs and ClusterIPs reached their destinations and
returned the expected replies. All 12 foreign-tenant probes through
ClusterIPs and addresses resolved from headless Services timed out with
no matching token in the intended backend log.

For these host-native Namespaces, both tenants could resolve a foreign
Service name. Knowing its address did not grant access. On both workers,
the clients received TCP and UDP answers through the host DNS Service.
Queries addressed directly to the CoreDNS Pods timed out. These checks
measure DNS reachability and workload delivery separately.

The same fixture in `--vip-reuse` mode denied all four held replies. It
reassigned a ClusterIP to a different tenant for TCP and recreated the
Service under the same tenant for UDP, once per backend placement. Each
case confirmed a new Service UID and successful traffic to the replacement
before releasing the old reply. Fresh TCP and UDP probes succeeded only
for the current owner.

In `--reply-revocation` mode, all four local and remote TCP and UDP
controls received the held reply with a valid grant. After withdrawal,
the fixture confirmed release at the backend, but none of the four
replies reached the client. Fresh Service requests failed while direct
Pod probes continued to succeed. Restoring the binding restored access.

These probes used host Kubernetes objects. The vCluster acceptance suite
and the larger worker lifecycle matrices below ran on earlier builds.

## Worker partition test on 12 December 2026

**All 21 [acceptance cases](vcluster-service-specification.md#acceptance-checks)
passed** on the revised working tree based on `9c823fc`. This was a
two-worker kind host with Kubernetes 1.36.4, iptables kube-proxy and
two vClusters at 0.37.8. The [runner](../hack/e2e/vcluster-service.py)
used separate fixtures for L2–L4 and the other 18 cases. In L1, new
backend UIDs reused the local and remote addresses under a higher Service
generation. The old TCP connections stayed closed and fresh TCP and UDP
probes succeeded. The larger traffic matrices below were not repeated.

L2 interrupted one worker's host API connection
while leaving forwarded Pod traffic available. The host accepted an
ordinary Pod in a bound Namespace. It denied both explicit and wildcard
tolerations for the policy taint, an update adding a toleration, and a
Pod claiming the native vCluster API selector. These server-side dry runs
checked the named admission policies even without a Pod tenant label.
After the suite, a separate StatefulSet rollout confirmed that the native
controller could recreate its API Pod with a new UID. The restored virtual
API returned its original `kube-system` Namespace UID.

| Observation on the two-worker build | What it establishes |
| --- | --- |
| Within 12.2 seconds of confirming the outage, the worker's nftables generation map had lost the disposable VIP and a still-valid VIP. The local CNI readiness probe reported stale policy. | The agent acted before fallback expiry. A source timeout alone cannot remove the unchanged VIP from that map. |
| TCP and UDP probes to the unchanged Service and both direct destinations failed. A healthy client sent probes past its worker's postrouting hook. The unchanged backend on the isolated worker logged neither payload. Healthy-worker controls succeeded. | The tested paths stopped delivering. The remote denial cannot be explained solely by a blocked reply or by stopping the sender. |
| At a heartbeat age of 30.97 seconds the policy label was still present. At 32.32 seconds it was absent and the NoSchedule taint was present. Kubernetes still reported the worker Ready and the tenant label remained present. | Policy eligibility changed independently of kubelet health and tenant membership. The leader checks periodically. The observer read the Node, Lease and Pod separately about every 1.3 seconds. |
| A Pod constrained to the affected hostname kept the stable tenant selector and tolerated the ordinary Kubernetes unavailable-node taints. It remained unbound with a scheduler `Unschedulable` condition. | New placement stopped without changing the Pod's tenant assignment. |
| After reconnection the test observed current grants and restored eligibility within 3.3 seconds. The same Pod UID became Ready there. The deleted VIP stayed denied. | Scheduling and forwarding recovered using current state. Recovery required no manual policy edit. |

These are sample times, with separate starting points for the outage,
heartbeat age and reconnection. Delivery before detection remains
unmeasured. An in-progress ADD crossing a fence was exercised with a fake
network in the [CNI tests](../internal/cniserver/request_test.go).
The live test exercised refusal by the local readiness probe, actual
scheduling and a successful post-recovery attachment.

In L3 the test kept the other worker stopped until the scheduling taint
appeared. Remote Service TCP and UDP returned within 90.2 seconds of the
start of that test, including the deliberate wait. Both vCluster APIs
responded and both bound backend Pods retained their UIDs. In L4 the
host veth went down and cross-worker TCP access stopped during Namespace
teardown while the backend container was still running.

**Why the test changed.** In an earlier three-worker rehearsal the host
ran out of inotify instances on a restart. The longer interruption exposed
a placement error. Kubelet rejected bound Pods with `NodeAffinity` when a
temporary readiness selector no longer matched. The revised controller uses
a [NoSchedule taint](vcluster-service-specification.md#worker-eligibility-and-attachment)
and keeps the tenant selector stable. Initial admission probes also caught
missing checks on Pods that relied on their Namespace for identity. Both
Pod policies now evaluate Namespace data during validation. L2 requires
the expected policy to deny each invalid request.

The earlier release results below remain specific to their revision.

## Qualified kind release

The release rehearsal built [9c823fc](https://github.com/jovik31/misokube/commit/9c823fcf3978d82a8ebc1d07cd1066fa272189a5)
with vCluster 0.37.8 and Kubernetes 1.36.4. The host used iptables kube-proxy.
The cluster started with three workers and provisioned three vClusters. The
worker membership checks temporarily added a fourth worker.

| Check | Result |
| --- | --- |
| vCluster acceptance | All 21 cases passed. Positive controls succeeded, and the denied application probes produced no matching backend payloads. |
| Traffic matrices | All 8,022 probes matched expectations across the three scenarios below. The baseline used 18 workload Pods and 12 workload Services. |
| Policy observability | The foreign-tenant Service case recorded 12 packets in the tenant-mismatch chain. The unallocated VIP case recorded 3 packets in the unknown-VIP chain. These are packet deltas for the probe windows. |
| Policy withdrawal and recovery | Held replies failed after withdrawal, and backend IP reuse invalidated old flows. The API partition check verified that a healthy worker forwarded probes to the isolated worker while the backend received neither after lease expiry. Worker restart and Namespace teardown passed. |
| Worker membership and storage | Graceful removal and recovery after fencing an abruptly lost worker both passed. The vCluster PVC restore recovered the earlier virtual API state. |

| Scenario | Phases | Expected allows | Expected denials | Mismatches |
| --- | --- | ---: | ---: | ---: |
| Three tenants on three workers | Baseline, one Service per tenant withdrawn, Services recreated | 1,422 | 936 | 0 |
| Graceful worker removal | Baseline, fourth worker joined, worker drained and removed | 1,716 | 1,116 | 0 |
| Abrupt worker loss | Baseline, fourth worker joined, lost worker fenced and removed | 1,716 | 1,116 | 0 |
| **Total** | **Nine traffic rounds** | **4,854** | **3,168** | **0** |

The harness checked client results and backend logs for 4,644 requests to
active workload Services, 2,280 direct Pod requests and 54 requests to
withdrawn VIPs. It also checked the client results for 696 DNS queries and
348 TCP connection attempts to virtual APIs.

In the worker tests the harness changed the requested worker count, joined
or removed a node and verified peer routes, assignment and connectivity.
In both removal scenarios, Kubernetes scheduled a replacement Pod on a
surviving worker. The Service kept its UID and VIP, and the replacement
answered TCP and UDP probes. These are functional checks on a single kind
host. The counts measure individual probes across the rounds.
[Traffic matrix](../hack/e2e/vcluster-scale.py) ·
[Worker scenarios](../hack/e2e/kind-worker-lifecycle.py)

The archive includes the exact source commit, image digest references, Helm
package and checksums, plus the test results, policy snapshots and logs. The
rehearsal and optional packet capture procedure are documented separately.
[Release rehearsal](production-install.md#rehearse-on-kind-with-a-local-registry) ·
[Acceptance and capture](vcluster-service-specification.md#acceptance-checks)

## Service VIP reuse

The release ran held-reply cases with local and remote backends. For cross-tenant
VIP reassignment, the old TCP reply was denied after the new tenant reached its
own backend. For same-tenant VIP reuse, the old UDP reply was denied after a
request proved the replacement grant was active. Fresh TCP and UDP then reached
the current backend only for the current tenant.

The separate grant-withdrawal fixture verified that each held reply worked
while its grant was active. After withdrawal, fresh requests and released
TCP and UDP replies were denied while the backend still answered direct probes.
[Generation handling](vcluster-service-specification.md#service-vip-reuse) ·
[Host-native test fixture](../hack/e2e/service-policy.py)

### Comparison with Cilium

The lifecycle pilot ran two repetitions per implementation on single-host kind
clusters with Kubernetes 1.36.4 and iptables kube-proxy. Cilium 1.20.5 used VXLAN,
cluster-wide same-tenant ingress policy and `toServices` egress policy, with
`kubeProxyReplacement` set to `false`. The MisoKube DaemonSet used a rebuild of
`9c823fc` with the working-tree CNI fixes.
Each cluster had three workers, two of which hosted the fixture. The fixture
created native host Pods and Services directly.
[Cilium Service-aware policy](https://docs.cilium.io/en/stable/security/policy/layer3/) ·
[Comparison fixture](../hack/e2e/service-policy.py)

| Held reply after ClusterIP reuse | Backend | MisoKube deliveries | Cilium deliveries |
| --- | --- | --- | --- |
| UDP, same tenant and backend | Same worker | 0/2 | 2/2 |
| UDP, same tenant and backend | Different worker | 0/2 | 2/2 |
| TCP, VIP reassigned to another tenant | Same worker | 0/2 | 1/2 |
| TCP, VIP reassigned to another tenant | Different worker | 0/2 | 1/2 |

Every case verified a new Service UID and successful traffic through the
replacement Service before releasing the held reply. Fresh TCP and UDP probes
then passed the owner and foreign-tenant controls in all 16 cases. One Cilium
UDP payload arrived from the backend Pod IP and the other three arrived from
the VIP. The MisoKube worker recorded a stale-generation drop during each of the
two sampled UDP cases in the repeat. In the TCP cases the held reply's recipient
was the original client in the original tenant.

The experiment covers the host dataplane. The qualified release above exercises
the vCluster control-plane integration.

### Isolation mechanisms and Service allocation

Service allocation tracking extends automated isolation to replies on
existing flows. The NodeAgent binds a grant to the host Service UID, the
tenant identity and, where available, the allocator's `IPAddress` UID. It marks
authorized conntrack flows with the allocation generation. Once the client
worker installs a replacement generation, an old tracked reply fails the
generation check even if the tenant, tested port, VIP and backend are reused.
Fresh flows still have to qualify under the replacement grant.
[Allocation identity and generation](vcluster-service-specification.md#service-vip-reuse) ·
[Kubernetes object UIDs](https://kubernetes.io/docs/concepts/overview/working-with-objects/names/#uids)

Kubernetes leaves the effect of NetworkPolicy changes on existing connections
to the implementation. For a selector-backed Service, Cilium's `toServices`
uses the Service's selector to derive authorization for endpoints. In the
same-tenant case above, the replacement selected the same backend under the
same policy. The two allocations therefore presented the same inputs to that
endpoint authorization. The measured distinction is that MisoKube also
checked the lifetime of the allocation authorizing the held reply.
[Kubernetes NetworkPolicy](https://kubernetes.io/docs/concepts/services-networking/network-policies/#networkpolicy-s-impact-on-existing-connections) ·
[Cilium Service-aware policy](https://docs.cilium.io/en/stable/security/policy/layer3/)

The matrix uses project documentation checked on 12 December 2026. The live
VIP reuse results come from the MisoKube and Cilium pilot above.

| System | Isolation boundary | Service handling relevant to allocation reuse | Evidence |
| --- | --- | --- | --- |
| MisoKube | The NodeAgent derives Pod and Service permissions from administrator-owned Namespace bindings, live Kubernetes objects and CNI attachments on shared workers. | The host Service and allocation UIDs participate in the generation the worker checks against tracked replies. | Source and live pilot. [Trust boundary](vcluster-service-specification.md#deployment-trust-boundary) · [Allocation binding](../internal/servicepolicy/allocations.go) |
| Capsule 0.15 | Tenant objects group Namespaces. Administrators can distribute NetworkPolicies and apply admission constraints to policy grants. | Packet enforcement and existing-flow behavior depend on the cluster network implementation. | Documentation. [Namespaces](https://release-0-15.projectcapsule.dev/docs/tenants/namespaces/) · [Replications](https://release-0-15.projectcapsule.dev/docs/replications/) · [Network rules](https://release-0-15.projectcapsule.dev/docs/rules/enforcement/network/) |
| Cilium 1.20.5 | A `CiliumClusterwideNetworkPolicy` can select tenant endpoints across Namespaces. | For selector-backed Services, `toServices` derives an endpoint selector. The tested policy permitted the held same-tenant UDP payload after replacement in four of four attempts. | Documentation and live pilot. [Cluster-wide policy](https://docs.cilium.io/en/stable/security/policy/kubernetes/) · [Service matching](https://docs.cilium.io/en/stable/security/policy/layer3/) |
| Calico 3.33 | `GlobalNetworkPolicy` applies ordered rules to selected endpoints across Namespaces. | Calico can reference a Service by Namespace and name with the Kubernetes datastore. Its Linux conntrack guidance describes previously allowed flow state persisting after a policy change. | Documentation. [Global policy](https://docs.tigera.io/calico/latest/reference/resources/globalnetworkpolicy) · [Service rules](https://docs.tigera.io/calico/latest/network-policy/policy-rules/service-policy) · [Conntrack](https://docs.tigera.io/calico/latest/reference/host-endpoints/conntrack) |
| Antrea 2.7.0 | `ClusterNetworkPolicy` applies cluster-scoped rules to selected endpoints. | With Antrea Proxy, `toServices` refers to a Service by Namespace and name and matches its ClusterIP, port and protocol. Antrea Proxy also has a stale UDP Service conntrack cleanup feature enabled by default in this version. | Documentation. [Antrea policy](https://antrea.io/docs/v2.7.0/docs/antrea-network-policy/) · [UDP cleanup](https://antrea.io/docs/v2.7.0/docs/feature-gates/#cleanupstaleudpsvcconntrack) |
| Kube-OVN 1.18.x | Custom VPCs use separate OVN logical routers and independently configured subnets and policies. | `SwitchLBRule` provides VPC-local load balancer addresses that can overlap across distinct VPCs. This supports a network boundary around VIPs. | Documentation. [VPC and load balancing rules](https://kubeovn.github.io/docs/v1.18.x/en/vpc/vpc/) |
| Canal | The documented Canal deployment combines Flannel networking with Calico network policy enforcement. | The composition uses Calico for the policy applied to traffic. Service lifecycle behavior depends on the deployed Service and policy datapaths. | Documentation. [Canal installation](https://docs.tigera.io/calico/latest/getting-started/kubernetes/flannel/install-for-flannel) |
| vCluster 0.37, shared nodes | Each tenant has a virtual control plane. Synced workloads share a host pod network and rely on host CNI policy enforcement. | The syncer projects enabled objects, including Services, into the host. The host network implementation determines packet enforcement. | Documentation. [Shared-node isolation and sync](https://www.vcluster.com/docs/vcluster/overview/isolation) · [vCluster policy configuration](https://www.vcluster.com/docs/vcluster/configure/vcluster-yaml/policies/) |

The same-tenant UDP case supports a difference against the tested Cilium
configuration. Antrea's documented UDP cleanup is a relevant comparison for
the same fixture. An implementation can achieve the observed outcome through
allocation-aware checks or timely removal of stale flow authorization. The
lifecycle pilot establishes the MisoKube result for the tested IPv4 paths and
the tested Cilium policy configuration.

## Scope of the evidence

The tested property is automated isolation for managed IPv4 Pod and
selector-backed ClusterIP traffic. Once an operator enrolls a tenant, the
NodeAgent updates the permissions when Pods and Services change. The
operator does not need to maintain a separate isolation policy for each
tenant or application. The [threat model](threat-model.md) defines the
trust assumptions and the delivery observations that would disprove this
claim.

| Property | Evidence | Limits |
| --- | --- | --- |
| Tenant membership | Host registration and admission, unit tests of CNI binding after Pod label changes, live S12 for a Service label, and L2 admission checks. | Effective host permissions and admission exemptions depend on the deployment. The live cases cover only the tested changes. |
| Cross-worker delivery | [Identity checks](threat-model.md#how-the-checks-compose), [isolated receiver check](#independent-receiver-check), D1, S3, L2, routes and forwarding database checks. | The host and restricted underlay are trusted. A denial at the sender cannot demonstrate rejection at a deployed receiver. The tests do not establish protection against every source impersonation, fragment or stale neighbor. |
| Shared and external paths | [Traffic coverage](threat-model.md#traffic-coverage), tenant DNS, host DNS opt-in, virtual API checks, and denial of host API and metrics access. | Host networking, external exposure and hairpin cases have limited coverage. Application authorization and side channels fall outside the network claim. |
| Service revocation | [Automatic withdrawal](#automatic-withdrawal-and-recovery) and the [Cilium comparison](#comparison-with-cilium). | The held replies targeted the original client. Neither configuration showed cross-tenant delivery in the pilot. The difference concerns the lifetime of an allocation. The comparison cannot establish that other systems lack an equivalent mechanism. |
| Churn and recovery | [Map layout](threat-model.md#what-protects-the-enforcement-state), [recovery behavior](vcluster-service-specification.md#reconciliation-and-recovery), L1–L4 and worker membership changes. | The runs do not establish behavior at capacity, full Tenant deletion and recreation, mixed-version recovery or IPv6 support. |
| Scope of evidence | Functional probes on a single kind host. | Probe counts measure coverage. They establish no production capacity or service-level guarantee. |

The [release procedure](production-install.md#rehearse-on-kind-with-a-local-registry)
and [acceptance matrix](vcluster-service-specification.md#acceptance-checks)
describe how to reproduce the checks. Each result applies to its recorded
build, topology and workload.
