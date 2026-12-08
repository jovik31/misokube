# MisoKube Service Findings for the IEEE Access Review

MisoKube now enforces tenant access to selector-backed IPv4 ClusterIP Services from managed Pods. Same-tenant TCP and UDP requests work through the Service VIP, and cross-tenant requests are denied in the tested configurations. In the shared CoreDNS configuration, host records remain visible to clients allowed to use that resolver. Registered vClusters now require a host administrator's opt-in to access the host resolver. [vCluster DNS policy](vcluster-service-specification.md#direct-egress-and-shared-services)

The original results compare the `thesis-evaluation-final` baseline at `960f6e6` with the Service feature at `2cbe5dc`. A follow-up run exercised Service VIP reuse and reran the ordinary Service, DNS and UDP revocation fixtures. Live tests used Kubernetes 1.33.1 in kind with one control plane, two workers, two tenants, and kube-proxy in iptables mode. [Feature commit](https://github.com/jovik31/misokube/commit/2cbe5dcf87d11652d39702bd539f397defc3d053) · [Recorded baseline and feature results](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/docs/service-implementation-plan.md#observed-baseline)

## Findings and implemented changes

The baseline already let unknown IPv4 destinations, including Service VIPs, enter Linux for kube-proxy processing. Service tests observed TCP timeouts and UDP replies sourced from the backend Pod IP. The TC fast path could deliver replies before Linux reversed Service NAT. The baseline also delivered some cross-tenant UDP requests to a backend despite client timeouts. Backend logs were therefore essential to establish whether denied requests had actually reached the application. [Baseline observations](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/docs/service-implementation-plan.md#observed-baseline)

CoreDNS had two distinct failures. It timed out reaching the Kubernetes API through its VIP during startup. After a diagnostic run made one resolver ready, headless names resolved through that resolver's Pod IP and queries through the `kube-dns` VIP still timed out. In the working feature configuration, the API bootstrap grant and the Service reply path were in place, and the kind Pod CIDR matched the actual addresses so the local masquerade rule applied. Both replicas reached readiness through the API VIP. [Baseline and default-on results](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/docs/service-implementation-plan.md#observed-baseline)

kube-proxy selects backends and applies destination NAT. MisoKube checks the managed source, original Service address and port, and selected backend after translation. The NodeAgent builds its grants from the administrator-controlled Namespace tenant binding and verified EndpointSlices. TC sends marked replies through Linux for grant revalidation and reverse NAT. [Policy compiler](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/policy.go#L53) · [Request and reply guard](../internal/servicepolicy/guard.go)

The shared DNS grant allows eligible managed Pods to query `kube-system/kube-dns` through the VIP on TCP and UDP port 53. MisoKube blocks direct queries to CoreDNS Pod IPs. A separate grant lets verified CoreDNS Pods reach the Kubernetes API VIP on TCP 443, including during startup. MisoKube controls these network paths. DNS answer selection and authorization of records in any shared application belong to the service offering that data. [CoreDNS and API grants](https://github.com/jovik31/misokube/blob/2cbe5dcf87d11652d39702bd539f397defc3d053/internal/servicepolicy/dns.go#L34)

```mermaid
flowchart LR
    C[Managed Pod sends to Service VIP] --> N[Linux applies kube-proxy DNAT rules]
    N --> G{Source, backend and allocation checks pass?}
    G -->|Yes| B[Backend Pod receives request]
    G -->|No| X[Drop before backend delivery]
    B --> T[TC passes marked reply to Linux]
    T --> R{Grant and allocation still current?}
    R -->|Yes| S[Reverse NAT restores the reply source VIP]
    R -->|No| Y[Drop reply]
```

See the [network topology](service-implementation-review.md#network-topology), [same-node packet walk](service-implementation-review.md#same-node-service-packet-flow), and [cross-node packet walk](service-implementation-review.md#cross-node-service-packet-flow) for the interfaces and return paths. The [CoreDNS diagram](service-implementation-review.md#shared-coredns-policy) shows the separate DNS query and API bootstrap connections.

## Verified behavior

| Scenario | Observed result |
| --- | --- |
| Same-tenant ClusterIP TCP and UDP | Both tenants reached their own backends on the same worker and across workers. Replies arrived from the Service VIP and port. Tenant A also reached an eligible Service in another Namespace owned by Tenant A. |
| Cross-tenant ClusterIP TCP and UDP | Both directions were denied on both placements. The clients timed out and backend logs contained zero matching requests. |
| Direct Pod traffic | Same-tenant pings using Pod IPs passed on both placements. Cross-tenant pings were denied in both directions. |
| Shared DNS and DNS metadata | Both tenants resolved records through the DNS VIP on TCP and UDP. Local and remote resolver paths worked, and direct queries to resolver Pod IPs failed. Tenant A resolved Tenant B's regular and headless Service names. TCP and UDP probes to the returned VIPs and Pod IPs failed without reaching the backends. |
| API VIP | Verified CoreDNS replicas initialized using the VIP. In a separate ad hoc probe, both ordinary tenant clients resolved the API Service name and timed out connecting to TCP 443. |
| Delayed UDP reply after grant withdrawal | A held reply arrived from the VIP while the grant was active. After withdrawal, fresh requests and a reply released from an already authorized flow were blocked on both backend placements. Restoring the grant restored Service access. |

The Service and grant-withdrawal fixtures can be rerun with `make kind-service-policy-test` and `make kind-service-revocation-test` on the prepared cluster. [Lab setup](service-implementation-review.md#reproducing-the-checked-in-tests) · [Service test fixture](../hack/e2e/service-policy.py) · [Connectivity fixture](../hack/e2e/connectivity.sh)

## Service VIP reuse

A replacement Service can receive the same ClusterIP as a deleted Service while the client worker still tracks a connection to the old one. MisoKube records an allocation generation on each authorized Service connection. Once the client worker installs the replacement policy, a surviving connection tagged for the previous allocation fails the check. This also covers replacement Services that belong to the same tenant and use the same backend and ports. [Allocation lifecycle diagram](service-implementation-review.md#service-vip-reuse)

| Who owns the replacement? | How the fixture established the replacement was live | Result with a same-node and a cross-node backend |
| --- | --- | --- |
| Tenant B receives Tenant A's old VIP | B reached its own backend through the reused VIP before A's old backend released a held TCP reply. | A received no old reply. Fresh TCP and UDP succeeded only for B. Neither backend logged A's denied requests. |
| Tenant A recreates its own Service | A reached a UDP port unique to the replacement. The original UDP port and backend Pod stayed the same while the backend held a reply. | A received no old reply. Fresh TCP and UDP succeeded for A. Tenant B's requests reached neither backend. |

All four cases passed on the two-worker kind cluster. Run `make kind-service-vip-reuse-test` with the same cluster configuration to reproduce them. The Go suite (`make test`) also passed. It covers generation persistence across a store reopen, a changed allocation UID with otherwise identical policy, and refusal to reuse a generation when the counter is exhausted or its stored record is damaged. [Live fixture](../hack/e2e/service-policy.py) · [Watcher tests](../internal/servicepolicy/watcher_test.go) · [Generation tests](../internal/servicepolicy/generation_test.go)

## vCluster acceptance and recovery

The vCluster 0.36.0 fixture on Kubernetes 1.33.1 passed S1–S12 and the
direct Pod-IP isolation check. Both tenants could reach local and remote
Services and their own CoreDNS. The foreign Service probes produced neither
replies nor backend log tokens. The wrong-tenant backend fixture withdrew
the grant and logged `invalid_endpointslice_ownership`.
[Test matrix and reproduction](vcluster-service-specification.md#acceptance-checks)

The replacement backend kept its IPv4 address under a new Pod UID after the
old backend grant was withdrawn. Fresh TCP and UDP probes succeeded after
the host controller published the replacement. The compiler regression test
holds the old EndpointSlice target UID constant and confirms that the reused
IP alone cannot restore the grant.
[Stale EndpointSlice regression](../internal/servicepolicy/policy_test.go#L90)

During the worker's API outage, the connected worker withdrew a deleted
Service's grant while the partitioned worker retained its cached grant and
could reach an unchanged local Service. The isolated worker withdrew the old
grant within 0.4 seconds of restoring API connectivity in the final run.
Restarting the remote kind worker restored remote TCP and UDP Service traffic
within 33.1 seconds. This run preceded the bounded policy lease. Physical-host
reboot behavior remains open.
[Reconciliation and recovery](vcluster-service-specification.md#reconciliation-and-recovery)

All 16 live acceptance checks passed in that run. The median TCP connect
and echo time for 20 probes per path was 0.249 ms direct and 0.303 ms through
ClusterIP locally, and 0.368 ms direct and 0.424 ms through ClusterIP remotely.
This sample describes the tested kind fixture.
[Evidence and timing procedure](vcluster-service-specification.md#acceptance-checks)

### Host services and bounded policy freshness

All 18 live checks passed in the expanded kind suite. It denied host CoreDNS
to both registered tenants over TCP
and UDP. Setting the host Namespace opt-in allowed Blue to query the shared
resolver while Red remained denied. Removing the annotation restored the
denial. Both tenants could still use their virtual APIs, and ordinary Pods
could reach neither the direct host API endpoint nor the host Metrics Server.

The prolonged API partition showed that the isolated worker could briefly use
its cached policy, then denied an unchanged Service when the kernel lease
expired. After reconnect, the unchanged Service recovered and the deleted
Service stayed denied. In that run, the 45-second lease applied to the
managed IPv4 Linux path. The current release also expires the direct Pod
identity snapshot used by TC at the sender and receiver.
[Expanded test matrix](vcluster-service-specification.md#acceptance-checks)

### Host Namespace binding

On the Kubernetes 1.33.1 lab, admission refused to change the tenant binding,
remove registration, register an existing unbound Namespace, or lower Pod
Security below Baseline. The status and finalize subresources allowed normal
updates and rejected registration changes. A temporary Namespace that already
had the correct tenant label registered successfully and could be deleted
normally. The policy also allowed the host DNS opt-in and its withdrawal.
All 18 vCluster acceptance cases passed with the policy and the backend
identity checks installed, including lease expiry during an API outage and
TCP and UDP recovery after a worker restart.
[Admission policy](../config/admission/vcluster-namespace.yaml)

## Coverage of the IEEE Access comments

| Comment | Addressed by the implementation and tests | Open scope |
| --- | --- | --- |
| Reviewer 1, comment 3, shared services | A narrow CoreDNS grant replaces the broad shared default-tenant path. Tests distinguish DNS discovery from access to the discovered application addresses. | DNS metadata confidentiality and data authorization within shared applications are service-level responsibilities. |
| Reviewer 2, comment 4, traffic classes and negative tests | Tests cover cross-tenant ClusterIP delivery and delayed replies after VIP reassignment. Packet-flow diagrams cover ClusterIP and DNS, and a direct Pod smoke test covers ICMP. [VIP reuse results](#service-vip-reuse) | Host networking, NodePort, LoadBalancer ingress, aliases, hairpin traffic, fragments, non-IPv4 traffic and broader overlay behavior need separate validation. |
| Reviewer 2, comment 8, comparable features and performance | The Service feature boundary is explicit. kube-proxy provides backend selection and NAT, and MisoKube enforces tenant network access. | A matched-settings feature comparison and measurements of direct Pod-IP versus ClusterIP overhead remain open. The kind results establish functional behavior. |
| Reviewer 3, Service reachability and external paths | The baseline trace explains how VIP traffic reaches Linux. Tests cover ClusterIP and shared DNS. At the API VIP, verified CoreDNS Pods could connect and ordinary tenant clients were denied. | Direct node and control-plane addresses need separate validation. External-IP pings passed, and the subsequent Internet HTTP check failed to resolve `example.com`. |

The VIP reuse tests cover surviving Service flows once the client worker has
installed the replacement policy. In the follow-up L1 test, the allocator
withheld each retired address while the old policy could still be active.
Both same-worker and cross-worker TCP streams stopped at backend replacement.
With the same Service UID and backend IP, the replacement Pod received a new
generation and fresh TCP and UDP reached it. L4 observed the host veth down
and direct traffic denied while the terminating Namespace's backend container
still ran. The grant-withdrawal fixture holds replies on established TCP
connections and UDP flows, confirms fresh VIP requests are denied, and checks
that the backend still answers direct requests.
[Policy and recovery](vcluster-service-specification.md#reconciliation-and-recovery) ·
[Acceptance scenarios](vcluster-service-specification.md#acceptance-checks)

In the same lab, host admission refused general NodePort and LoadBalancer
Services and external IPs. The registered API Service stayed available and
the syncer could set its CIDR annotation. Issuing a new webhook serving
certificate changed its serial under the same CA on the same Pod. A fresh
vCluster kept its PVC and virtual ConfigMap when its control-plane Pod was
replaced.
[Host Service admission](../config/admission/vcluster-services.yaml) ·
[Webhook TLS](webhook-credential-exposure.md) ·
[Storage requirements](../tenant-api/README.md)

## Admin release isolation review

The claim is tenant isolation for managed IPv4 Pod traffic and the specified
Services on fully upgraded workers. It depends on trusted host administration,
syncers, workers and enforcement of the VXLAN underlay boundary. The external
vCluster API uses kube-proxy. Admission reserves its selector for native
controller Pods, and preflight checks the live backend identities and addresses
before an upgrade. Tenant deletion waits for bound Namespaces, and a restore
uses the original tenant principal. [Deployment assumptions](vcluster-service-specification.md#deployment-trust-boundary) · [Pod admission](../config/admission/vcluster-services.yaml) · [Preflight](../hack/install/preflight.sh)

The six-tenant kind run covered 72 workload Pods and 60 workload Services.
All 10,062 matrix probes across baseline, withdrawal and restoration met their
expected outcomes. The daemon recorded 54–184 Kubernetes API requests per
worker per minute in the sampled windows. This qualifies the tested scale on
kind. The direct-identity table limit is 4,095 relevant Pod IPs per worker,
and packet forwarding and API-load capacity need qualification on the intended
node and storage profile. [Scale runner](../hack/e2e/vcluster-scale.py) · [API request counters](../cmd/daemon/api_usage.go)

The worker partition case closed both local and cross-worker direct Pod paths
after lease expiry and recovered them when it could read the API again.
Packet captures of a subsequent TCP timeout showed that a direct SYN-ACK
matched a surviving Service conntrack tuple and arrived with the Service VIP
as its source. Authorized direct TCP and UDP now join the Service flows in
Linux conntrack after TC authorization. In the follow-up kind run, an ordinary
TCP port reuse hit the same conditions. Conntrack assigned the direct flow a
distinct on-wire source port, and both requests reached the same backend and
received their expected replies. Acceptance case D5 checks the direct and
Service entries for TCP and UDP on both placements. [Direct Pod traffic](service-implementation-review.md#direct-pod-traffic) · [Acceptance checks](vcluster-service-specification.md#acceptance-checks)

The IEEE Access draft describes the original TC forwarding path and measures
cross-node TCP throughput with iperf3 and direct Pod HTTP latency with Fortio.
Measurements intended to describe the current dataplane need to use the new
conntrack path. Repeat functional and capacity checks on the target physical or
VM workers before qualifying the release for that environment.
