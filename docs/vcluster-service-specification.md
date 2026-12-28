# MisoKube tenant isolation and vCluster Services

## Automated tenant-aware dataplane isolation

MisoKube's primary contribution is **automated tenant-aware dataplane isolation**.
The administrator establishes who owns a host Namespace. MisoKube carries that
ownership into packet forwarding on shared workers and maintains it as Pods,
Services and endpoints change.

For managed IPv4 TCP and UDP traffic between tenant workloads, **the client
and destination Pods must belong to the same tenant**. A request through a
ClusterIP must also match a Service owned by that tenant and a verified
backend of that Service. On the reply path the client worker checks that the
grant and the Service allocation are still valid. Each worker enforces its
installed state until reconciliation replaces it or its lease expires.
The [threat model](threat-model.md) defines the adversary, eight security
invariants and the evidence needed to evaluate each one.

The basic isolation boundary requires **zero additional Kubernetes
`NetworkPolicy` objects**. An application still declares its usual Service
selector and ports. Those fields describe the application backends. The host
Namespace binding determines which tenant may use them. A **grant** is the
authorization the NodeAgent derives and installs on a worker. It exists as
local enforcement state and requires no Kubernetes custom resource of its own.
[Policy inputs](../internal/servicepolicy/snapshot.go) ·
[Direct Pod identities](../internal/servicepolicy/direct.go) ·
[Service policy compiler](../internal/servicepolicy/policy.go)

### From enrollment to the virtual API

After platform installation, the administrator enrolls a host Namespace and
requests a tenant by name and desired worker count (`zones`). Enrollment
records the binding and grants the provisioner permissions in that Namespace.
The orchestrator assigns eligible workers. Kubernetes schedules the Pods.

```mermaid
sequenceDiagram
    actor Admin as Operator
    participant API as Tenant API
    participant Host as Host API
    participant Ctrl as Orchestrator
    Admin->>Host: Enroll the host Namespace
    Admin->>API: Tenant name and zones
    API->>Host: Verify enrollment
    API->>Host: Create or update Tenant
    Host-->>Ctrl: Tenant change
    Ctrl->>Host: Assign workers
    Host-->>API: Current assignment ready
    API->>Host: Check registration and Tenant revision
    API->>Host: Install vCluster
    API->>Host: Verify registration, assignment and API backend
    API->>Host: Read credentials and recheck ownership
    API-->>Admin: Kubeconfig and endpoint
```

The Tenant API uses the Helm name limit of 53 characters. A direct Tenant
name can use at most 56 characters because the Node label includes the
prefix `tenant.`. Existing longer names can finish deletion. The controller
checks dependents and removes only its own finalizer. It guards finalizer
and assignment changes against object replacement and concurrent updates.
Provisioning binds each request to the Namespace and Tenant UIDs, Tenant
generation and requested zones. An ownership change interrupts the request.
See [partial Helm writes and recovery](../tenant-api/README.md).

In the registered vCluster path, tenants use the virtual API. The syncer
projects workloads into the bound host Namespace. Host admission uses the
binding to require a stable tenant assignment in the Pod's node selector.
A separate worker taint blocks new placement during policy loss. Admission
rejects conflicting placement, tolerations for the policy taint and host
networking. Pods carrying `misokube.com/tenant` or `misokube.io/tenant` as
a label or annotation are rejected. Service labels cannot assign ownership.
[Enrollment](../hack/install/enroll-tenant.sh) ·
[Provisioning](../tenant-api/tenant-api/server/handlers.go) ·
[Assignment](../internal/tenantcontroller/assignment.go) ·
[Pod admission](../internal/webhook/pod_validation.go)

### How isolation follows a workload

Suppose Blue and Red each deploy a Service named `payments`. Blue then adds
a replica on a worker that also runs Red Pods. The Service's virtual IP
(VIP) stays the same as the set of ready backends changes.

| Event | Automatic action | Isolation property |
| --- | --- | --- |
| The new Blue Pod attaches | The CNI and NodeAgent associate its Pod UID, IPv4 address, host-side virtual Ethernet interface (veth) and tenant. Other relevant workers reconcile the remote Pod entry. | The worker can verify which Pod interface originated a packet. Sharing the worker gives Red no access to the Blue Pod. |
| The replica becomes ready | The NodeAgent verifies the host Service, controller-owned EndpointSlice, Pod identity and ports. It adds the backend to Blue's grant on workers with Blue clients. | A matching Service name or application label in Red cannot confer Blue's access. |
| A client sends traffic | For direct Pod traffic, the eBPF program at the traffic control (TC) hook checks the tenant pair. For Service traffic, the client worker checks the requested frontend and the backend selected by kube-proxy. | A Red client is denied whether it addresses the Blue Pod directly or uses Blue's ClusterIP. |
| Blue's Service is recreated and the host reuses its VIP | The worker advances the generation, a number that distinguishes successive allocations of that address. | Once the worker installs the replacement, tracked replies from the old allocation fail the generation check. |

