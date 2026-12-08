# MisoKube vCluster Service specification

MisoKube allows managed Pods to reach selector-backed IPv4 ClusterIP Services
belonging to their tenant, with TCP and UDP support for local and remote
backends. The host Kubernetes Service implementation selects the backend and
performs NAT. MisoKube authorizes the original Service tuple and the translated
backend tuple on the client worker before any backend receives the request.
The initial Service study used vCluster 0.36.0 on Kubernetes 1.33.1. The
release rehearsal uses the bundled vCluster 0.37.8 chart on Kubernetes 1.36.4.
Both configurations use kube-proxy in iptables mode. [Kubernetes Service proxy behavior](https://kubernetes.io/docs/reference/networking/virtual-ips/#proxy-mode-iptables) · [Release rehearsal](../hack/e2e/kind-release.sh)

## Ownership and scope

The Tenant API provisions one vCluster per dedicated host Namespace. The
Namespace label `misokube.com/tenant` references a live MisoKube Tenant by name.
The annotation `misokube.com/vcluster` identifies the registered vCluster and its
control-plane Service. Administrators control the host Namespace binding and
host EndpointSlice writes. Workload and Service labels supplied by virtual
cluster users have no authority over this binding. The NodeAgent recognizes
eligible host Services by their registered Namespace, including Services created
directly by authorized host users in that Namespace. vCluster sync metadata
helps correlate the virtual and host objects during inspection.
On Kubernetes 1.30 and later, the host admission policy freezes a registered
Namespace's tenant and requires Baseline or Restricted Pod Security. It allows
provisioning to register an existing Namespace with the same tenant binding.
To move a vCluster to a different tenant, provision a fresh Namespace after
draining the old workloads. Legacy Namespaces without a registration continue
to use the existing binding rules.
Host Service admission controls exposure separately. The platform provisioner
can create the registered vCluster control-plane Service with its chart ports.
Tenant workload Services are limited to ClusterIP and ExternalName, with
external IPs denied.
[Namespace registration](../tenant-api/tenant-api/k8s/namespace.go) ·
[Namespace admission policy](../config/admission/vcluster-namespace.yaml) ·
[Service admission policy](../config/admission/vcluster-services.yaml) ·
[vCluster Service sync](https://www.vcluster.com/docs/vcluster/configure/sync/to-host/networking/services)

### Deployment trust boundary

Give tenant users the virtual API and keep host Namespace, Pod, EndpointSlice
and node metadata writes with trusted platform components. Restrict workload
creation in unregistered host Namespaces to trusted users because legacy
tenancy can derive from a Pod label.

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
host-cluster Service names and addresses. Legacy namespaces retain their
existing scoped host DNS access. The host CoreDNS bootstrap grant is separate
from workload DNS access.
[Provisioning values](../tenant-api/tenant-api/k8s/vcluster.go) ·
[Host DNS and bootstrap policy](../internal/servicepolicy/dns.go)

### Direct egress and shared services

The managed IPv4 Linux path permits approved Service tuples and denies other
connections initiated by Pods in registered vCluster Namespaces. The verified
syncer can reach its configured host API IPv4 address and TCP port. The
NodeAgent checks the registered StatefulSet or legacy Deployment and ReplicaSet
owner UIDs and requires their syncer endpoint settings to agree with the Pod.
Existing direct egress
behavior is retained for legacy namespaces during normal operation.

Platform DNS, metrics, logging and observability all need an explicit network
access decision before exposure to tenants. Shared services use their own
authentication and tenant scoping for records, metrics, logs and traces.
Platform Metrics Server and other unapproved host Services stay outside
default vCluster access. Workloads that need public DNS or other external
services require a separately designed upstream and egress policy.
[Egress compiler](../internal/servicepolicy/egress.go) ·
[nftables guard](../internal/servicepolicy/guard.go)

## Control plane and packet path

```mermaid
flowchart LR
    VC["vCluster workload and Service"] --> Sync["Host Pods and Services"]
    Sync --> Slice["Host EndpointSlice controller"]
    Provision["Tenant API"] --> NS["Host Namespace binding and live Tenant"]
    NS --> Agent["NodeAgent validates sources and backends"]
    Sync --> Agent
    Slice --> Agent
    CNI["Local Pod UID, IPv4 and host ifindex"] --> Agent
    Agent --> Guard["nftables source and backend tuples"]
    Agent --> Gen["Persisted Service and backend generation"]
    Gen --> Guard

    Client["Client Pod"] --> TC["Pod veth TC verifies source IP"]
    TC --> NAT["Linux kube-proxy DNAT and conntrack"]
    NAT --> Guard
    Guard --> Drop["Drop unauthorized tuple before routing"]
    Guard --> Local["Local backend veth identity check"]
    Guard --> VX["VXLAN and remote Pod tenant check"]
    VX --> Remote["Remote backend"]
    Local --> Reply["Reply via TC and nftables on client worker"]
    Remote --> Reply
    Reply --> Reverse["Linux reverse NAT restores VIP and port"]
    Reverse --> Client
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
Pod traffic. After authorization, it hands these packets to Linux conntrack.
Sharing conntrack with Service flows lets Linux allocate a distinct source port
when a direct and a translated Service flow would have the same reply tuple.
The host guard checks that Linux routes the packet to the verified local veth
or, for locally originated traffic, the managed VXLAN device. Direct ICMP
uses the TC redirect path. Reserve packet-mark bit 29 for the TC handoff and
allow the managed Pod paths in the host's forwarding policy.

The native Service policy state lives in `table ip misokube_service`. The
`tc_podIDs` eBPF map records Pod identities, and TC also maintains the routing
state needed for registered VTEP peers and the host DNS path.
[Guard and tuple encoding](../internal/servicepolicy/guard.go) ·
[VIP allocation identity](../internal/servicepolicy/allocations.go) ·
[Full packet walks](service-implementation-review.md#service-request-and-reply-processing)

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
foreign or unknown VIPs. Resource-exhaustion resistance and performance need
their own evaluation. The claim relies on the documented host and underlay
trust boundary. [Acceptance suite](#acceptance-checks) ·
[Deployment trust boundary](#deployment-trust-boundary)

## Reconciliation and recovery

| Condition | Required behavior on a worker |
| --- | --- |
| Service appears before valid backends | Keep the VIP without grants while waiting for the controller and Pod state. |
| Backend ownership, UID, selector or port validation fails | Withdraw the Service grant on reconciliation. A stale target UID stays invalid if another Pod acquires its IP. |
| Service, Tenant or Namespace binding disappears | Withdraw affected grants when the worker observes the change. |
| Namespace begins terminating | Refuse CNI ADD, bring surviving local Pod veths down on reconciliation, and withdraw remote endpoint entries. |
| CNI DEL completes for a Pod | Purge local host conntrack state and reserve the address. Begin the reuse wait after a current API read observes the old Pod UID gone or terminating. |
| A VIP needs another generation after reaching 16,383 | Persist the retirement and withdraw that VIP on the affected worker. Continue publishing unrelated grants. Recover access using a Service with a different VIP and retain the retired record. |
| NodeAgent restarts | Install deny-only Service policy during startup. Rebuild grants from current informer and local CNI state after initial sync. Recover VIP generations from the state store. |
| Worker restarts | Reattach the dataplane and restore current grants as the node, workloads and policy recover. |
| Host API is temporarily unavailable | Use the last authorized IPv4 Linux-path policy while its kernel lease is active. Refresh it from the API after reconnect. |
| Policy is stale for 45 seconds | nftables expires managed Pod-originated IPv4 Linux-path access and marked Service replies. TC denies direct forwarding after the expiry captured before the current API snapshot. |
| Reconciliation fails | Attempt to install a deny-only snapshot and retry. |

Informer notifications trigger API reads, batched in two-second windows. An
idle worker also refreshes on a ten-second cadence. Only a complete, successful
read of the current policy inputs can publish or renew the 45-second nftables
lease and the separate direct Pod identity snapshot. The TC programs check both
Pod addresses against the fresh snapshot and its kernel boot-time deadline at
the sender and receiver. Timed entries expire even if the agent stalls.
Each worker caches relevant tenants' identities only. The direct snapshot
supports up to 4,095 relevant Pod IPs per worker. If publication fails during
steady state, the worker clears direct forwarding and reports its readiness
failure. The ordinary Linux-path rules keep their own lease.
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
[Kind setup](service-implementation-review.md#reproducing-the-checked-in-tests) ·
[Tenant API setup](../tenant-api/README.md)

```bash
KUBECONFIG=/path/to/host-kubeconfig make kind-vcluster-service-test \
  KIND_CLUSTER_NAME=my-test-cluster \
  BLUE_VCLUSTER=blue BLUE_KUBECONFIG=/path/to/blue-kubeconfig \
  RED_VCLUSTER=red RED_KUBECONFIG=/path/to/red-kubeconfig \
  VCLUSTER_TEST_FLAGS="--lifecycle --capture --artifacts artifacts/vcluster-service"
```

Case D5 requires conntrack on the kind workers. `--capture` requires tcpdump
and bpftool on the kind workers. Omit it to collect the
test matrix, host objects, nftables policy and counters, NodeAgent logs and a
direct Pod-IP versus ClusterIP TCP connect-and-echo timing sample without packet
captures. `--cases` allows a subset of checks. FAIL or BLOCKED returns a
nonzero exit code. [Acceptance runner](../hack/e2e/vcluster-service.py)

The acceptance runner starts with two provisioned vClusters. It creates Pods
and Services through each virtual API, checks their placement on the host,
and sends real TCP, UDP, and DNS traffic from the synced workload Pods.
The Service and direct Pod-IP isolation checks repeat same-tenant probes on
both sides of the foreign-tenant probes. A fresh TCP connection that completes
its handshake and then stalls fails the denial check. Unique payloads identify
which expected backend saw each request. The runner requires a result for
every selected case.

`make kind-e2e-test` recreates kind and runs the legacy connectivity suite.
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
| D5 | Direct Pod and ClusterIP traffic to the same backend | Local and remote TCP and UDP return the expected peer and payload. The client worker tracks distinct direct and Service flows, preserving the client Pod IP. |
| L1 | Replace a backend Pod under the same Service, locally and remotely | During quarantine a new Pod uses a different IP. After retirement, a new UID reuses the backend IP under a higher Service generation. The original TCP stream stays closed and fresh TCP and UDP succeed. Missing IP reuse yields BLOCKED. |
| L2 | Interrupt one worker's API connection past lease expiration | After expiry, the isolated worker denies an unchanged Service and direct traffic from its local client. A client on the healthy worker sends TCP and UDP probes that reach postrouting on that worker. The unchanged backend on the isolated worker logs neither probe, while healthy-worker controls pass. On reconnect, forwarding in both directions recovers and the deleted Service stays denied. |
| L3 | Restart the remote Docker worker | Confirm the container restarted and time successful TCP and UDP remote Service traffic. |
| L4 | Delete a temporary registered host Namespace | Confirm direct same-tenant traffic stops while the backend container is still running. |

The focused Go test
`TestCompileRejectsStaleControllerEndpointAfterPodIPReuse` supplies the exact
stale controller snapshot and verifies rejection until the EndpointSlice target
UID catches up. The separate Service VIP reuse and delayed-reply fixtures cover
longer-lived flow checks after Service allocation change or grant withdrawal.
The withdrawal fixture confirms a TCP echo before revoking access, then
releases a second reply on the same connection while the backend still
answers direct traffic. It also checks held UDP replies on both placements.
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
previous grants observed leaving the granted state in successful snapshots
since NodeAgent startup. API read failures and publication failures appear in
separate logs.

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
