# MisoKube ClusterIP and CoreDNS Architecture and Implementation

MisoKube now supports TCP and UDP access from managed Pods to selector-backed IPv4 ClusterIP Services owned by the same tenant. kube-proxy selects the backend and programs address translation. MisoKube checks tenant access on the translated request and steers replies through Linux so clients see the Service address. The standard CoreDNS Service has a narrow shared grant across tenants.

Commit `2cbe5dc` introduced the ClusterIP and CoreDNS paths over the `thesis-evaluation-final` baseline (`960f6e6`). The subsequent VIP reuse changes described here bind each authorized connection to one allocation of its Service address. Live tests used Kubernetes 1.33.1 in kind with one control plane, two workers and kube-proxy in iptables mode. [Feature commit](https://github.com/jovik31/misokube/commit/2cbe5dcf87d11652d39702bd539f397defc3d053)

The companion [Service findings and IEEE review response](service-review-findings.md) maps the implementation and test evidence to the review comments.

## vCluster deployment

The [vCluster Service specification and acceptance suite](vcluster-service-specification.md)
define the vCluster trust boundary, packet paths and lifecycle checks.

The Tenant API registers each vCluster on its dedicated host Namespace. The
administrator-owned Namespace label supplies the tenant identity for Pod
admission, CNI and remote Pod reconciliation. On restart, the NodeAgent updates
the persisted identity of existing local Pods that have a Namespace binding
before reinstalling their TC programs. Drain workloads before reassigning a
Namespace to another tenant. The receiving VXLAN program requires matching
tenant identities for ordinary Pod traffic to local Pods. When kube-proxy
forwards host ingress to a backend on another worker, Linux may use the
originating VTEP as the source. TC keeps traffic matching a registered
peer VTEP address and MAC in Linux for forwarding. Pod-facing TC checks the
assigned IPv4 source address on its own veth to protect that distinction.

The vCluster control plane uses Pod networking and contacts the host API at
its configured node address during startup. The NodeAgent recognizes the
provisioner's registered vCluster API Service and compiles a TCP 443 grant for
its ClusterIP and verified Pod endpoints. External NodePort access still uses
kube-proxy. This allows each vCluster's CoreDNS to bootstrap against its own
virtual API and serve DNS over its tenant-owned ClusterIP. The host cluster's
shared CoreDNS retains its infrastructure policy. Registered vCluster workloads
use their own resolver by default and gain host DNS access only when a host
administrator opts in their Namespace.
[vCluster egress and shared services](vcluster-service-specification.md#direct-egress-and-shared-services)

## Why CoreDNS failed

Two connections had to work. CoreDNS needed to reach the Kubernetes API to initialize its view of Services and endpoints. Workload Pods then needed a working round trip through the `kube-dns` Service to query the resolver.

| Connection | Baseline observation |
| --- | --- |
| CoreDNS to `default/kubernetes` | CoreDNS reported timeouts connecting to the API Service address, and its readiness checks failed. A diagnostic run pointed CoreDNS at a control-plane node address while keeping its existing TLS and service account setup. One replica became ready. |
| Workload Pod to `kube-system/kube-dns` | Once that replica was ready, a query to its Pod IP returned the expected headless Service records. A query through the `kube-dns` ClusterIP still timed out. This isolated a separate workload-to-DNS Service path failure. |

On the tagged baseline, Pod TC let unknown IPv4 destinations enter Linux, including Service VIPs. The ordinary Service probes demonstrated that kube-proxy could translate requests and deliver them to a backend. TCP through the VIP timed out, and UDP replies arrived with the backend Pod IP as the source. The local Pod-veth and VXLAN fast paths could redirect replies straight to the client Pod, skipping the Linux processing required to reverse Service NAT. The backend also logged cross-tenant UDP requests even though the foreign client timed out. The revision therefore had to fix both reply delivery and request authorization. [Baseline and diagnostic observations](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/docs/service-implementation-plan.md#observed-baseline)

The kind manifest also had a separate configuration mismatch. It set `CLUSTER_POD_CIDR` to `10.200.0.0/16`, while the cluster allocated Pods from `10.244.0.0/16`. MisoKube's masquerade rule matches that configured source CIDR for destinations outside it, so actual Pod sources missed that rule. With the Service changes deployed and the lab CIDR corrected, both CoreDNS replicas reached readiness through the API VIP. This result establishes that the combined configuration works in the lab. The workload-to-DNS VIP failure was observed separately with a ready resolver. [Lab manifest](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/config/cluster/local_daemon.yaml#L172) · [Masquerade rule](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/network/masquerade_linux.go#L20)

## Architecture and responsibilities

The Service design uses the client worker as the enforcement point. The NodeAgent compiles source and backend grants from Kubernetes state. kube-proxy chooses a backend and programs destination NAT. MisoKube's nftables guard can then compare the requested VIP with the backend kube-proxy actually selected before Linux decides where to route the packet. Linux conntrack stores the flow's original and reply tuples. MisoKube's TC programs use the conntrack mark to steer replies back through the guard and reverse NAT. This places Service authorization where both tuples are available and keeps the existing Linux routes and VXLAN overlay for delivery. [Service guard](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/guard.go#L44) · [Remote routes](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/noderouting/routing.go#L111) · [Conntrack lookup](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/bpf/service_reply.h#L66)

```mermaid
flowchart LR
    K8s[Kubernetes objects] --> Watch[NodeAgent Service watcher]
    Local[Local Pod UID and interface] --> Watch
    Watch --> Sets[nftables source and backend sets]
    Watch --> Gen[Persisted allocation generation per VIP]
    Gen --> Guard
    Watch --> DNS[Pinned CoreDNS backend map]
    Proxy[kube-proxy] --> NAT[Linux Service NAT and conntrack]
    Sets --> Guard[Request and reply authorization]
    DNS --> TC[Pod veth and VXLAN TC]
    NAT --> Guard
    NAT --> TC
```

MisoKube's responsibility is network reachability. It controls which managed sources can open a connection to a Service and which translated backends can receive it. CoreDNS still supplies the records it serves. For an application such as a shared logging or storage API, the service's own authorization controls which data an allowed caller may read or write. The built-in infrastructure grants cover standard CoreDNS queries and CoreDNS API bootstrap. Ordinary tenant-owned add-ons can use the same-tenant rule when deployed as supported ClusterIP Services. The compiler excludes `kube-system` from ordinary tenant ownership, so other shared add-ons receive no built-in grant. Node-side CSI volume mounts and host-originated traffic use separate paths. [Tenant ownership rules](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/policy.go#L241) · [Infrastructure grants](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/dns.go#L64)

### Network topology

```mermaid
flowchart LR
    subgraph A["Worker A · client worker"]
        Client["Client Pod"] --> Veth["Client host veth · TC ingress"]
        Veth --> Linux["Linux NAT, routing and conntrack<br/>MisoKube nftables guard"]
        Linux --> Local["Local backend Pod"]
        Linux --> VA["VXLAN interface · TC ingress for replies"]
    end
    subgraph B["Worker B · remote backend worker"]
        VB["VXLAN interface · TC ingress for requests"] --> Remote["Remote backend Pod"]
    end
    VA <-->|"VXLAN over the node network"| VB
```

The lab used separate single-backend Services to exercise each placement. The client sends to a virtual IP and Linux looks up the corresponding NAT rules on Worker A. After authorization, the request goes to a local Pod host route or crosses the node network via VXLAN. Each worker has one shared VXLAN interface. [Kind topology](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/config/cluster/kind_cluster_deployment.yaml) · [VXLAN configuration](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/noderouting/vxlan.go#L12) · [Service fixture](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/hack/e2e/service-policy.py#L235)

### Direct Pod traffic

For a known destination Pod IP, TC checks the source interface, destination tenant and both Pod identity leases. TC hands authorized TCP and UDP to Linux so direct Pod connections and Service connections share conntrack. When both would create the same reply tuple, Linux can translate the source port and preserve the Pod source address. The guard checks the selected local veth or managed VXLAN device. Direct ICMP uses the TC redirect path. A request to a VIP in the Service CIDR enters Linux for kube-proxy NAT and Service authorization. [Pod TC decision](../pkg/ebpf/bpf/tc_router.c) · [Direct routing rules](../internal/servicepolicy/guard.go) · [Acceptance case D5](vcluster-service-specification.md#acceptance-checks)

## Service request and reply processing

1. **Compile the grants.** The NodeAgent watches Tenants, Namespaces, Services, EndpointSlices, Pods and, when the API is available, IPAddresses. The source must match the managed Pod's UID, IPv4 address and host interface. The compiler uses the administrator-owned `misokube.com/tenant` Namespace label and a live Tenant to group sources and Services. For an ordinary Service, it checks EndpointSlice ownership, backend Pod identity, selector membership, readiness and the frontend-to-target port mapping. [Policy compiler](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/policy.go#L53) · [Local Pod identity](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/ebpfmanager/servicepods.go#L11)
2. **Authorize the request after translation.** The IPv4 nftables filter runs at PREROUTING priority `-90`, after kube-proxy destination NAT and before the routing decision. A managed source must match its host interface and source IP, the original VIP, protocol and Service port, and the selected backend IP and port. The first authorized request sets the Service steering bit and the allocation generation on its conntrack entry. Later requests must match the current generation. The guard drops managed requests with unapproved DNAT or Service destinations. [Request and generation checks](../internal/servicepolicy/guard.go)
3. **Deliver and recheck the reply.** On a same-node reply, backend Pod-veth TC uses the source's assigned interface and looks up the marked reply in Linux conntrack. For a cross-node reply, that lookup occurs at VXLAN ingress on the client worker. TC sends matching replies through Linux to recheck the grant and allocation generation before reverse NAT. Withdrawn grants leave the mark in place so the guard continues to see and drop replies while the conntrack entry exists. [Pod TC](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/bpf/tc_router.c#L123) · [VXLAN TC](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/bpf/node_router.c#L76) · [Reply rule](../internal/servicepolicy/guard.go)

### Eligibility and policy state

- **Source identity.** The compiler joins the local datapath snapshot to API Pods by UID and IP. It checks that both the IPv4 address and the host ifindex identify a unique managed source. It derives tenant ownership from a live Namespace and Tenant. The kernel receive path matches the ingress interface and source IPv4 address from that verified snapshot. Direct Pod forwarding uses the tenant identity already attached to the veth and recorded in the Pod map. [Compiler identity checks](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/policy.go#L151) · [Request match](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/guard.go#L134) · [Remote Pod identity](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/podwatcher/reconcile.go#L225)
- **Backend identity.** The supported ordinary Service has a single IPv4 ClusterIP and a selector. Associated EndpointSlices must have the matching Service controller owner and expected Kubernetes controller label. For each eligible ready endpoint, the Pod's UID, IP, namespace and labels must match the endpoint and selector. The compiled frontend port and backend target port must agree with the Service, EndpointSlice and Pod. An inconsistent slice or port mapping prevents compilation of the relevant Service grant. [ClusterIP and backend validation](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/policy.go#L270)
- **Policy representation.** The `misokube_service` nftables table uses one source set keyed by host ifindex and IPv4 address for each compiled policy, plus a reply-source set keyed by the conntrack original client IPv4 address. Its backend set contains the original VIP, transport protocol, Service port, backend IPv4 address and target port. Both directions use the same backend tuple set. The reply chain uses conntrack's original and reply tuples to recover the authorized address pair even when the reply arrived through another interface. [Set schema and matching](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/guard.go#L98)

### Service VIP reuse

Deleting a Service releases its ClusterIP. A later Service can receive that address through allocation or explicitly request it with `spec.clusterIP`. Even the same Namespace, Service name, port and backend Pod can reappear under a new Service UID. A surviving conntrack entry for the old Service can therefore have the same original and translated addresses and ports as its replacement.

1. **Identify the allocation.** For each VIP the watcher binds the Service UID to the owning Tenant's name and UID, or to the shared infrastructure grant name. When the `networking.k8s.io/v1` IPAddress API is available, the watcher also requires a live IPAddress named for the VIP whose parent is that Service, and includes the IPAddress UID. A changed UID triggers reconciliation even when all the numeric tuples match. If the API is unavailable (HTTP 404 on list), the Service and tenant identities still distinguish deleted and recreated Services. A release and reacquisition by the *same* Service UID can go undetected in that mode. Other list errors prevent startup. [Allocation identity](../internal/servicepolicy/allocations.go) · [API discovery](../cmd/daemon/run.go) · [Watcher](../internal/servicepolicy/watcher.go)
2. **Persist the generation.** Each client worker keeps one record per observed VIP in the NodeAgent state store. It reserves a new generation when the allocation identity changes or a previously authorized backend IP is assigned to a different Pod UID. The record survives temporary Service or endpoint withdrawal. The reservation precedes publication of the nftables snapshot. Reopening the same store preserves the generation across a daemon restart. Generations range from 1 through 16,383 per VIP per worker. If another generation is required at the limit, the worker retires only that VIP and continues publishing unrelated grants. The retirement record survives restarts so an old conntrack tag cannot be reused. A state-store read or write failure still triggers the worker's deny-only fallback. [Persistent generations](../internal/servicepolicy/generation.go) · [Restart test](../internal/servicepolicy/generation_test.go)
3. **Check both directions.** After the source and backend match, an nftables verdict map indexed by the original VIP selects its current generation. Only an unconfirmed conntrack entry in the original direction with clear reserved bits can acquire the tag. Existing entries must already carry the current tag, including on the reply path. Confirmed UDP entries can still appear as `ct state new`, which is why the guard checks confirmation explicitly. TC continues to steer replies on bit 30. The generation check uses nftables and adds no eBPF programs or maps. [nftables rules](../internal/servicepolicy/guard.go) · [TC steering](../pkg/ebpf/bpf/service_reply.h)

The sequence shows a same-tenant replacement that reuses the backend Pod and VIP. Generations 1 and 2 illustrate successive allocations on the client worker. The same worker checks replies from both local and cross-node backends.

```mermaid
sequenceDiagram
    participant K as Kubernetes API
    participant W as Client worker
    participant P as Backend Pod
    K-->>W: Original Service owns the VIP
    W->>W: Tag authorized connection with generation 1
    W->>P: Forward request
    Note over P: Hold the reply
    K-->>W: Replacement Service gets the same VIP
    W->>W: Persist generation 2 and install replacement policy
    P-->>W: Release reply on the old connection
    W->>W: Drop reply tagged with generation 1
    Note over W: Fresh request to the reused VIP
    alt Current tenant and backend match
        W->>P: Tag new connection with generation 2 and forward
        P-->>W: Reply on the new connection
        W->>W: Recheck and reverse NAT to the VIP
    else Source has no grant to this Service
        W->>W: Drop before backend delivery
    end
```

The policy change takes effect when the worker installs the new rules. The live fixture waits for a request that only the replacement can serve before releasing the old reply. [VIP reuse test results](service-review-findings.md#service-vip-reuse)

### Local and remote forwarding

After the guard authorizes the request, Linux selects a route. For managed same-worker delivery, the forward hook checks the selected output veth against the compiled backend identity. Marked local replies must arrive on the corresponding veth. A remote backend is reached through the existing remote Pod CIDR route and VXLAN neighbor and forwarding database entries. The receiving worker sees the translated Pod destination. Ordinary cross-node Service enforcement relies on the origin worker having applied the guard. On return, the client worker handles Service identity and reverse NAT, so the two placements present the same VIP as the reply source. [Local backend check](../internal/servicepolicy/guard.go) · [Local Pod networking](../pkg/network/veth_linux.go) · [Remote route reconciliation](../internal/noderouting/routing.go) · [VXLAN program](../pkg/ebpf/bpf/node_router.c)

#### Same-node Service packet flow

```mermaid
sequenceDiagram
    participant C as Client Pod
    participant H as Worker A Linux
    participant G as nftables guard
    participant T as Backend host veth TC
    participant B as Backend Pod
    C->>H: Send to Service VIP port 8080 via client veth TC
    H->>G: After kube-proxy DNAT, check original VIP and selected backend
    alt Tenant and backend grant matches
        G-->>H: Tag a new entry or verify its generation
        H->>G: Check routed output veth and generation
        alt Output veth matches the verified backend
            H->>B: Deliver to backend Pod IP port 18080
            B->>T: Reply from backend Pod IP port 18080
            T->>H: Pass marked reply into Linux
            H->>G: Recheck backend ingress veth, grant and generation
            alt Identity, grant and generation are current
                G-->>H: Allow reply
                H-->>C: Reverse NAT to source VIP port 8080
            else Check fails
                G--xH: Drop reply
            end
        else Check fails
            G--xH: Drop before backend delivery
        end
    else Cross-tenant or otherwise unapproved request
        G--xH: Drop before backend delivery
    end
```

In the lab, a Tenant A request to the local Service at `10.96.25.112:8080` translated to Pod `10.244.1.17:18080`. The application received the request on port `18080`, and the client received the reply from `10.96.25.112:8080`. A Tenant B request to the same VIP and port was denied before reaching the application. [Fixture ports and assertions](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/hack/e2e/service-policy.py#L240) · [Two-tenant results](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/docs/service-implementation-plan.md#observed-baseline)

#### Cross-node Service packet flow

```mermaid
sequenceDiagram
    participant C as Client Pod on A
    participant H as Worker A Linux
    participant G as Worker A nftables guard
    participant V as Worker A VXLAN ingress TC
    participant W as Worker B VXLAN ingress TC
    participant B as Backend Pod on B
    C->>H: Send to Service VIP port 8080 via client veth TC
    H->>G: DNAT selects remote Pod IP port 18080
    G-->>H: Authorize tuple and bind flow to allocation
    H->>W: Route translated request over VXLAN
    W->>B: Deliver to the local Pod peer
    B->>V: Return via backend host veth TC and VXLAN
    V->>H: Look up the marked reply and pass it to Linux
    H->>G: Recheck grant and allocation generation
    G-->>H: Allow reply
    H-->>C: Reverse NAT to source VIP port 8080
```

The diagram shows the successful round trip. Worker A drops an unapproved request before it can enter VXLAN. Worker B receives a packet already addressed to the backend Pod, and the marked Service connection remains on Worker A. On VXLAN ingress, Worker A can identify the reply and send it through the same guard and reverse NAT path as a local reply. [Request and reply guard](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/guard.go#L62) · [VXLAN ingress lookup](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/bpf/node_router.c#L74)

## Shared CoreDNS policy

```mermaid
flowchart LR
    P["Managed Pods in either tenant"]
    D["kube-dns Service VIP"]
    C["Verified CoreDNS Pods"]
    A["Kubernetes API Service VIP"]
    P -->|"Query TCP or UDP 53"| D
    D -->|"DNAT and DNS grant"| C
    C -->|"Separate TCP 443 bootstrap and watch connection"| A
    P -.->|"Direct Pod-IP query blocked"| C
    P -.->|"Tenant access to API VIP blocked"| A
```

The API connection is made by CoreDNS for Kubernetes data. The Pod's DNS request and reply follow the Service packet flows above, with port 53 and the dedicated DNS grant. The API grant includes verified CoreDNS Pods before readiness, while DNS queries go to eligible ready backends. [CoreDNS and API grants](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/dns.go#L64)

**Workloads to DNS.** The compiler recognizes `kube-system/kube-dns` and validates its selector and EndpointSlices against CoreDNS Pods using the `coredns` ServiceAccount. Eligible clients use the VIP on TCP or UDP port 53, and eligible ready backends serve those requests. The Pod-veth program uses verified DNS backend addresses to reject direct Pod-IP access. The service-aware Pod TC variant replaces the earlier broad `default`-tenant exemption with an ordinary tenant match and the scoped DNS paths. [DNS compiler](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/dns.go#L34) · [Backend verification](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/dns.go#L131) · [Pod TC checks](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/bpf/tc_router.c#L132)

**CoreDNS to the API.** A separate grant permits verified CoreDNS Pods to reach the standard `default/kubernetes` VIP on TCP 443 and validates the published API endpoint. It includes eligible CoreDNS Pods that are still unready so they can bootstrap. In a separate live check, both tenant client Pods resolved the API Service to `10.96.0.1`, and both TCP connections to port 443 timed out. API authentication and RBAC still apply to clients that establish a connection. [API grant](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/dns.go#L74) · [API endpoint checks](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/dns.go#L154)

**DNS across nodes.** The client worker first validates the VIP and backend in nftables. After VXLAN decapsulation, the backend worker checks for a known remote source and a verified local CoreDNS destination on TCP or UDP port 53. The Pod watcher includes the remote tenant identities that a worker hosting CoreDNS needs for the request and return paths. At the client worker, a DNS reply must match the marked conntrack flow before it is passed to Linux. The receiving worker trusts the origin worker's Service check because it sees the translated packet. [Remote DNS handling](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/bpf/node_router.c#L76) · [Remote identity reconciliation](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/podwatcher/reconcile.go#L200)

**Record visibility.** CoreDNS retains a cluster-wide view of Service records. Tenant A successfully resolved known Tenant B names for regular Services and headless Services, then failed to reach those returned VIPs and Pod IPs over TCP and UDP. That is evidence for application traffic isolation in the tested paths. DNS metadata remains visible across tenants. [Two-tenant results](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/docs/service-implementation-plan.md#observed-baseline)

## eBPF programs and maps

| Component | Implementation |
| --- | --- |
| TC program variants | `tcFirewallService` and `nodeRouterService` are generated from `tc_router.c` and `node_router.c` with `MISOKUBE_SERVICE_REPLIES`. The NodeAgent selects them by default at the existing Pod-veth and VXLAN ingress enforcement hooks. The generated Go bindings embed their compiled eBPF objects. [Build definitions](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/loader/gen.go#L15) · [Pod attachment](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/loader/loader.go#L679) · [VXLAN attachment](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/loader/loader.go#L778) |
| Shared eBPF map | `tc_dns_backends` is the one new pinned map. Both TC variants share the per-node hash at `/sys/fs/bpf/misokube/tc/tc_dns_backends`. It uses a four-byte IPv4 key and a one-byte membership value and supports up to 4,096 entries. The existing `tc_podIDs` and `tc_vxlan_ifindex` maps supply Pod and routing state. [Map declaration](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/bpf/service_reply.h#L7) · [Pinning and loader](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/loader/dns_backends.go#L13) |
| Conntrack integration | The programs call `bpf_skb_ct_lookup` and `bpf_ct_release` to read Linux's connection state. They check the reply direction and reserved mark bit. Service grants live in nftables and the DNS map records membership. [Reply identification](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/bpf/service_reply.h#L66) |

## NodeAgent startup and policy updates

1. **Discover the network configuration.** The daemon reads the IPv4 range from `ServiceCIDR/kubernetes` or uses the `--service-cidr` or `SERVICE_CIDR` override. It rejects a range that overlaps the node's Pod CIDR or the configured cluster Pod CIDR. Runtime images add nftables. Daemon RBAC grants read access for Namespaces, Services, EndpointSlices and Tenants, GET on the named ServiceCIDR, and list/watch access for IPAddresses. [CIDR validation](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/cmd/daemon/service.go#L15) · [RBAC](../config/rbac/daemon/role.yaml) · [Runtime image](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/Dockerfile)
2. **Start with an empty grant snapshot.** The NodeAgent installs a deny-only guard and clears the pinned DNS identities before recovering existing Pod networking. Both new Pod veths and host veths found during recovery receive the reserved interface group. The daemon waits for initial Service, Pod and node routing reconciliation before serving CNI requests. [Startup and recovery](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/cmd/daemon/run.go#L131) · [CNI readiness](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/cmd/daemon/run.go#L254) · [New veth](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/network/veth_linux.go#L105) · [Recovered veth](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/network/podveth_linux.go#L129)
3. **Reconcile grants from current API reads.** The NodeAgent batches informer events and reads the current objects periodically. A complete read can renew the 45-second nftables lease, including when policy is unchanged. For a DNS backend change it removes old shared grants, updates pinned DNS membership, then installs the new grants. The DNS map and nftables table update in separate steps. [Watcher and ordering](../internal/servicepolicy/watcher.go) · [Recovery scope](vcluster-service-specification.md#reconciliation-and-recovery)
4. **Retry failed updates.** An initial reconcile error prevents CNI startup. After startup, a failed API read leaves the existing kernel lease to expire. A failed policy write attempts to install a deny-only snapshot. The watcher retries both paths. Verification during partial kernel write failures remains open. [Reconcile failure handling](../internal/servicepolicy/watcher.go)

The tested setup used `10.96.0.0/16` for Services and `10.244.0.0/16` for Pods. The TC reply path requires Linux kernel BTF, the conntrack lookup functions and conntrack mark support. Reserve interface group `0x4d4b` and conntrack mark mask `0x7fff0000` on participating workers. Bits 16–29 hold the generation and bit 30 steers Service replies. The guard preserves bits 0–15 and 31. Connections marked by the earlier bit-30-only version need to reconnect after upgrade. [Interface group](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/cmd/daemon/service.go#L12) · [Conntrack mark layout](../internal/servicepolicy/guard.go)

## Verification results

| Scenario | Observed result |
| --- | --- |
| Ordinary IPv4 ClusterIP | Both tenants reached their own Services over TCP and UDP with same-node and cross-node backends. Tenant A also used a Service in a different namespace owned by Tenant A. Replies came from the Service VIP and port. |
| Cross-tenant ClusterIP | Denied in both directions over TCP and UDP on both placements. Clients timed out and backend logs contained zero matching requests. |
| DNS transport | Both tenants resolved records through the `kube-dns` VIP over TCP and UDP from both workers. A run with one pinned CoreDNS replica exercised local and remote resolution. Direct CoreDNS Pod-IP queries failed over both transports. |
| Foreign DNS records | Tenant A learned Tenant B's regular Service VIPs and the Pod IPs behind its headless Services. The TCP and UDP probes to those addresses timed out without reaching the backends. |
| Delayed UDP reply revocation | With an active grant a held reply arrived from the VIP. After Namespace grant withdrawal, fresh requests were denied and a reply already held by the backend was dropped on release. This passed on both placements. Direct Pod-IP UDP still worked, and restoring the label restored Service access. |
| VIP reassigned from Tenant A to Tenant B | On both backend placements the held TCP reply from A's old allocation failed to reach its client after B's Service became reachable. Fresh TCP and UDP calls worked for B. Calls from A timed out and neither backend logged them. |
| VIP reused in the same tenant | On both placements the Service UID changed while the VIP, primary port and backend Pod stayed the same. A held UDP reply failed to reach its client after the replacement-only port became reachable. Fresh TCP and UDP calls worked for the owner and were denied for the other tenant. |
| Direct Pods and external smoke | Direct same-tenant Pod pings passed. Cross-tenant pings failed in both directions on both placements. External-IP pings passed, and the subsequent Internet HTTP check failed to resolve `example.com`. |

The full Go test suite passed with the VIP reuse changes (`make test`). [Recorded Service and DNS evidence](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/docs/service-implementation-plan.md#observed-baseline) · [Service fixtures](../hack/e2e/service-policy.py) · [Connectivity smoke](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/hack/e2e/connectivity.sh)

## Reproducing the checked-in tests

Use a disposable kind cluster on a Linux host with Docker, kind, kubectl, Go, Clang and Python 3. The repository's default kind configuration uses one control plane, two workers, and iptables kube-proxy. Build the daemon and apply its RBAC from the same checkout as the test fixture and retain the manifest's correct cluster-wide Pod CIDR. Install Metrics Server before assigning the tenant fixtures. The lab used Metrics Server v0.8.0 with host networking and `ClusterFirstWithHostNet`, a serving port of `4443`, and the lab-only `--kubelet-insecure-tls` flag. Verify that `kubectl top nodes` works before creating the fixtures. [Kind configuration](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/config/cluster/kind_cluster_deployment.yaml) · [Make targets](../Makefile)

```bash
make test
make KIND_CLUSTER_NAME=misokube-services-review kind-e2e
# Install Metrics Server in kind-misokube-services-review before continuing.
kubectl --context kind-misokube-services-review top nodes
make KIND_CLUSTER_NAME=misokube-services-review kind-e2e-fixtures
make KIND_CLUSTER_NAME=misokube-services-review kind-service-policy-test
make KIND_CLUSTER_NAME=misokube-services-review kind-service-revocation-test
make KIND_CLUSTER_NAME=misokube-services-review kind-service-vip-reuse-test
```

The Service test checks exact reply addresses and uses unique payloads to check backend delivery independently of client timeouts. The revocation test uses separate namespaces and restores the tenant binding after each withdrawal. The pinned CoreDNS placement and tenant API VIP probes were separate lab runs. [Test implementation](../hack/e2e/service-policy.py)

The VIP reuse fixture deletes the old Service while its backend holds a reply, explicitly requests the released address, and verifies the replacement has the same VIP and a different Service UID. Before releasing the reply, it confirms that the replacement already serves the new owner. In the same-tenant case it probes a port available only on the replacement (UDP 8081), leaving the held flow on UDP 8080 and the same backend. It checks the old backend's release log and the client's delivery result, then checks fresh TCP and UDP requests against both backend logs. Each case runs with a local and a remote backend. [VIP reuse fixture](../hack/e2e/service-policy.py)

## Trust assumptions and open validation

- **Admission webhook trust.** The kind lab's registered webhook CA was checked for the historically exposed key, and a server-side dry run verified tenant Pod admission. The installation check and rotation procedure apply separately to each cluster. [Webhook credential exposure and recovery](webhook-credential-exposure.md)
- **Ownership.** The guard assumes administrator-controlled Namespace bindings and trusted EndpointSlice writers. The compiler checks stored object identity and ownership before compiling a tuple. Kubernetes admission and RBAC determine who can write those objects. [Backend validation](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/policy.go#L323)
- **Workers and overlay.** The Service path assumes trusted origin workers and the existing VXLAN underlay. The receiving worker has the translated tuple. For remote CoreDNS requests it checks source and destination Pod membership and the DNS port. Broader overlay validation remains open. [VXLAN receive path](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/pkg/ebpf/bpf/node_router.c#L76)
- **State and lifecycle.** Generation checks apply after the client worker installs the new snapshot and while conntrack can still identify the traffic as a Service flow. If the entry has expired or been removed, a later packet addressed directly to a Pod follows ordinary Pod policy. The generation record must outlive any marked entries for that VIP. When the same Service IP is authorized for a different Pod UID at a previously used backend IP, its generation advances. A same-worker forward check also verifies the CNI veth associated with the compiled backend identity. The grant-withdrawal fixture holds both established TCP and UDP replies while a worker withdraws a Service grant. [Generation handling](../internal/servicepolicy/generation.go) · [Guard rules](../internal/servicepolicy/guard.go) · [Reply fixture](../hack/e2e/service-policy.py)
- **Traffic classes.** Direct control-plane addresses, host networking, NodePort and LoadBalancer ingress, Service aliases, IPv6 and hairpin traffic need separate validation. The external HTTP result leaves external DNS and general egress open. The [Service findings and IEEE review response](service-review-findings.md) records the review coverage and remaining benchmark work.