These updates use the existing overlay. Each worker has **one shared VXLAN
tunnel endpoint (VTEP)**. Adding a tenant requires no tenant-specific bridge or
tunnel device. The worker still stores Pod identities, Service grants and
connection state. The number of entries depends on the workloads and flows
the worker handles.
[Pod attachment](../internal/podnetwork/configurator.go) ·
[Remote Pod reconciliation](../internal/podwatcher/reconcile.go) ·
[Worker VXLAN interface](../internal/noderouting/vxlan.go) ·
[Lifecycle evidence](service-review-findings.md#qualified-kind-release)

## Ownership and scope

The supported Service path covers selector-backed IPv4 ClusterIP Services
over TCP and UDP with local and remote backends. Kubernetes selects the
backend and performs NAT. The release rehearsal exercises vCluster 0.37.8
on Kubernetes 1.36.4 with both nftables and iptables kube-proxy. The same
MisoKube guard follows Service DNAT in both modes.
[Kubernetes Service proxy behavior](https://kubernetes.io/docs/reference/networking/virtual-ips/#proxy-mode-nftables) ·
[Release rehearsal](../hack/e2e/kind-release.sh)

The Tenant API provisions one vCluster per dedicated host Namespace. Enrollment
sets `misokube.com/managed: "true"` and `misokube.com/tenant: NAME`. A grant
requires a live MisoKube Tenant with that name. The matching `misokube.com/vcluster`
annotation identifies the registered vCluster and its control-plane Service.
Administrators control the host Namespace binding and host EndpointSlice
writes. Workload and Service labels supplied by virtual
cluster users have no authority over this binding. The NodeAgent recognizes
eligible host Services by their registered Namespace, including Services created
directly by authorized host users in that Namespace. vCluster sync metadata
helps correlate the virtual and host objects during inspection.

On Kubernetes 1.30 and later, the host admission policy requires a Baseline
or Restricted Pod Security label for enrolled Namespaces. Verify effective
Pod Security Admission enforcement separately. The tenant binding and
vCluster registration are immutable. An administrator authorized to create
Tenants and update the Namespace can add a missing managed label during
[migration](production-install.md#enroll-and-migrate-tenant-namespaces).
Changing the tenant or adding or removing a registration requires a fresh
Namespace.

Host Service admission controls exposure separately. The platform provisioner
can create the registered vCluster control-plane Service with its chart ports.
Tenant workload Services are limited to ClusterIP and ExternalName, with
external IPs denied. The native API Service selects Pods by `app=vcluster`
and `release=<registered release>`. Host Pod validation reserves this pair
in the registered Namespace. It requires the release service account and a
native controller owner. Creation requires the expected controller identity.
Updates can preserve the established selector and owner references. The
provisioner and policy compiler separately verify the live backend identity.
[Namespace registration](../tenant-api/tenant-api/k8s/namespace.go) ·
[Namespace admission policy](../config/admission/vcluster-namespace.yaml) ·
[Service and Pod admission policies](../config/admission/vcluster-services.yaml) ·
[vCluster Service sync](https://www.vcluster.com/docs/vcluster/configure/sync/to-host/networking/services)

### Deployment trust boundary

Use the [deployment conditions](threat-model.md#conditions-for-applying-the-claim)
to verify the assumptions below. The [traffic coverage table](threat-model.md#traffic-coverage)
distinguishes tested paths from remaining security questions.

Give tenant users the virtual API and keep host Namespace, Pod, EndpointSlice
and node metadata writes with trusted platform components. Only `default`,
`kube-system`, `kube-public`, `kube-node-lease` and `misokube-system` receive
the default tenant automatically. Pod admission and CNI ADD reject unbound
application Namespaces. Enroll each host Namespace before placing tenant
workloads there.

Restrict VXLAN traffic on UDP 4789 to participating node underlay addresses
using infrastructure firewall and source anti-spoofing controls. Limit the
virtual API NodePorts to authorized client networks. The tunnel receiver uses
tenant identity and registered VTEP addresses inside this trusted node
network. Infrastructure controls enforce access to the underlay and external
NodePorts.
The managed TC dataplane accepts IPv4 and the ARP adjacency frames it needs.
The supported workload network is IPv4. Trust in host administrators, the
control plane, syncers and participating workers is part of the isolation model.
[Tenant resolution](../pkg/tenantmeta/metadata.go) ·
[VXLAN configuration](../internal/noderouting/vxlan.go) ·
[VXLAN receive checks](../pkg/ebpf/bpf/node_router.c)

### Service endpoint identity

vCluster synchronizes workload Pods and Services to the host. The host
EndpointSlice controller creates the slices used for normal selector-backed
Service grants. A Service must have a unique identity and one IPv4 VIP in the
Service CIDR. A grant requires a controller-owned IPv4 EndpointSlice with the
correct manager, Service name and owner UID. Each eligible endpoint must match a
live Pod in the Service Namespace by UID, IP, name and selector. The frontend
protocol and port and the target port must agree with the Service, endpoint and
Pod. Inconsistent slices withdraw the grant. Selectorless, headless,
ExternalName, general NodePort and LoadBalancer Services are outside ordinary
tenant Service policy. Headless names can still resolve to Pod IPs and use the
direct Pod path. [Eligibility compiler](../internal/servicepolicy/policy.go)

Each vCluster uses its own tenant-owned CoreDNS ClusterIP. Its CoreDNS reaches
the registered control-plane Service at its ClusterIP on TCP 443. Each ready
HTTPS backend must belong to the registered control-plane StatefulSet or
Deployment and ReplicaSet chain by controller UID. An unverified backend
withdraws the API grant. The control-plane Pod bootstraps through the configured
host API address on TCP 6443. Its external client NodePort remains a kube-proxy
path. Registered vClusters use their virtual resolver by default. The
administrator can opt a host Namespace into the shared host resolver by setting
the `misokube.com/allow-host-dns=true` annotation. The host resolver can reveal
host-cluster Service names and addresses. Bound host-native Namespaces retain
scoped host DNS access. The host CoreDNS bootstrap grant is separate
from workload DNS access.
[Provisioning values](../tenant-api/tenant-api/k8s/vcluster.go) ·
[Host DNS and bootstrap policy](../internal/servicepolicy/dns.go)

### Direct egress and shared services

The managed IPv4 Linux path permits authorized direct Pod traffic, approved
Service tuples, and a dedicated host API grant for the verified syncer.
Other connections initiated by Pods in registered vCluster Namespaces are
denied. The NodeAgent checks the registered StatefulSet or legacy Deployment
and ReplicaSet owner UIDs and requires their syncer endpoint settings to agree
with the Pod.
Bound Namespaces without a vCluster registration follow the host-native
direct egress policy.

Platform DNS, metrics, logging and observability all need an explicit network
access decision before exposure to tenants. Shared services use their own
authentication and tenant scoping for records, metrics, logs and traces.
Platform Metrics Server and other unapproved host Services stay outside
default vCluster access. Workloads that need public DNS or other external
services require a separately designed upstream and egress policy.
[Egress compiler](../internal/servicepolicy/egress.go) ·
[nftables guard](../internal/servicepolicy/guard.go)

## Control plane and packet path

On each worker, kubelet invokes the CNI plugin, which calls the NodeAgent
through a local Unix socket. The agent allocates the Pod IP, creates the veth
pair and installs the tenant identity. It reconciles host API changes with
these local attachments and publishes the resulting checks in the kernel.
Packets use the worker's installed state. They require no call to the Tenant
API or the Kubernetes API.
[CNI attachment](../internal/podnetwork/configurator.go) ·
[Policy reconciliation](../internal/servicepolicy/watcher.go)

The [CNI plugin](../internal/cniplugin/api.go) requires an unambiguous
Pod name, Namespace and UID on ADD. The agent checks those values against
the host API. CHECK uses the local attachment and sandbox. DEL uses the
container ID and interface name even after the Pod or network namespace
has disappeared. A repeated DEL for an absent allocation succeeds. A
failed cleanup or an unreachable agent returns an error to the runtime
so it can retry. Keep the NodeAgent running until workloads drain.
[CNI command semantics](https://www.cni.dev/docs/spec/) ·
[Socket and command tests](../internal/cniplugin/api_test.go)

When DEL never arrives, the address stays reserved. With the shipped CNI
0.4.0 configuration, a node operator can inspect owners and reconcile one
exact allocation against local containerd and the host API. The agent
does not mount the runtime socket. Compatible CNI 1.1.0 runtimes can supply
an explicit valid attachment list to GC. The plugin checks this list against
live Pod ownership and keeps ambiguous interfaces quarantined. Both paths
preserve the durable retirement delay.
[Lost DEL runbook](production-install.md#recover-a-missing-cni-del)

The diagram traces ordinary managed IPv4 TCP and UDP requests. A failed
identity, lease, grant or forwarding check stops delivery. Shared host DNS
and platform access have separate, scoped grants.

```mermaid
flowchart TD
    TC["TC checks the source IP on the client veth"]
    TC -->|Pod IP| Pair["Check tenant identities and leases"]
    TC -->|ClusterIP| NAT["kube-proxy selects a backend via DNAT"]
    NAT --> Guard["Check the Service grant and generation"]
    Pair -->|Denied| DropPod["Drop at TC"]
    Pair -->|Allowed| Route{"Local Pod?"}
    Guard -->|Allowed| Route
    Guard -->|Denied| DropService["Drop at nftables"]
    Route -->|No| Overlay["Forward over VXLAN"]
    Overlay --> Receive["Peer checks tenants and leases"]
    Route -->|Yes| Out["Verify destination veth"]
    Receive --> Out
    Out --> Target["Deliver to Pod"]
```

1. The NodeAgent builds policy from host Tenants, Namespaces, Services,
   EndpointSlices and Pods, the local CNI identity snapshot and Service IPAddress
   objects when that allocator API is available. The kernel source match binds
   the client IPv4 address to its host-side veth ifindex.
2. kube-proxy translates the VIP to its selected backend. MisoKube's IPv4
   PREROUTING guard at priority `-90` then checks the original VIP, protocol and
   port and the translated backend IP and port. Unknown or unauthorized VIPs
   cannot reach a backend. Service traffic entering Linux depends on the
   nftables verdict for delivery.
3. For a backend on the same worker, the forward hook verifies that the output
   veth index and name match the CNI interface bound to the verified backend Pod
   UID. Marked local replies must arrive on that same interface. Every marked
   reply must leave through the verified client veth after routing.
4. For remote delivery, VXLAN ingress checks the source and destination Pod
   tenants. The separate host-forwarded ingress path accepts registered peer
   VTEP IP and MAC pairs for Linux forwarding. The Pod-veth TC program checks
   assigned IPv4 source identity before allowing Pod traffic to use that path.
   Host workers and their VTEPs are within the trust boundary.
5. An authorized request marks Linux conntrack with the Service steering bit and
   the Service generation. TC sends marked replies back through Linux to
   recheck the grant and generation and reverse NAT to the Service VIP and port.
   The generation advances when the VIP is reallocated or a different backend
   Pod UID takes over a previously authorized backend IP.

TC checks the source interface and both tenant leases for direct TCP and UDP
Pod traffic. After authorization, the [Pod TC program](../pkg/ebpf/bpf/tc_router.c)
sets the packet type to `PACKET_HOST` before marking it for Linux forwarding.
If the packet type change fails, TC drops the packet.
Sharing conntrack with Service flows lets Linux allocate a distinct source port
when a direct and a translated Service flow would have the same reply tuple.
The host guard checks that Linux routes the packet to the verified local veth
or, for locally originated traffic, the managed VXLAN device. Direct ICMP
uses the TC redirect path. Reserve packet-mark bit 29 for direct forwarding.
On the receiving worker, VXLAN TC sets packet-mark bit 28 on IPv4 traffic
it passes to Linux. The nftables guard drops unmarked traffic
from the managed tunnel before conntrack and clears bit 28 on acceptance.
The host must reserve both bits and allow managed Pod forwarding.

The client worker checks the source lease before it separates replies
from requests. An original packet with conntrack DNAT status goes to
`authorize_dnat`. A successful grant requires the source interface and IP,
the original frontend, the selected backend tuple and a valid allocation
generation. An unmatched translation goes to the denial rules even with
an empty grant list or legacy egress permission. Other requests still
face the current and original Service CIDR checks before the direct
forwarding mark can authorize a new or established flow.
[Authorization on an established flow](forwarding.md#what-happens-on-a-stream)

The native Service policy state lives in `table ip misokube_service`. The
`tc_podIDs` eBPF map records Pod identities, and TC also maintains the routing
state needed for registered VTEP peers and the host DNS path.
[Guard and tuple encoding](../internal/servicepolicy/guard.go) ·
[VIP allocation identity](../internal/servicepolicy/allocations.go)

### Service request and reply

```mermaid
sequenceDiagram
    participant C as Client Pod
    participant W as Client worker
    participant R as Remote worker
    participant B as Backend Pod
    C->>W: Request to Service VIP via Pod veth
    W->>W: Verify source in TC and apply kube-proxy DNAT
    W->>W: Check original VIP, translated endpoint and generation
    alt Grant fails
        W->>W: Drop before backend delivery
    else Local backend
        W->>W: Verify output veth against backend identity
        W->>B: Deliver to backend IP and port
        B-->>W: Reply through backend veth
    else Remote backend
        W->>R: Forward translated request over VXLAN
        R->>R: Check both Pod tenant identities
        R->>B: Deliver to backend IP and port
        B-->>R: Reply
        R-->>W: VXLAN return
    end
    opt Reply on an authorized Service flow
        W->>W: Recheck the grant and generation, then reverse NAT
        W-->>C: Reply from Service VIP and port
    end
```

The client worker's post-translation guard is authoritative for the Service
tuple. The remote worker receives Pod addresses after translation and applies
its tenant and identity lease checks. Both placements use the client worker's
connection state to steer replies through the guard.
[Pod veth TC](../pkg/ebpf/bpf/tc_router.c) · [VXLAN TC](../pkg/ebpf/bpf/node_router.c)

### Decisions relative to the original specification

The original `MisoKube_vCluster_Service_Implementation_Specification.docx`
proposed a tenant-to-VIP lookup at TC ingress, followed by Kubernetes Service
processing. This revision keeps the original goal of tenant-scoped ClusterIP
access on shared workers. The decisions below define the implemented design.

| Original requirement | Implemented decision and reason |
| --- | --- |
| §§2 and 9 derive ownership from vCluster sync metadata and a registry. | The administrator-owned host Namespace and live Tenant are the registry. Admission freezes the binding, and the same binding feeds CNI, Pod admission, and Service policy. This keeps identity independent of workload labels and vCluster's sync metadata format. |
| §§3–7 authorize a VIP using `tc_serviceIDs` before kube-proxy processing. | The NodeAgent publishes an nftables grant for the verified source, original VIP, protocol and port, and translated endpoint IP and port. Linux applies the kube-proxy rules before MisoKube checks the grant. This lets MisoKube verify the backend actually selected when kube-proxy and the NodeAgent have seen different snapshots. An early VIP check alone can only establish authorization for the Service identity. |
| §§3 and 5 validate synchronized endpoints against tenant Pod state. | For ordinary selector-backed Services, use slices created by the host EndpointSlice controller. Verify the controller, Service UID, and matching Pod UID, IP, Namespace, selector and port. Requiring these identities also rejects stale endpoints whose IP now belongs to a different Pod. |
| §§6 and 10 delegate connection state and remove stale VIP entries on reconciliation. | Linux owns conntrack and NAT. MisoKube marks authorized flows with an allocation generation and rechecks the grant and generation on replies. A new Service allocation or a changed backend UID at a known IP invalidates old marked flows once the worker installs the replacement policy. Policy leases also bound the lifetime of stale grants during an API outage. |
| §8 gives each tenant its own CoreDNS. | The virtual resolver uses its tenant's normal ClusterIP grant. The provisioner reserves an external NodePort for the registered virtual API and verifies its backend before returning a kubeconfig. Host DNS requires administrator opt-in. The verified control-plane syncer has a separate host API bootstrap grant. |
| §§12–16 ask for TC counters, a Service-map dump, and packet-path evidence. | Kernel counters and the Service policy dump come from nftables. The optional capture run adds raw packet captures and `tc_podIDs` dumps. Keep evidence tied to the source revision, policy snapshot and tested deployment. |

These decisions give the isolation claim a stronger **backend delivery and
revocation** property than the specified VIP-only check. The backend fixture
checks packet delivery at the application, and the lifecycle cases exercise
retired VIPs, backend replacement and lease expiry. Rejected Service requests
can still incur translation and conntrack work before the guard drops them.
The early TC check in the original proposal would avoid that work for known
foreign or unknown VIPs. The tests establish no resistance to resource
exhaustion. The claim relies on the documented host and underlay
trust boundary. [Acceptance suite](#acceptance-checks) ·
[Deployment trust boundary](#deployment-trust-boundary)

## Reconciliation and recovery

| Condition | How MisoKube responds |
| --- | --- |
| A worker joins and publishes its tunnel endpoint | Reconcile peer routes and forwarding entries. A new assignment also requires Node readiness, schedulability and a fresh policy heartbeat. |
| A local tunnel or its ingress filter disappears | Invalidate routing readiness, repair the link and TC attachment, verify peer state and publish fresh policy before resuming ADD. A lost or replaced VXLAN redirect map requires restoring its original pin or restarting the agent to reload Pod programs. |
| A Tenant begins terminating | Refuse new Pod admission, provisioning and attachment. Permit updates that only remove existing Pod finalizers. Wait for dependent Namespaces and active Pods before removing assignment labels and the controller's finalizer. |
| An operator drains and removes a worker, or fences and removes a lost worker | Reconcile peer and Pod state after Node removal. When Kubernetes reschedules a workload, verify its new attachment and endpoints before granting access. |
| Service appears before valid backends | Keep the VIP without grants while waiting for the controller and Pod state. |
| Backend ownership, UID, selector or port validation fails | Withdraw the Service grant on reconciliation. A stale target UID stays invalid if another Pod acquires its IP. |
| Service, Tenant or Namespace binding disappears | Withdraw affected grants when the worker observes the change. |
| Namespace begins terminating | Refuse CNI ADD, bring surviving local Pod veths down on reconciliation, and withdraw remote endpoint entries. |
| CNI ADD repeats for a reserved attachment | Reject the repeated request and preserve the original allocation and veth. If a new ADD fails, hold its address while veth cleanup is incomplete. |
| CNI DEL for a Pod | Disable and remove the veth before clearing local datapath state. If removal fails, keep the datapath state and allocation for retry. After cleanup and conntrack purge, retire the address. Begin the reuse wait after a current API read observes the old Pod UID gone or terminating. |
| A VIP needs another generation after reaching 16,383 | Persist the retirement and withdraw that VIP on the affected worker. Continue publishing unrelated grants. Recover access using a Service with a different VIP and retain the retired record. |
| NodeAgent restarts | Install deny-only Service policy during startup. Rebuild grants from a fresh host API snapshot and local CNI state. Recover VIP generations from the state store. |
| Worker restarts | Reattach the dataplane and restore current grants as the node, workloads and policy recover. |
| A live attachment check fails | Deny ADD. DEL still uses local state. A Pod bound before the failure may wait for a network sandbox. |
| A policy refresh fails | Block ADD, clear the direct identity map, replace Service and egress rules with deny-only policy and clear shared DNS backend identities. Retry failed cleanup and refresh. |
| A worker stops publishing heartbeats | On expiry the leader removes the policy-ready label and sets a NoSchedule taint. Existing tenant memberships stay in place. |
| Connectivity returns | Recompute policy from a fresh host snapshot. Publish the heartbeat and resume attachment. The leader restores eligibility when the heartbeat and tunnel endpoint are valid. |
| Policy is stale for 45 seconds | nftables expires managed Pod-originated IPv4 Linux-path access and marked Service replies. TC denies direct forwarding after the expiry captured before the current API snapshot. |

Worker membership and tenant placement are separate decisions. The operator
manages cluster membership and fencing. The orchestrator reconciles tenant
assignments and defers scale-down on workers with active tenant Pods. On
Tenant deletion, its finalizer waits for bound Namespaces and active Pods to
clear before removing the tenant's worker labels.
[Peer reconciliation](../internal/nodewatcher/reconcile.go) ·
[Tenant reconciliation](../internal/tenantcontroller/reconcile.go) ·
[Worker lifecycle test](../hack/e2e/kind-worker-lifecycle.py)

### Worker eligibility and attachment

A worker may still report Kubernetes `Ready` when its NodeAgent can no longer
read policy. MisoKube checks placement and attachment separately. This covers
a scheduler using an older Node view and a Pod that was already bound when
the partition began.

```mermaid
sequenceDiagram
    participant H as Host API
    participant W as NodeAgent
    participant K as Worker kernel
    participant O as Orchestrator leader
    participant S as Scheduler
    W->>H: Read Node UID and policy
    W->>K: Publish worker policy
    W->>H: Renew Lease for this Node UID
    O->>H: Mark eligible and clear policy taint
    S->>H: Bind by tenant selector and taint checks
    W->>H: Verify live assignment and UID
    W->>K: Attach while still ready
    H--xW: Policy refresh fails
    W->>W: Close local attachment gate
    W->>K: Withdraw permissions
    O->>H: Set NoSchedule on heartbeat expiry
    Note over S,H: An eligible peer can take new Pods
    W->>H: Read current state after recovery
    W->>K: Rebuild permissions
    W->>H: Renew Lease
    W->>W: Reopen local gate
    O->>H: Restore eligibility and clear taint
```

1. **Publish health.** After initial routing and Pod identity reconciliation,
   the NodeAgent reads its Node by name and verifies the startup UID on every
   policy snapshot. It publishes a namespaced Kubernetes
   [Lease](https://kubernetes.io/docs/concepts/architecture/leases/) named
   `misokube-policy-<node UID>`. The Node owns this Lease. Its holder is the
   UID. At startup and after a failed heartbeat write the agent first verifies
   write access with an undated Lease. Only after a successful policy update
   does it set `renewTime` to the **start** of the snapshot.
2. **Select eligible workers.** The elected orchestrator checks labeled
   Leases every two seconds, including when there are no events. It requires a
   matching Node owner, UID and holder, a 30-second duration, an age under
   30 seconds, and `misokube.com/vtep-ready=true`. Renewal timestamps more
   than two seconds in the future are rejected. For participating Nodes the
   leader updates `misokube.com/policy-ready=true` and the inverse taint
   `misokube.com/policy-unavailable=true:NoSchedule` in a single patch using
   Node UID and resource version. It preserves unrelated taints.
   On a Lease list failure it attempts to remove eligibility. API outages,
   leader changes, clock error, patch conflicts and scheduler caches can
   delay the visible change.
3. **Constrain placement.** One fail-closed [webhook](../internal/webhook/registration.go)
   checks Pod CREATE and UPDATE across all host Namespaces. For tenant Pods
   it requires a live Namespace and Tenant with `Assigned=True` observed for
   the current generation. It rejects direct `spec.nodeName` placement at creation. Unscheduled Pods
   require `misokube.com/tenant.<tenant>=true` and cannot request conflicting
   tenant selectors or a `policy-ready` node selector. On updates to scheduled
   Pods, it checks that the Node exists, is free of a deletion timestamp,
   carries the tenant label and appears in the Tenant's assigned workers.
   The scheduler checks the
   [NoSchedule taint](https://kubernetes.io/docs/concepts/scheduling-eviction/taint-and-toleration/).
   Host admission reserves the taint key and disallows wildcard tolerations
   covering NoSchedule on tenant Pods at CREATE and UPDATE. Other workloads
   without a matching toleration also wait. NodeAgents and orchestrators
   tolerate this taint so they can restore service. An eligible assigned
   peer can take new replicas.
4. **Authorize CNI ADD locally.** Every ADD checks the local 30-second
   boot-time deadline and the pinned direct policy. The agent serializes
   acquisition of the active policy map with replacement of its reference.
   Kernel packet processing takes no userspace lock. With a five-second
   timeout it reads the live Pod and Namespace, checking UID, local placement,
   host networking, termination and ownership. Non-default tenants also need
   a live Tenant listing this worker in `status.assignedNodes` and a matching
   Node UID with the tenant, VTEP and policy labels. Default platform
   attachments can bootstrap without tenant placement labels. The agent
   checks the same uninterrupted ready interval before the reads, before
   attachment and after attachment. If it changed, the agent rejects ADD
   and attempts local rollback. A failed cleanup is reported for retry.
   DEL requires no API reads or heartbeat. The DaemonSet readiness probe
   asks the running agent for its local admission status over the CNI socket.
   It leaves the Pod-specific checks to ADD.

The agent watches link events and routing-related Node changes. It also
reconciles every two seconds. ADD, STATUS and policy publication check
the live VXLAN device, interface index, TC program and shared redirect
target. They require a successful routing audit less than six seconds old.
They do not rescan all remote identities on each probe. A change confined
to the peer map can go undetected until reconciliation. An observed loss
of the local attachment or a peer identity mismatch invalidates the
routing epoch even if repair is fast. A missing forwarding route alone
can be repaired and verified within the same epoch.
[Worker routing and verification](forwarding.md#what-happens-on-a-worker) describes the checks.
A change of epoch forces policy withdrawal and a fresh publication.
The agent attempts to clear its Lease renewal time on withdrawal. Host API
visibility still depends on connectivity. DEL remains available while
policy publication waits for routing or endpoint recovery.

**Why use a taint for scheduling?** A temporary readiness label in the Pod's
required selector caused kubelet to reject already-bound Pods with
`NodeAffinity` on a slow restart. The worker had lost its heartbeat before
kubelet readmitted the Pods. A NoSchedule taint keeps the stable tenant
selector intact, leaves existing bindings alone and lets local CNI ADD wait
for fresh policy. Loss of readiness still withdraws packet permissions.
The taint itself never authorizes or revokes a packet.

[Worker admission policy](../config/admission/vcluster-services.yaml) ·
[Heartbeat writer](../internal/policyhealth/lease.go) ·
[Leader reconciliation](../internal/tenantcontroller/policy_health.go) ·
[Pod placement](../internal/webhook/pod_validation.go) ·
[CNI request processing](../internal/cniserver/request.go)

### Policy withdrawal and time bounds

Informer notifications trigger API reads in two-second batches. An idle
worker refreshes about every ten seconds. Each refresh has a five-second
context. The first detected read, publication or heartbeat failure closes
the local gate. The NodeAgent attempts all three withdrawals even if one
fails, retries failed cleanup, and forces a complete rebuild on recovery
even when the API objects are unchanged. During an outage, valid tenant
traffic can also stop. This trades availability for shorter exposure to
stale permissions.

The kernel provides a fallback when a process stalls, crashes or cannot
clear policy. Direct identities expire 45 seconds from the start of the
snapshot on the kernel boot clock. The nftables source timeout is 45 seconds
from installation or renewal. TC checks both Pod addresses at the sender and
receiver. These timers are independent of the scheduling heartbeat. No timer
starts at the instant an API object is edited. Policy reads, the kernel
updates, Lease renewal and scheduling are separate operations. Packets may
still pass during detection and in-flight work.

The shared endpoint map holds 4,096 local and remote addresses per worker.
On a capacity error, the agent reconciles the full desired set. It validates
the snapshot and reclaims obsolete remote entries while preserving local
owners. A surviving local attachment missing its map entry after restart
reserves a slot before new remote entries are written. A failed full map
update blocks readiness and retries every five seconds. If the live set
exceeds capacity, reduce placement density before expecting recovery.
The separate direct snapshot supports up to 4,095 relevant Pod IPs per
worker because its last slot stores the deadline.
The read cadence trades a bounded authorization lifetime for recurring Kubernetes
API reads per worker. The worker persists backend IP and UID history across
temporary endpoint withdrawal and NodeAgent restarts. A backend IP reused by a
different Pod advances the generation and invalidates marked connections to
the Service once the client worker publishes the replacement policy. Migration
from older generation records can require clients to reconnect once. Address
retirement lasts at least 52 seconds after the old UID becomes ineligible.
The wait covers the full kernel policy lease and an in-flight API refresh, and
starts again after a NodeAgent restart. VXLAN ingress continues to enforce
tenant identity. The quarantine bounds reuse against old Service grants at
the sender. It leaves already encapsulated traffic subject to the overlay's
tenant check. The same-tenant direct authorization expires during an API
partition even if the worker has yet to observe Namespace teardown. Apply the
lease guarantee after all workers load the revised TC programs.
[Watcher](../internal/servicepolicy/watcher.go) ·
[Address retirement](../internal/nodeipam/manager.go) ·
[Generation handling](../internal/servicepolicy/generation.go) ·
[Dataplane startup](../cmd/daemon/run.go)

### Service VIP reuse

A different Service allocation can reuse the same VIP, port and backend. The
worker binds the generation to the Service UID, tenant identity and, where
available, the matching IPAddress allocation UID. On an older allocator the
Service and tenant identity distinguish a deleted and recreated Service.
Conntrack entries tagged for the previous allocation fail the generation check
after the replacement publishes. Fresh connections must pass the new grant.
[Allocation binding](../internal/servicepolicy/allocations.go) ·
[VIP reuse evidence](service-review-findings.md#service-vip-reuse)

## Acceptance checks

Run the suite against a disposable kind cluster with the branch deployed, two
already provisioned vClusters, and two Ready workers assigned to both tenants.
Provision each tenant with `zones: 2` and use the kubeconfigs returned by the
Tenant API. Use `VCLUSTER_HOST_API_IP` for the reachable host API IPv4 address
on port 6443 and `VCLUSTER_EXTERNAL_HOST` for the address used by external
clients on the allocated vCluster NodePorts. With the same IPv4 address on both
paths, `VCLUSTER_EXTERNAL_HOST` can supply both. The probes use
`python:3.12-alpine` and need access to that image. The test creates a short-lived
namespace in each vCluster. S7 creates a temporary host EndpointSlice, S9
rolls the NodeAgent DaemonSet, and lifecycle tests include an API partition,
a Docker worker restart, and teardown of a temporary host Namespace. Use a
single-control-plane lab for L2.
[Kind setup](production-install.md#rehearse-on-kind-with-a-local-registry) ·
[Tenant API setup](../tenant-api/README.md)

```bash
KUBECONFIG=/path/to/host-kubeconfig make kind-vcluster-service-test \
  KIND_CLUSTER_NAME=my-test-cluster \
  BLUE_VCLUSTER=blue BLUE_KUBECONFIG=/path/to/blue-kubeconfig \
  RED_VCLUSTER=red RED_KUBECONFIG=/path/to/red-kubeconfig \
  VCLUSTER_TEST_FLAGS="--lifecycle --capture --artifacts artifacts/vcluster-service"
```

Case D5 requires conntrack on the kind workers. A timeout only when the
Service opens first over UDP can indicate a [kernel port reuse issue](production-install.md#check-direct-and-service-port-reuse).
Case L2 reads the worker's nftables table through `docker exec` before and
during the API partition. This requires `nft` on the kind worker. Both
the Service generation map and the live source set must be present and
empty within the withdrawal deadline. This avoids timing kubelet API
authentication while the worker is disconnected.
The runner saves the test matrix, host objects, nftables policy and counters,
and NodeAgent logs. Add `--capture` to collect packet traces and Pod identity
maps. That option requires tcpdump and bpftool on the kind workers.
`--cases` allows a subset of checks. FAIL or BLOCKED returns a
nonzero exit code. [Acceptance runner](../hack/e2e/vcluster-service.py)

The acceptance runner starts with two provisioned vClusters. It creates Pods
and Services through each virtual API, checks their placement on the host,
and sends real TCP, UDP, and DNS traffic from the synced workload Pods.
The Service and direct Pod-IP isolation checks repeat same-tenant probes on
both sides of the foreign-tenant probes. A fresh TCP connection that completes
its handshake and then stalls fails the denial check. Unique payloads identify
which expected backend saw each request. The runner requires a result for
every selected case.

The [local kind node image](../hack/e2e/kind-node/Dockerfile) includes
network diagnostic tools. Build it with `make kind-node-image`. The
[release rehearsal](../config/cluster/kind_cluster_release.yaml) uses the
upstream kind node image.

`make kind-e2e-test` recreates kind and runs the host-native connectivity suite.
Both kind paths start the metrics API before assigning tenants. Only in this
disposable lab, the bundled local-path provisioner and its helper Pods run
in `kube-system` with the provisioner’s Pod permissions there. This keeps
`local-path-storage` out of the production infrastructure allowlist.
Its [test fixtures](../hack/e2e/fixtures/) define two Tenants and six Pods.
That suite checks Pod connectivity, host-native Services, shared DNS and
external access. Its external HTTP check requires the lab's CoreDNS upstream
and public HTTP endpoint to be reachable. The vCluster matrix and the
held-reply revocation and VIP reuse modes each have separate `make` targets.
The Go tests exercise policy
compilation and persistence with controlled state, including generation
exhaustion. They run separately from the live traffic checks.
[Make targets](../Makefile) · [Go policy tests](../internal/servicepolicy/)

| ID | Scenario | Evidence |
| --- | --- | --- |
| S1 | Own tenant Service with a local backend | TCP and UDP echo, backend token and reply from VIP. |
| S2 | Own tenant Service with a remote backend | Same assertions across workers. |
| S3 | Foreign tenant Service, both directions | TCP connection or UDP reply is denied, and the expected foreign backend logs no probe. Owners reach the same VIPs before and after the denial probes. |
| S4 | Unallocated IPv4 VIP | The address remains unallocated during the probe and the client can reach its own Service. The test address yields no reply or backend delivery. |
| S5 | Own vCluster CoreDNS | Normal name lookup and explicit TCP and UDP queries each return the expected host Service VIP. |
| S6 | Foreign vCluster CoreDNS | No TCP connection or UDP answer, with S5 repeated before and after as a positive control. |
| S7 | Wrong-tenant Pod advertised by an extra, custom-managed host slice | Grant withdrawn, neither backend receives the probe, and real same-tenant traffic works again after cleanup. |
| S8 | Delete a virtual Service | Its grant disappears and the former VIP no longer delivers probes. |
| S9 | Restart NodeAgents | Fixture Pod UIDs remain stable and local and remote grants work again. |
| S10 | Selectorless Service with a synced slice | NodeAgent logs `missing_selector`, with no grant or delivery. The same backend responds through a selector-backed Service. |
| S11 | Identically named virtual Services | Distinct host Service UIDs and VIPs. |
| S12 | Forge the tenant label on a virtual Service | Host observes the label. The true tenant still connects and the foreign tenant is denied. |
| D1 | Foreign direct Pod IP | TCP and UDP denied on local and remote paths. Owners reach the same Pod IPs before and after the denial probes. |
| D2 | Shared host DNS disabled, enabled for one Namespace, then withdrawn | TCP and UDP initially denied for both tenants. The opted-in tenant receives the expected Service IP on both transports, the other tenant stays denied, and removal restores denial. |
| D3 | Host API endpoint and Metrics Server access | Ordinary vCluster Pods are denied. Platform access and both virtual APIs work. |
| D4 | Registered virtual API Service VIP | The tenant connects on port 443 from its workload. The other tenant's TCP handshake is denied. The tenant kubeconfig also retrieves the fixture Namespace. |
| D5 | Direct Pod and ClusterIP traffic share a client port and backend | Each tenant tests local and remote TCP and UDP in both connection orders. Both packets reach the intended backend and each reply returns the expected peer and payload. The client worker preserves the client IP, separates the reply ports and marks only the Service flow. |
| L1 | Replace a backend Pod under the same Service, locally and remotely | During quarantine a new Pod uses a different IP. After retirement, a new UID reuses the backend IP under a higher Service generation. The original TCP stream stays closed and fresh TCP and UDP succeed. Missing IP reuse yields BLOCKED. |
| L2 | Interrupt one worker's API connection and delete a disposable Service | First verify that host admission accepts an ordinary Pod and denies reserved API labels and policy tolerations, including an update. Observe removal of the deleted and unchanged VIPs in under 30 seconds and a local readiness refusal for stale policy. Verify denied TCP and UDP Service and direct probes, healthy controls, sender postrouting and no receiver payload. Confirm heartbeat loss, taint installation and an unschedulable Pod constrained to the worker. After reconnection the same Pod becomes Ready, current paths recover and the deleted VIP stays denied. |
| L3 | Keep the remote worker stopped until the scheduling taint appears, then start it | Confirm that the taint clears, both previously bound remote Pods keep their UIDs, the virtual APIs respond and remote Service TCP and UDP recover. |
| L4 | Delete a temporary registered host Namespace | Confirm direct same-tenant traffic stops while the backend container is still running. |

L1 checks the client worker's VIP grant and waits for the backend worker
to publish both the VIP and the Pod's source lease. It also checks that
the backend worker withdraws both entries before the IP is reused. These
workers reconcile independently. Each traffic assertion runs once, including
the denial probes immediately after the client grant is withdrawn.

The focused Go test
`TestCompileRejectsStaleControllerEndpointAfterPodIPReuse` supplies the exact
stale controller snapshot and verifies rejection until the EndpointSlice target
UID catches up. The separate Service VIP reuse and delayed-reply fixtures cover
longer-lived flow checks after Service allocation change or grant withdrawal.
The [current withdrawal fixture](../hack/e2e/service-policy.py) first checks
that admission rejects removal of the client Namespace's tenant binding
and Service access still works. It then adds an untrusted, empty EndpointSlice
to the Service to trigger grant withdrawal while preserving the original ready
endpoint. Fresh requests and held TCP and UDP replies must fail for local and
remote backends. Direct Pod traffic must still work, and deleting the extra
slice must restore Service access. The archived results used an earlier
fixture that changed the Namespace binding.
[Compiler regression](../internal/servicepolicy/policy_test.go) ·
[Service VIP reuse results](service-review-findings.md#service-vip-reuse)

### Three-worker acceptance run

Use the [three-worker kind config](../config/cluster/kind_cluster_scale.yaml)
and provision at least three vClusters with `zones: 3`. Supply their kubeconfigs
with one `--tenant RELEASE=KUBECONFIG` flag per vCluster.

```bash
KUBECONFIG=/path/to/host-kubeconfig make kind-vcluster-scale-test \
  KIND_CLUSTER_NAME=my-test-cluster \
  VCLUSTER_SCALE_FLAGS="--tenant scale-a=/path/to/a --tenant scale-b=/path/to/b \
    --tenant scale-c=/path/to/c --restart-worker --artifacts artifacts/service-scale"
```

The default creates one client and three echo backends per tenant per worker.
Each backend has a single-backend Service. One additional Service per tenant
selects an echo backend on every worker. Six tenants yield 72 workload Pods
and 60 workload Services. The runner checks actual Pod placement, host
EndpointSlices, and the Service generation map on each worker before sending
traffic. Clients on every worker probe all their own backends and Services
and a foreign target on each worker for every other tenant. They also query
their own and foreign DNS and API VIPs. Same-tenant traffic brackets the
denial probes. Allowed application sockets use a five-second timeout and
denial probes use two seconds. The runner matches unique payloads against
backend logs and records each probe's elapsed time.

The second round deletes one Service per tenant and verifies that the old
VIPs stay denied while the other Services work. The last round recreates
those Services and repeats the matrix. `--restart-worker` restarts the third
worker before that final round. The evidence includes the fixture inventory,
the result of each probe, and the backends observed through each multi-backend
Service. [Scale runner](../hack/e2e/vcluster-scale.py)

## Inspect a decision

Service observability is available through NodeAgent logs and the worker's
nftables counters. Operators can read both from the host cluster. Kubernetes
Metrics Server provides inputs to tenant placement, and the Tenant API's
`/health` endpoint reports API process health.

With the intended host context selected, find the client worker's NodeAgent.
Set `platform` to its namespace and `worker` to the client Pod's host node.

```bash
agent=$(kubectl -n "$platform" get pod -l app=daemon \
  --field-selector "spec.nodeName=$worker,status.phase=Running" -o name)
kubectl -n "$platform" logs "$agent" -c daemon | grep 'Service policy'
kubectl -n "$platform" exec "$agent" -c daemon -- nft -j -a list table ip misokube_service
kubectl -n "$platform" exec "$agent" -c daemon -- nft list chain ip misokube_service drop_tenant_mismatch
```

A NodeAgent reports a `Service policy summary` when the totals in a successful
snapshot change. `discovered` includes the host Services observed by the
ordinary compiler. `granted`, `skipped`, and `rejected` are per-worker
snapshot counts. Services outside the ordinary policy, including shared host
DNS, plus eligible Services without local sources are skipped. The
`rejectedByReason` breakdown uses bounded reason names. `withdrawals` counts
previous grants withdrawn since NodeAgent startup, including successful
deny-only replacements with reason `worker_fenced`. Correlate
`Service policy refresh failed`, `worker policy withdrawn` and
`Service policy refresh recovered` with the leader's
`worker policy readiness changed` events. A failed kernel withdrawal can
leave the previous policy in effect until expiry.

For one Service, match the `namespace`, `service`, `tenant`, `vip` and
`reason` log fields to the host Namespace binding, Service and EndpointSlices.
Reasons include `unverified_tenant_binding`, `unsupported_frontend`,
`missing_selector`, `invalid_endpointslice_ownership`,
`unverified_endpoint_pod`, `unverified_vcluster_api_backend`,
`invalid_endpoint_ports`, `no_ready_backends` and
`unverified_vip_allocation`. The NodeAgent reports generation retirement as
`service_generation_exhausted`.

| Counter chain | Meaning |
| --- | --- |
| `authorize_service_request` | A request passed the original Service tuple, selected backend and generation checks at prerouting. Local forwarding can still fail an interface check. |
| `drop_tenant_mismatch` | A denied translated request from a verified local source targeted a VIP observed in another tenant's Namespace. |
| `drop_unapproved_backend` | A denied translated request matched a frontend grant for the caller. Its selected backend tuple matched no grant. |
| `drop_unknown_vip`, `drop_ungranted_vip` | A denied VIP was absent from the observed Service catalog, or present without an applicable grant. |
| `drop_unapproved_dnat` | An unexpected translated request with an original destination outside the Service CIDR. |
| `drop_source_lease` | The request source or original caller of a marked reply had no live source lease. |
| `drop_missing_generation`, `drop_stale_generation` | The VIP had no current generation, or the flow mark could no longer be accepted or initialized. |
| `drop_reply_grant`, `drop_service_interface` | A marked reply had no current grant, or a request or reply failed its expected local interface check. |

These chains expose packet and byte counters for the current nftables table.
Lease renewal preserves them. A full policy replacement starts fresh counters.
Compare deltas only within the same table handle from `nft -j -a`. Counters
describe traffic that reached the indicated nftables hook. Use the backend
probe evidence to verify delivery. The S3 and S4 cases record authorization,
tenant-mismatch and unknown-VIP deltas alongside their traffic assertions.
[Rule order](../internal/servicepolicy/guard.go) ·
[Decision logs](../internal/servicepolicy/watcher.go)
