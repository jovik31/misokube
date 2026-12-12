# MisoKube tenant network threat model

## What we protect

**MisoKube automatically enforces a tenant boundary for direct Pod traffic
and selector-backed ClusterIP Services on shared workers.** Once an operator
enrolls a host Namespace and provisions a vCluster, workload owners use
ordinary Pods and Services. The NodeAgent derives the permissions as those
objects change. The boundary requires no per-tenant or per-application
`NetworkPolicy` objects.

The security objective is to **prevent unauthorized delivery**. Suppose a
Red client knows the exact address and port of a Blue backend. Whether it
uses the Pod IP or the Service virtual IP (VIP), the Blue application must
receive none of Red's requests. A single matching request in Blue's log disproves the
claim, even if Red times out. The same rule applies in the other direction.
Revocation also protects the client from replies authorized by a retired
Service allocation. The state that makes these decisions trustworthy includes
host ownership records, Pod attachments, Service grants and the credentials
and kernel state used to maintain them.

The evaluated scope is unicast IPv4 TCP and UDP between managed workloads in
registered vClusters, on the same worker or across workers. The evidence
covers ordinary, unfragmented traffic. The model also considers what a
compromised workload could send beyond that evidence. The
[traffic coverage table](#traffic-coverage) identifies the gaps.

This is a network delivery property. Workloads of the same tenant can
communicate directly, even when a Service is removed. Separate controls
govern application authorization, storage, encryption, resource fairness,
and information shared through cooperating applications or side channels.

## Who can do what

| Actor or failure | Capabilities and consequences |
| --- | --- |
| Malicious tenant administrator | Controls its virtual API within its granted rights. Can choose names, metadata, selectors and ports, create and delete resources repeatedly, and know foreign addresses. Its requests can reach host admission through the syncer. |
| Compromised tenant Pod | Runs arbitrary code with the Pod's actual privileges and credentials, opens connections, controls payloads and timing, and may attempt source impersonation. Include raw packets wherever the runtime permits them. The tenant can control both the workload and its virtual API. |
| Failing platform component | An API partition, delayed observation, restart, stale endpoint, IP reuse or worker loss may leave honest components with different views. These failures are in scope. Loss of connectivity can be a safe outcome. |
| Compromised worker or kernel | Can alter forwarding, read local traffic or impersonate a trusted peer. Local enforcement and the trust peers place in that node are lost. Fence the worker and reassess affected tenants and credentials before readmission. |
| Compromised CNI or NodeAgent | Can change attachments or kernel enforcement. The agent also has cluster-wide Node patch permission. Treat compromise as a platform incident with possible effects beyond that worker. |
| Compromised host administrator, provisioner, host API, admission controller or syncer | Can change trusted inputs or exercise host privileges within its authority. Suspend the claim for affected boundaries, contain the component and re-establish ownership and policy from trusted state. |

The first three rows define the adversaries and failures the design must
handle. The remaining rows describe loss of a trust assumption. A process
crash and malicious control of that process have different consequences.

## Where trust changes

```mermaid
flowchart TD
    U["Tenant controls virtual resources"] -->|Virtual API| S["Trusted syncer"]
    O["Platform operator"] -->|Enroll and provision| H["Host API and admission"]
    S -->|Projected objects| H
    H -->|Bindings and live objects| A["Privileged NodeAgent"]
    K["Kubelet and CNI"] -->|Local attachment| A
    A -->|Install checks| W["Client worker kernel"]
    P["Untrusted client Pod"] -->|Pod veth| W
    W -->|Local delivery| L["Local backend"]
    W -->|VXLAN on restricted underlay| R["Receiving worker kernel"]
    R -->|Verified delivery| B["Remote backend"]
    classDef tenant fill:#fff1cf,stroke:#9b6200,color:#392800
    class U,P,L,B tenant
```

The tenant controls the application boxes in amber. The privileged components
between them enforce the boundary. The receiving worker maintains its own
identity state. [Request and reply packet walks](vcluster-service-specification.md#control-plane-and-packet-path)

### Conditions for applying the claim

| What the operator must establish | What to verify |
| --- | --- |
| Host authority stays with the platform | Tenants receive only their virtual kubeconfig. Keep the HTTPS Tenant API provisioning token and host credentials with operators. Check effective host RBAC, including impersonation, workload creation, EndpointSlices, Node metadata and admission configuration. The provisioner can manage sensitive objects inside enrolled Namespaces. |
| Registration and workload restrictions are enforced | Use a dedicated host Namespace per vCluster. Verify the Namespace, Service, native API Pod and worker eligibility policies, their Deny bindings, the Pod CREATE webhook, its CA and effective host Pod Security Admission. Check exemptions for the syncer and target Namespace. Review existing Pods and tolerations before enrollment. |
| Workers retain exclusive control of enforcement | Use the MisoKube CNI and Service-aware traffic control (TC) programs on every participating Linux worker, with iptables kube-proxy. Keep host networking, host mounts, BPF administration, the CNI socket and host network administration outside tenant control. Verify no competing rules overwrite reserved marks or detach hooks. |
| Underlay and platform ingress are restricted | Allow VXLAN only between participating workers with source anti-spoofing enforced by infrastructure. Limit virtual API NodePorts to authorized client networks and enforce API authentication. Fence lost workers before deleting their Node records or reusing addresses. |

**Legacy Namespaces matter to this claim.** In an unbound host Namespace,
[tenant resolution](../pkg/tenantmeta/metadata.go) can fall back to a Pod
label. Untrusted users must have no path to create workloads there. Confirm
that the syncer can project workloads only into its authorized host scope.

The [enrollment script](../hack/install/enroll-tenant.sh) defaults to
Baseline and preserves Restricted enforcement. A Namespace label alone
cannot establish the effective runtime privileges. Check actual capabilities
and exemptions. Treat host API access through a service account with the
same care as access through a user account.
[Kubernetes Pod Security Standards](https://kubernetes.io/docs/concepts/security/pod-security-standards/) ·
[Admission exemptions](https://kubernetes.io/docs/concepts/security/pod-security-admission/#exemptions) ·
[RBAC guidance](https://kubernetes.io/docs/concepts/security/rbac-good-practices/) ·
[Provisioner permissions](../tenant-api/tenant-api/deploy/rbac.yaml) ·
[Installation checks](production-install.md)

## Security invariants

An invariant is a condition that must hold every time the system authorizes
the relevant operation. **Current** means the unexpired state installed on
the deciding worker. Kubernetes object changes take time to reach workers.

| ID | Required property | Observation that violates it |
| --- | --- | --- |
| I1 | The registered host Namespace determines the tenant. A workload's metadata cannot transfer membership. | A Pod or Service label change alone gives Red a Blue attachment, direct identity or Service grant. |
| I2 | A managed workload request must originate on the interface assigned to its source IPv4 address. | A request with another Pod's or a worker's source identity is accepted from a tenant veth. |
| I3 | Direct delivery requires matching, unexpired tenant identities for both Pods. For ordinary remote workload requests, the receiver also validates the remote source and local destination. | A foreign payload reaches a local or remote Pod, or a worker forwards a direct pair after its identity lease expires. |
| I4 | For an ordinary Service the client, Service and backend share an owner. The original VIP, protocol and port and the actual translated backend IP and port must match a verified grant. | A foreign client reaches the backend, or a request reaches an endpoint absent from the installed grant. |
| I5 | A tracked Service reply must match an active grant and the allocation generation at the client worker. | A held reply released while the grant is absent or after publication of a replacement generation reaches the client, even when the new Service uses the same address. |
| I6 | A failed authoritative read cannot renew any policy lease. On failure the agent closes admission and attempts to withdraw direct, Service and shared DNS permissions. | A failed read extends a lease, the agent skips withdrawal, or a stale rule still forwards after its deadline. |
| I7 | Registered workloads need explicit authorization for shared platform paths. The verified control-plane syncer's host API permission is specific to its source and endpoint. | An ordinary tenant Pod gains the syncer's access, uses the shared host resolver without opt-in or reaches another tenant's virtual API VIP. |
| I8 | A new non-default tenant Pod must select its assigned workers and cannot tolerate the reserved NoSchedule taint. ADD requires live verification of worker eligibility and Pod ownership during one continuous interval of local readiness. | Admission omits the tenant selector or permits a tenant to tolerate the policy taint, a replacement inherits eligibility from an old UID, or ADD succeeds despite a failed check or intervening loss of readiness. |

### How the checks compose

1. **Establish authority (I1).** The host Namespace label
   `misokube.com/tenant` and annotation `misokube.com/vcluster` must agree.
   Admission prevents reassignment of a registered Namespace. The Pod
   webhook runs on creation. Workload labels may change later. CNI ADD
   checks the Pod UID, binding and worker assignment, and the policy
   compiler independently resolves ownership. On restart the NodeAgent
   reconciles surviving allocations by Pod UID.
   [Namespace policy](../config/admission/vcluster-namespace.yaml) ·
   [Webhook](../internal/webhook/registration.go) ·
   [CNI ADD](../internal/cniserver/request.go) ·
   [Recovery](../cmd/daemon/tenant.go)
2. **Check the sender and receiver (I2–I3).** Pod-veth TC matches the
   source address to the ingress interface. The shared VXLAN uses network
   identifier (VNI) 100 and UDP 4789 by default. All tenants share this
   VNI. For an ordinary request to a known local Pod, the receiving TC
   program checks the inner addresses, remote and local roles, tenant
   equality and identity leases.
   Trusted host-forwarded traffic has a separate check on the peer tunnel
   endpoint's IP and MAC addresses.
   These checks provide no cryptographic authentication of the outer sender.
   [Pod TC](../pkg/ebpf/bpf/tc_router.c) ·
   [VXLAN TC](../pkg/ebpf/bpf/node_router.c) ·
   [Lease checks](../pkg/ebpf/bpf/service_reply.h)
3. **Check the actual Service destination (I4–I5).** The client worker's
   nftables guard runs after kube-proxy destination NAT. It checks the
   original Service and selected backend together. The generation changes
   when the Service allocation changes or a backend IP is reused by a
   different Pod UID. Local delivery also checks the backend veth against
   the verified Pod UID. A remote worker sees translated Pod addresses.
   The original Service tuple and allocation
   generation stay on the client worker, which checks marked replies before
   reverse NAT. A packet already in the tunnel carries no backend UID.
   [Policy compiler](../internal/servicepolicy/policy.go) ·
   [Allocation binding](../internal/servicepolicy/allocations.go) ·
   [Kernel rules](../internal/servicepolicy/guard.go)
4. **Expire stale authority (I6).** Informer events trigger batched API
   reads. On failure the agent tries to clear direct identities, install
   deny-only nftables rules and clear DNS backend identities. If the agent
   stalls or cleanup fails the 45-second kernel deadlines remain. Direct identities
   use a boot-time deadline measured from the start of the read. The
   nftables source timeout runs from installation or renewal. Neither
   deadline is measured from an API edit. Workers can therefore revoke
   access at different times. The allocator delays IP reuse for at least 52 seconds
   after a fresh read finds the old UID gone or terminating.
   [Refresh logic](../internal/servicepolicy/watcher.go) ·
   [Address retirement](../internal/nodeipam/manager.go)
5. **Constrain exceptions (I7).** The default resolver belongs to the
   vCluster. Host DNS requires explicit opt-in for a registered Namespace.
   The syncer grant depends on the native controller UID chain and endpoint
   settings. Shared DNS records, metrics and logs require separate controls
   over the data returned to callers.
   [DNS](../internal/servicepolicy/dns.go) ·
   [Egress](../internal/servicepolicy/egress.go) ·
   [Service exposure](../config/admission/vcluster-services.yaml)
6. **Keep stale workers out of new placements (I8).** A successful
   publication renews a 30-second heartbeat bound to the Node UID. The leader
   checks every two seconds and maintains `misokube.com/policy-ready` and
   the inverse `misokube.com/policy-unavailable=true:NoSchedule` taint.
   Admission keeps the stable tenant selector and rejects tenant tolerations
   for that taint at creation and update, including wildcards. The host
   checks the Namespace even when the Pod has no tenant label. ADD checks
   live host objects and an independent 30-second local deadline. A fence
   during ADD invalidates that attempt even if recovery finishes before the
   last check. The agent attempts local rollback. DEL works without the API.
   [Worker eligibility and attachment](vcluster-service-specification.md#worker-eligibility-and-attachment) ·
   [Lease identity](../internal/policyhealth/lease.go) ·
   [Leader](../internal/tenantcontroller/policy_health.go)

### What a partition can and cannot guarantee

A scheduler can bind a Pod before it sees the new taint. Even then,
the local CNI must verify the live Pod, Namespace and, for non-default
tenants, the Tenant and Node. A failed read prevents attachment. A bound Pod
can wait for CNI recovery. The NoSchedule taint leaves existing bindings
in place. Packet enforcement must withdraw permission independently.
The operator must still isolate a lost or
compromised machine before reusing its identity or addresses.

There is **no instantaneous revocation guarantee**. The first detected
refresh failure triggers withdrawal. Traffic can pass before detection,
while a kernel update is in progress or until fallback expiry if cleanup
fails. Multiple API reads and kernel updates do not form one transaction.
The 30-second scheduling Lease depends on clock synchronization and a
functioning control plane. Local deadlines use the worker's boot clock or
kernel timeouts. Neither a stale label nor a successful kubelet heartbeat
authorizes a packet.

The [archived L2 result](service-review-findings.md#qualified-kind-release)
showed a cached rule during a partition and denial after expiry. The
[revised L2 run](service-review-findings.md#worker-partition-test-on-12-december-2026)
observed active removal of an unchanged VIP, denied payloads at the receiver,
loss of eligibility while Kubernetes still reported the worker Ready, and
scheduling of the same pending Pod after recovery.
Kernel expiry alone cannot remove the unchanged VIP from the generation
map. A distinct experiment is needed to measure delivery between the last
successful refresh and active withdrawal.

## What protects the enforcement state

The [NodeAgent DaemonSet](../config/cluster/local_daemon.yaml) is privileged
and uses host networking. Its installer writes the CNI binary and configuration.
The agent mounts the BPF filesystem, runtime and address allocation directories
and host network namespaces. Its [ClusterRole](../config/rbac/daemon/role.yaml)
allows it to read policy inputs and patch Nodes. The Node permission extends
beyond its own Node. The heartbeat Role grants the daemon service account
get, create and update on Leases throughout the platform Namespace, including
the leader election Lease. Node UID checks protect against accidental reuse.
They cannot authenticate a compromised agent. Reserve that Namespace for the
platform and restrict access to its accounts and Leases.
The host must protect these mounts, credentials, the
[local CNI socket](../pkg/transport/uds/server.go) and the loaded programs.
Kubernetes RBAC controls API requests. The kernel and host access controls
protect maps pinned under `/sys/fs/bpf/misokube/tc`.

| Worker state | Representation and limits | Update behavior |
| --- | --- | --- |
| [`tc_podIDs`](../pkg/ebpf/loader/loader.go) | Hash, 4,096 entries. IPv4 key (4 bytes), tenant name (64 bytes) and host veth index (4 bytes). An index of `0xffffffff` identifies a remote Pod. | Local attachment and remote reconciliation update individual entries. UID ownership is tracked by the agent. The map has no automatic least-recently-used eviction. |
| [`tc_direct_ids`](../pkg/ebpf/loader/direct_identities.go) | One array slot references a hash of 4,096 entries. IPv4 key, 64-byte tenant and 8-byte deadline. One reserved entry leaves 4,095 Pod addresses. | Build a new snapshot, then swap the reference. On publication failure the watcher attempts to clear direct authorization. Existing deadlines still apply. |
| [`tc_peer_vteps`](../pkg/ebpf/loader/peer_vteps.go) and [`tc_dns_backends`](../pkg/ebpf/loader/dns_backends.go) | Two separate hashes of up to 4,096 IPv4 keys. Values hold a 6-byte peer MAC or 1-byte DNS membership flag. | Remove obsolete entries before adding new ones. The peer map belongs to the node program. |
| [Service guard](../internal/servicepolicy/guard.go) | nftables tracks sources, verified tuples, interfaces and generation checks. Conntrack holds the flow mark. | Replace the rules in a transaction. Persist generations across restarts. Retire a VIP that would exceed generation 16,383. |

These are representation limits. For example, 4,096 raw key/value pairs in
`tc_podIDs` contain 288 KiB. Actual kernel memory also includes hash and
allocation overhead. Measure peak usage during snapshot replacement,
including simultaneous maps, nftables and conntrack, before estimating
capacity. The API lists, individual maps, nftables and peer workers have
separate publication times. No single transaction spans them.
[Snapshot reads](../internal/servicepolicy/snapshot.go) ·
[Recovery and limits](vcluster-service-specification.md#reconciliation-and-recovery)

## Traffic coverage

**Live** refers to the [archived kind release](service-review-findings.md#qualified-kind-release)
unless a row identifies the revised tests. All 21 acceptance cases also
passed on the [two-worker build](service-review-findings.md#worker-partition-test-on-12-december-2026).
Revised L2 requires active withdrawal. The archived L2 exercised fallback
expiry. Revised L3 forces heartbeat expiry before restart.
**Unit** means a local test exercises a decision with controlled inputs.
**Open** identifies a missing observation. No test result transfers
automatically to another revision or deployment.

| Traffic or event | Enforcement and evidence | What remains open |
| --- | --- | --- |
| Pod identity and placement (I1, I6) | Unit tests check Namespace precedence at admission, CNI and recompilation, disallowed placement, `hostNetwork` and termination. Live S12 changes a **Service** label. | Live Pod metadata updates, attempted host rebinding, privilege restrictions and the resulting attachment seen by each worker. |
| Direct Pod IP and headless lookup (I2–I3) | TC and the Linux forward guard handle direct TCP/UDP. Live D1 checks both placements and D5 checks direct and translated flows together. A resolved headless backend IP takes the direct path. | Independent source validation at each hook, including abnormal source identities and a separate headless lookup case. |
| Service VIP and replies (I4–I5) | Live S1–S4, S7–S11 and L1 cover ownership, translation, endpoint withdrawal and replacement. The [held-reply tests](service-review-findings.md#service-vip-reuse) cover revocation. S7 uses a privileged host fixture. | A Pod reaching itself through its own Service (hairpin), and delivery during concurrent replacement and delayed worker updates. |
| Tenant DNS, host DNS, API and metrics (I7) | Live S5–S6 and D2–D4 check resolver answers and TCP reachability. Shared DNS is opt-in and may expose host records. Host Metrics Server and API access are denied to ordinary tenant Pods in D3. | Absence of backend delivery for client-only checks, DNS information flow, and authorization inside every shared application. |
| Node addresses, external egress and exposure (I7) | Registered workload egress outside permitted paths is denied by the host guard. Admission limits tenant Services to ClusterIP and ExternalName and rejects external IPs. An ExternalName supplies a name only. The registered API NodePort is a platform exception. | Live exposure denials for tenant NodePort, LoadBalancer and host ports, and independent checks of node, external, and platform ingress restrictions. Host-originated traffic belongs to the trusted platform. |
| VXLAN, neighbor state and packet size (I2–I3) | The [routing controller](../internal/noderouting/routing.go) installs forwarding database (FDB) entries, neighbors and routes in order, and cleans up in reverse. Live worker scenarios check routes and FDB. Default veth and tunnel MTU is 1,450 bytes. | Validate underlay admission, stale neighbors, path MTU limits, fragmentation and reassembly. Successful remote delivery alone cannot establish receiver rejection. |
| Other protocols and link traffic | Direct ICMP has a TC redirect path. The managed TC programs pass ARP for adjacency and drop other non-IPv4 EtherTypes, including IPv6 and Neighbor Discovery. | No general claim for ARP integrity, ICMP, multicast, broadcast, malformed frames, fragments, other IP protocols or dual stack. |
| Lost authority and recovery (I3–I6) | Live S9 and L1–L4 exercise restart, reuse, lease expiry, worker recovery and Namespace teardown. Unit tests cover CNI retries and stale deletes. | Sustained churn near capacity, simultaneous failures, a complete live Tenant deletion and recreation, and mixed-version rollout evidence. |
| Worker eligibility (I8) | Unit tests cover expiry, UID replacement, Lease list failure, selector conflicts, unavailable live reads and rollback during withdrawal. Revised L2 checks admission, local readiness refusal, blocked placement and recovery. Revised L3 forces heartbeat expiry before restart and checks the original Pod UIDs. | Live leader and API loss together, a suspended worker, clock skew and a real sandbox creation interrupted by a failure. |

## How to verify and maintain the model

For each change, trace the protected resource from its owner to the last
delivery decision. Record who controls each input, which check enforces
the invariant, what failure looks like and what was actually observed.
This follows the [OWASP threat modeling framework](https://owasp.org/www-community/Threat_Modeling)
and distinguishes [Kubernetes control-plane and dataplane isolation](https://kubernetes.io/docs/concepts/security/multi-tenancy/).

### Reproducible checks

| Invariants | Local regression checks | Live evidence |
| --- | --- | --- |
| I1, I6 | [CNI binding and teardown](../internal/cniserver/request_test.go), [Pod admission](../internal/webhook/pod_validation_test.go), [identity changes](../internal/servicepolicy/policy_test.go) | S11, S12 and L4 cover individual parts. |
| I2, I3 | [Endpoint collisions and stale deletion](../internal/ebpfmanager/remote_test.go), [direct identities](../internal/servicepolicy/direct_test.go), [routing](../internal/noderouting/routing_test.go) | D1, D5, L2 and the worker scenarios. Source impersonation remains open. |
| I4, I5 | [Endpoint ownership](../internal/servicepolicy/policy_test.go), [generation persistence](../internal/servicepolicy/generation_test.go), [guard rules](../internal/servicepolicy/guard_test.go) | S1–S4, S7–S11, L1 and the held-reply fixtures. |
| I6 | [Failed refresh of both leases](../internal/servicepolicy/watcher_test.go), [attachment cleanup](../internal/podnetwork/configurator_test.go), [address retirement](../internal/nodeipam/manager_test.go) | S9 and L1–L4. |
| I7 | [Host API exception](../internal/servicepolicy/egress_test.go) and [DNS opt-in](../internal/servicepolicy/dns_test.go) | S5–S6 and D2–D4. |
| I8 | [Heartbeat lifecycle](../internal/policyhealth/lease_test.go), [worker eligibility](../internal/tenantcontroller/policy_health_test.go), [admission](../internal/webhook/pod_validation_test.go), [taint toleration checks](../config/admission/vcluster-services.yaml), [ADD and rollback](../internal/cniserver/request_test.go) | [Revised L2 and L3](../hack/e2e/vcluster-service.py) and [production readiness](../hack/install/verify-production.sh). |

Run the local checks from the repository root with `go test -count=1 ./...`.
For live evidence follow the [release rehearsal](production-install.md#rehearse-on-kind-with-a-local-registry)
and [acceptance matrix](vcluster-service-specification.md#acceptance-checks).
Keep the exact source, image digests, configuration, workload UIDs, placement,
policy observations, timing and sanitized results together.

1. **Establish reachability.** Verify that the authorized owner reaches the
   exact destination before and after the denial probe. Test each direction
   and both placements. A broken positive control invalidates the result.
2. **Check delivery.** Use a unique payload per application request. Match
   the client result to logs from every candidate backend. A denied payload
   at any backend is a failure. Missing observations leave the case
   inconclusive. Record client-only checks separately.
3. **Locate the enforcing decision.** Correlate policy state, counters
   and receiving-side observations. A packet blocked at the sender cannot
   demonstrate an independent receiver-side rejection. For a lease or
   generation change, record when the deciding worker installed the new
   state or reached expiry.
4. **Recheck after change.** Repeat affected cases when privileges, sync
   settings, supported traffic, kernel hooks, versions or failure handling
   change. If an invariant fails, withdraw the affected claim until the
   regression is reproduced, fixed and retested. Keep missing evidence
   visible in the [evidence limits](service-review-findings.md#scope-of-the-evidence).
