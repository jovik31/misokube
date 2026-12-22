# MisoKube threat model

**Review date** 18 December 2026 · **Revision** 2 · **Code baseline** [`5136e8f`](https://github.com/jovik31/misokube/commit/5136e8fb935ccfb86be314885dd9c2192b4a500d)
on `jovik31/ebpf-services`, plus the local VM lab and private image workflow.
The [historical results](service-review-findings.md) identify their own builds.
A particular deployment needs its own [decision record](#deployment-decision-record).

## Threat register

**Assume Red controls a virtual cluster, can run hostile Pods and knows
Blue’s addresses.** Can Red get a request into Blue, obtain its authority
or stop it from operating? Can a different attacker change the controls
that decide this? Each row starts with the access the attacker needs.

**Red can try both a direct Pod IP and a Service VIP.** The first path
depends on the source interface and tenant identities. The second also
depends on the original VIP and actual backend selected by kube-proxy.
Historical tests observed denials on both paths. A single foreign payload
at Blue’s receiver would invalidate the isolation claim even if Red saw a
timeout. The scope is managed, unfragmented IPv4 TCP and UDP in registered
vClusters. [Exact conditions](#conditions-for-applying-the-claim)

| Start with the attacker’s objective | IDs | First decision for the operator |
| --- | --- | --- |
| [Cross the tenant network boundary](#cross-the-tenant-network-boundary) | R26, R27, R07, R05, R11 | Check source identity and ownership independently of a successful ordinary denial. |
| [Reuse a withdrawn permission](#reuse-a-withdrawn-permission) | R28, R12, R16, R17, R18 | Determine which worker still trusts the old identity and when that changes. |
| [Bypass the worker enforcement path](#bypass-the-worker-enforcement-path) | R06, R29, R08, R09, R10 | Exclude untrusted peers and workloads with access to host enforcement. |
| [Gain control-plane authority](#gain-control-plane-authority) | R01, R02, R03, R04, R14 | Verify who can act as a host principal, provisioner, syncer or webhook. |
| [Reach shared services or other control planes](#reach-shared-services-or-other-control-planes) | R30, R34, R13, R32, R31 | Separate network reachability from access to the data returned. |
| [Publish, relay or exhaust a shared service](#publish-relay-or-exhaust-a-shared-service) | R15, R33, R35, R25, R23 | Check real listeners, application forwarding rights and shared capacity. |
| [Compromise releases, credentials or retained data](#compromise-releases-credentials-or-retained-data) | R21, R22, R24, R20, R19 | Check provenance, credential retirement and ownership after restore. |

### How to read criticality and priority

**Criticality describes the consequence if the attack succeeds.** Critical
means a foreign tenant receives protected traffic or data, or shared
enforcement or authority is lost. High means takeover of one tenant,
unauthorized exposure, material stale access or disruption of shared
service. Moderate means limited information disclosure. Raise the rating
if that information includes credentials or sensitive content.

The **35 vectors** include **8 tested**, **18 partial** and **9 external**
defences. Tested means a [recorded live case](service-review-findings.md)
exercised the stated outcome on an earlier build. Partial means an
implemented control covers part of the path or lacks matching live evidence.
External means the decisive protection belongs to the deployment or
application owner. None of these labels certifies the current cluster.

### Which attacks need work first?

| Follow-up priority | Critical | High | Moderate |
| --- | --- | --- | --- |
| Partial or external defence | P0 | P1 | P2 |
| Tested defence | P1 | P2 | P2 |

- **P0 · Establish protection before sharing.** Verify the missing control independently, block the path or exclude the affected deployment. Prioritize a tenant-reachable path and any failure that invalidates several other defences.
- **P1 · Validate on the target release.** Reproduce the stated outcome and check the remaining exposure before relying on the affected capability.
- **P2 · Maintain and monitor.** Retain regression coverage, check the named dependency and escalate if reachability or data sensitivity increases.

These are review priorities for this design. They express neither exploit
probability nor a count of confirmed vulnerabilities. A failed invariant,
observed exposure or evidence of compromised authority takes precedence
over any rating. Follow [incident response](#incident-response). Record
actual reachability, compensating controls and remaining risk in the
[deployment decision](#deployment-decision-record).

**Resolve these P0 questions first.** Each depends on a different source
of evidence. A successful Service test cannot close any of them.

| Attack paths | What must stop the attacker | What still needs proof |
| --- | --- | --- |
| False tenant identity or host escape · R05, R06, R07 | Host binding, effective workload restrictions and interface checks | Projected identity stays correct and no admitted runtime has an unguarded path. |
| Stolen host or provisioning authority · R01, R02, R03, R04, R14 | Restricted accounts, enrollment, native ownership and trusted admission | Effective grants, token custody and current trust bundles. An older webhook signing key is public. [Check affected trust](webhook-credential-exposure.md#check-an-installation). |
| Compromised enforcement or overlay · R08, R10, R29 | VM isolation, restricted fabric and exclusive host access | Evidence independent of the worker. A compromised kernel can falsify its own checks and logs. |
| Reuse of a retired identity or untrusted release · R18, R19, R20, R21 | External fencing, controlled restore, storage isolation and authenticated builds | Old instances and credentials cannot act, retained data belongs to the right owner and the approved code actually runs. |

The responsible team and next check appear in the final column of each
entry. Case IDs refer to the [acceptance matrix](vcluster-service-specification.md#acceptance-checks).
For example, S7 used host privileges. A tenant using only its virtual API
does not automatically have those rights. The rating scheme is local to
MisoKube. [Threat modeling method](https://owasp.org/www-community/Threat_Modeling) ·
[Risk assessment guidance](https://csrc.nist.gov/pubs/sp/800/30/r1/final)

### Cross the tenant network boundary

| Attack vector and required access | Criticality and consequence | What mitigates it today | Evidence, owner and remaining action |
| --- | --- | --- | --- |
| **R26 · Reach a foreign Pod directly** · *Tenant Pod* · Red knows a Blue Pod IP and sends traffic without using a Service. | **Critical** · Blue receives Red’s application data on a shared or remote worker. | **Tested** · [Pod TC](../pkg/ebpf/bpf/tc_router.c) binds the source to its veth and checks both live tenant identities. [Remote TC](../pkg/ebpf/bpf/node_router.c) checks ordinary remote pairs again. | **P1 · Network** · D1 observed working owner requests and no foreign TCP or UDP payload at the backend in both placements. Repeat both ways with independent receivers. Check each hook separately for R07. |
| **R27 · Call a foreign ClusterIP** · *Tenant Pod* · Red sends a request to a known Blue VIP and port. kube-proxy can select a real Blue backend. | **Critical** · A request reaches Blue through translation despite separate tenant identities. | **Tested** · The [nftables guard](../internal/servicepolicy/guard.go) checks the source, original VIP and port, protocol and actual translated backend against a grant. Unapproved translations drop. | **P1 · Network** · S1–S3 paired owner successes with foreign denials and backend observations. S4 covered an unallocated VIP. Check the actual proxy mode and guard order. Repeat on local and remote backends. |
| **R07 · Impersonate another Pod or a node** · *Compromised Pod* · A workload able to choose packet headers claims another source address on its managed interface. | **Critical** · A forged source could be treated as a tenant member or a trusted host. | **Partial** · The [veth program](../pkg/ebpf/bpf/tc_router.c) requires the source IPv4 entry to match the ingress interface index. A trusted host path uses different checks. | **P0 · Network** · D1 used ordinary clients. Only code inspection supports this specific defence. Confirm actual capabilities and hook coverage. Require independent evidence of source rejection for each allowed runtime. |
| **R05 · Claim another tenant’s identity** · *Virtual admin* · Red assigns Blue’s tenant label to its own workload or Service, or copies a Blue Service name. | **Critical** · The workload acquires a Blue attachment or a grant for Blue’s endpoints. | **Partial** · [Tenant resolution](../pkg/tenantmeta/metadata.go) rejects Pod-supplied tenant identity. [Admission](../config/admission/vcluster-namespace.yaml), CNI and compilation use the host Namespace binding. Service labels cannot confer membership. | **P0 · Platform** · S11–S12 covered Service names and labels. [Unit tests](../internal/cniserver/request_test.go) cover CNI ownership. Live Pod relabeling remains open. Verify projected Pod updates and unchanged attachment identity. |
| **R11 · Redirect a Service to a foreign Pod** · *Host slice writer* · A writer or faulty controller supplies an EndpointSlice pointing Blue’s VIP at a Red Pod. | **Critical** · Blue sends data to Red while believing it reached a Blue Service. | **Tested** · The [compiler](../internal/servicepolicy/policy.go) checks slice manager, Service UID, selector and live Pod UID, IP, readiness and ports. Inconsistent slices can withdraw the grant. | **P1 · Platform** · [S7](service-review-findings.md#automatic-withdrawal-and-recovery) used a privileged host fixture. Neither backend received data during withdrawal. Access recovered after removal. Restrict slice writers. Confirm the synced object set. A tenant’s host write rights require a separate check. |

### Reuse a withdrawn permission

| Attack vector and required access | Criticality and consequence | What mitigates it today | Evidence, owner and remaining action |
| --- | --- | --- | --- |
| **R28 · Deliver an old reply after VIP reuse** · *Former backend* · An old flow returns a delayed reply after the VIP has been withdrawn or reassigned. | **Critical** · A response from a previous tenant or allocation is accepted under the replacement identity. | **Tested** · The [guard](../internal/servicepolicy/guard.go) rechecks marked replies against the current tuple and [durable allocation generation](../internal/servicepolicy/generation.go). | **P1 · Network** · [Held replies](service-review-findings.md#service-vip-reuse) covered cross-tenant TCP and same-tenant UDP reuse plus withdrawal on both placements. Verify the new generation was installed before judging the old reply. Preserve generation history across upgrades. |
| **R12 · Inherit an old backend address** · *Replacement workload* · A new Pod receives a former backend IP before every client worker has observed the new Pod UID. | **High** · A same-tenant replacement receives a request intended for an earlier Pod. Foreign delivery escalates to Critical. | **Partial** · [Address retirement](../internal/nodeipam/manager.go) delays reuse. [Local binding](../internal/servicepolicy/allocations.go) checks UID and veth. A changed backend UID advances the generation when observed. | **P1 · Network** · L1 covered reuse and established sessions. The tunnel carries no intended backend UID. The remote check establishes tenant membership. Measure delivery before and after each worker learns the new UID. Require application identity where exact workload continuity matters. |
| **R16 · Continue traffic during an API partition** · *Formerly authorized client* · A client keeps using a prior permission while its worker misses a withdrawal. | **High** · Previously allowed traffic continues after an operator requests revocation. | **Partial** · The [watcher](../internal/servicepolicy/watcher.go) attempts active withdrawal on refresh failure. Direct and nftables leases each last 45 s from different start events. | **P1 · Reliability** · [Revised L2](service-review-findings.md#worker-partition-test-on-12-december-2026) observed active removal. Earlier L2 observed expiry. Revocation takes time. Record last accepted traffic relative to local withdrawal. Fence externally if traffic must stop immediately. |
| **R17 · Obtain a new attachment on a stale worker** · *Virtual admin* · A tenant requests placement on a worker losing policy readiness, including a toleration for the reserved taint. | **High** · A new workload starts where fresh authorization cannot be established. | **Partial** · [Admission](../config/admission/vcluster-services.yaml) restricts tolerations. A UID-bound heartbeat guides scheduling. [CNI ADD](../internal/cniserver/request.go) requires live reads and one continuous readiness epoch. | **P1 · Platform** · Revised L2–L3 exercised scheduling and recovery. [Unit tests](../internal/cniserver/request_test.go) cover interruption during ADD. Verify actual sandbox creation across loss and recovery. A scheduler binding alone is insufficient evidence of an attachment. |
| **R18 · Return a retired worker to the overlay** · *Old VM operator* · A lost or copied worker rejoins with retained addresses, routes or credentials after replacement. | **Critical** · Two machines claim the same network identity. A former peer could receive or originate trusted traffic. | **External** · [Lease ownership](../internal/policyhealth/lease.go) checks the Node UID and [routing](../internal/noderouting/routing.go) removes obsolete peers. MisoKube cannot power off or isolate the former VM. | **P0 · Infrastructure** · Worker change tests cover ordinary joins and removal. They do not prove exclusive ownership during a VM clone or rollback. Fence the old instance outside Kubernetes before address reuse. Verify unique worker identity, routes and credentials. |

### Bypass the worker enforcement path

| Attack vector and required access | Criticality and consequence | What mitigates it today | Evidence, owner and remaining action |
| --- | --- | --- | --- |
| **R06 · Run outside the managed Pod path** · *Virtual admin* · A workload requests host networking, host mounts, privileged access or a second network interface. | **Critical** · Traffic can avoid the managed veth or a workload can alter host enforcement. | **Partial** · The [webhook](../internal/webhook/pod_validation.go) rejects host networking for bound non-default tenants. [Enrollment](../hack/install/enroll-tenant.sh) sets a Pod Security level. Runtime and interface controls remain host duties. | **P0 · Platform** · Admission code and local tests cover selected restrictions. No live result establishes all effective exemptions, capabilities and interfaces. Review actual projected Pods, Pod Security exemptions, runtime classes and device access. Exclude unprotected interfaces. |
| **R29 · Misuse the local CNI channel** · *Host process* · A process granted access to the agent socket attempts to change or remove a Pod attachment. | **Critical** · An unauthorized caller affects another workload’s network identity or connectivity. | **Partial** · The [listener](../pkg/transport/uds/server.go) requires socket mode 0600 at startup. The [client](../pkg/transport/uds/client.go) checks owner, type and write permissions before connecting. ADD verifies live identity. DEL supports offline cleanup. | **P0 · Infrastructure** · Filesystem checks cannot distinguish two root processes. Verify owners, modes, parent directory and every mount. Exclude untrusted callers from the socket and runtime directories. |
| **R08 · Impersonate or observe an overlay peer** · *Neighboring VM* · An untrusted machine has access to worker VXLAN traffic through the virtual or physical network. | **Critical** · A peer may inject traffic trusted as worker traffic or read unencrypted tenant payloads. | **External** · [Receiver TC](../pkg/ebpf/bpf/node_router.c) checks ordinary inner identities and separately checks known VTEP IP and MAC for host forwarding. A shared VNI cannot authenticate or encrypt the tunnel. | **P0 · Infrastructure** · Code and [VXLAN trust limits](https://www.rfc-editor.org/rfc/rfc7348#section-7). Successful cross-worker delivery says nothing about switch isolation. Restrict UDP 4789 to authorized peers and enforce source controls outside the VMs. Require authenticated encryption across untrusted paths. |
| **R09 · Divert traffic through incorrect peer state** · *Network state writer* · A principal with access to peer metadata or forwarding state redirects a worker toward an obsolete or incorrect peer. | **High** · Requests are misrouted or lost. Exposure to an unauthorized peer also triggers R08. | **Partial** · The [routing controller](../internal/noderouting/routing.go) reconciles forwarding database entries, neighbors and routes. Separate tenant checks govern ordinary delivery. | **P1 · Infrastructure** · Membership tests checked routes and forwarding entries. Stale neighbor, ARP integrity and path MTU limits remain open. Limit Node and network writes. Verify peer removal, address changes, MTU and actual destination after migration. |
| **R10 · Alter enforcement on a compromised worker** · *Privileged agent or host owner* · A compromised NodeAgent or kernel changes local policy or misrepresents worker health. | **Critical** · Local traffic, policy and logs become untrustworthy. Authority may extend to other Nodes. | **External** · [Daemon RBAC](../config/rbac/daemon/role.yaml) restricts API verbs but includes Node patch authority. Kernel checks depend on a trusted host. There is no independent attestation of the running worker. | **P0 · Security** · The [privilege inventory](#what-protects-the-enforcement-state) establishes scope. Local logs and heartbeat success cannot rule out compromise. Fence externally, revoke affected authority, inspect cluster-wide writes and rebuild from trusted artifacts. Exclude hostile hosts from the claim. |

### Gain control-plane authority

| Attack vector and required access | Criticality and consequence | What mitigates it today | Evidence, owner and remaining action |
| --- | --- | --- | --- |
| **R01 · Use delegated host rights across tenants** · *Overprivileged user* · A tenant receives a host identity or indirect permission to run workloads as a more powerful account. | **Critical** · The user can change trusted objects or read another tenant’s credentials without traversing Pod network checks. | **External** · The [provisioning workflow](../tenant-api/README.md) returns virtual credentials. [Host RBAC](../tenant-api/tenant-api/deploy/rbac.yaml) governs who can act in enrolled Namespaces. | **P0 · Identity** · Declared roles document intended access. No live review of users, groups, impersonation or delegated service accounts was performed. Review effective rights including workload creation, exec, binding and impersonation. Remove access to foreign or unbound host Namespaces. |
| **R02 · Reuse a stolen provisioning bearer** · *Holder of the operator token* · Someone who can reach the Tenant API uses a copied operator token to request an enrolled tenant’s release and credentials. | **Critical** · A single token can expose several virtual control planes and change provisioning state. | **Partial** · [Loopback HTTPS](../tenant-api/tenant-api/main.go), [bearer authentication](../tenant-api/tenant-api/server/server.go) and [enrollment checks](../tenant-api/tenant-api/server/handlers.go) limit callers and targets. A valid bearer is shared across enrollments. | **P0 · Identity** · [Namespace tests](../tenant-api/tenant-api/k8s/namespace_test.go) cover registration. The token supplies no personal attribution or per-tenant scope. Restrict port-forward and operator hosts. Rotate the source and restart all replicas. Review issued kubeconfigs. Per-operator authorization remains a gap. |
| **R03 · Make an application impersonate the native API** · *Virtual admin* · A projected application claims the labels reserved for the vCluster control-plane Service. | **Critical** · An application can receive requests intended for the trusted virtual API or acquire a privileged network exception. | **Partial** · [Admission](../config/admission/vcluster-services.yaml) reserves native selector combinations. [Policy compilation](../internal/servicepolicy/egress.go) verifies controller lineage by UID and excludes synced workload Pods. | **P0 · Platform** · Revised L2 tested host admission of reserved labels. [Compiler tests](../internal/servicepolicy/policy_test.go) check native ownership. These cover different steps. Verify the end-to-end projection on the installed chart. Check actual syncer rights, owner UIDs and host tokens. |
| **R04 · Impersonate the admission service** · *Party with an accepted signing key and network influence* · A cluster still trusts the historically exposed webhook key and an attacker can influence the admission connection. | **Critical** · Forged admission decisions can affect workload placement or restrictions across tenants. | **Partial** · [Registration](../internal/webhook/registration.go) uses explicit CA trust and failure policy Fail. A [trust checker](webhook-credential-exposure.md#check-an-installation) identifies the known key. Fail cannot identify an impostor trusted by the configured CA. | **P0 · Security** · One lab returned CLEAR. That result says nothing about another installation or missing registrations. Check current bundles and selectors. Resolve UNKNOWN. On MATCH replace the signing authority and serving key, remove old trust and recheck admission. |
| **R14 · Claim the syncer’s host API privilege** · *Tenant workload* · A workload tries to obtain the host Kubernetes API exception assigned to a native vCluster control-plane Pod. | **Critical** · With valid host credentials the workload could act under platform authority. Connectivity alone confers no Kubernetes rights. | **Partial** · [Egress compilation](../internal/servicepolicy/egress.go) checks the native controller chain, service account and configured API endpoint. Host RBAC still controls operations. | **P0 · Platform** · D3 checked reachability. [Unit tests](../internal/servicepolicy/egress_test.go) check syncer identity. Processes sharing the native Pod also share network access. Exclude untrusted sidecars and debug sessions. Inspect actual projected tokens, host permissions and API audit identity. |

### Reach shared services or other control planes

| Attack vector and required access | Criticality and consequence | What mitigates it today | Evidence, owner and remaining action |
| --- | --- | --- | --- |
| **R30 · Contact another tenant’s virtual API** · *Tenant Pod* · Red connects to Blue’s registered virtual API Service VIP on TCP 443. | **Critical** · A foreign Pod crosses the network boundary to a control-plane endpoint. API authorization is a second decision. | **Tested** · The [Service compiler](../internal/servicepolicy/policy.go) binds the registered API to its tenant and expected native backend lineage. Ordinary grants do not extend to Red. | **P1 · Network** · D4 observed an owner connection, a foreign handshake denial and a valid virtual API operation. It did not test all API permissions. Repeat for both tenants. Check the external NodePort separately under R33 and verify virtual RBAC at the API. |
| **R34 · Use a foreign virtual resolver** · *Tenant Pod* · Red sends queries to Blue’s virtual CoreDNS Service to learn Blue’s internal names. | **High** · Red obtains private discovery information or can use a foreign recursive resolver. | **Tested** · Tenant CoreDNS uses a [tenant-owned Service grant](../internal/servicepolicy/policy.go). The foreign caller lacks the required owner identity. | **P2 · DNS** · S5–S6 paired working owner lookups with foreign TCP denial and no UDP answer. The observation was client-side. Check resolver-side logs for query receipt, isolate query records and review upstream destinations. |
| **R13 · Learn host names through shared DNS** · *Tenant with host DNS enabled* · An authorized caller asks the shared resolver about infrastructure or other tenants’ records. | **Moderate** · The caller learns host Service names or addresses. A DNS answer does not authorize delivery. | **Partial** · [Host DNS](../internal/servicepolicy/dns.go) requires explicit Namespace opt-in for registered tenants. Verified grants restrict the destination and port. They do not filter answers by tenant. | **P2 · DNS** · D2 exercised enablement and withdrawal and returned a host Service IP while enabled. Record confidentiality remains outside the grant. Keep sharing off where names are sensitive. Review forwarding, caches and logs. Escalate if records carry sensitive data. |
| **R32 · Read shared metrics from a workload** · *Tenant Pod* · A client contacts the host Metrics Server to learn resource usage outside its own virtual cluster. | **Moderate** · Infrastructure metadata or another tenant’s utilization becomes visible. | **Tested** · [Registered egress](../internal/servicepolicy/egress.go) gives ordinary Pods no general host metrics exception. The [orchestrator](../config/rbac/orchestrator/role.yaml) has a distinct host identity. | **P2 · Observability** · D3 observed denied host metrics access from an ordinary Pod with working controls. This covers one endpoint and connection path. Check dashboard and aggregated API permissions separately. Restrict readers of historical telemetry under R24. |
| **R31 · Send data to an unapproved endpoint** · *Compromised Pod* · A registered workload addresses a node endpoint, infrastructure service or arbitrary external destination. | **High** · An uncontrolled outbound connection exposes data or reaches privileged services. | **Partial** · [Host guard](../internal/servicepolicy/guard.go) checks original managed requests and [source classes](../internal/servicepolicy/egress.go). Registered workloads have no catch-all egress exception. Legacy paths differ. | **P1 · Network** · D3 covered particular platform endpoints. No comprehensive external destination, secondary network or proxy result exists. Inventory reachable routes, relays and interfaces. Obtain independent egress evidence for the actual VM topology. |

### Publish, relay or exhaust a shared service

| Attack vector and required access | Criticality and consequence | What mitigates it today | Evidence, owner and remaining action |
| --- | --- | --- | --- |
| **R15 · Publish a tenant workload outside the cluster** · *Virtual admin* · A tenant requests a NodePort, LoadBalancer or external IP on an ordinary workload Service. | **High** · A listener becomes reachable through a path outside the managed Pod boundary. | **Partial** · [Service admission](../config/admission/vcluster-services.yaml) restricts registered Namespaces to ClusterIP and ExternalName, with a specific platform API NodePort exception. External IPs are rejected. | **P1 · Platform** · Policy inspection. No full live denial matrix for all exposure types, host ports or ingress controllers exists. Verify Deny bindings and actual projected Services. Review ingress, host ports and external controllers independently. |
| **R33 · Reach a virtual API from an unauthorized network** · *External client* · A machine outside the approved management network can reach a platform NodePort on a node interface. | **High** · An unintended client can contact a management endpoint. A valid credential would increase the impact. | **External** · [Admission](../config/admission/vcluster-services.yaml) constrains API selectors and ports. kube-proxy exposes the NodePort. Infrastructure filtering, TLS and API authentication govern external users. | **P1 · Infrastructure** · D4 confirms an authorized API operation. Perimeter testing remains open. Restrict every exposed node interface and allocated port, including the optional kubelet port. Confirm authorized and denied source networks. |
| **R35 · Choose a backend without a trusted selector** · *Virtual admin* · A tenant supplies a selectorless Service and its own endpoint information to steer traffic outside normal backend selection. | **Critical** · A foreign backend receives tenant requests through a trusted VIP. | **Tested** · The ordinary [Service compiler](../internal/servicepolicy/policy.go) requires a selector, eligible endpoints and matching live Pods. Missing selectors receive no grant. | **P1 · Network** · S10 observed `missing_selector`, no grant and no delivery. The same backend worked through a selector-backed Service. Repeat after syncer changes. Preserve receiver observations. Check unauthorized host slice writes separately under R11. |
| **R25 · Use a trusted application as a relay** · *Same-tenant caller* · A workload asks an authorized proxy or application to contact a destination on its behalf. | **High** · The application exposes data or privileges unavailable to the original caller. | **External** · [Direct policy](../internal/servicepolicy/direct.go) groups workloads by tenant. It cannot authorize business requests or preserve an original caller through a relay. | **P1 · Application** · Same-tenant reachability is intentional. The network tests establish no authorization inside a tenant’s application. Authenticate callers, authorize destinations and isolate mutually distrustful workloads. Reclassify as Critical if the relay spans tenants. |
| **R23 · Exhaust policy or forwarding capacity** · *Virtual admin* · A tenant generates enough legitimate resource churn or concurrent traffic to consume shared budgets. | **High** · Other tenants lose availability or experience delayed convergence and placement. | **Partial** · [Direct identity maps](../pkg/ebpf/loader/direct_identities.go) have bounded capacity. The [watcher](../internal/servicepolicy/watcher.go) attempts withdrawal on failure. Neither reserves fair capacity. | **P1 · Reliability** · The archived scale run was finite. It did not establish safe saturation, per-tenant fairness or a recovery budget. Set and test workload and API quotas. Monitor map, IP, CPU and conntrack headroom together with owner success and withdrawal delay. |

### Compromise releases, credentials or retained data

| Attack vector and required access | Criticality and consequence | What mitigates it today | Evidence, owner and remaining action |
| --- | --- | --- | --- |
| **R21 · Replace privileged installation software** · *Publisher or release channel* · An untrusted build or altered digest file directs workers to a substituted CNI or NodeAgent image. | **Critical** · Attacker-supplied code runs with host privileges across the deployment. | **Partial** · The [installer](../hack/install/production.sh) requires pinned images. The local publisher checks repository privacy. Digest pinning preserves the selected bytes but cannot identify who approved them. | **P0 · Release** · Installer review and offline lab checks. There is no demonstrated end-to-end attestation of the build, digest handoff and running worker. Authenticate the release record independently. Separate publish and pull rights. Verify deployed image IDs, installed binary and loaded programs. |
| **R22 · Use a copied tenant kubeconfig** · *Holder of a tenant credential* · A former team member or unintended recipient uses retained virtual administrator credentials. | **High** · The holder reads one tenant’s Secrets or changes its workloads while appearing authorized. | **External** · The [Tenant API](../tenant-api/tenant-api/server/handlers.go) returns the selected virtual configuration over HTTPS. Separate tenant files reduce mistakes. The issuer controls credential lifetime. | **P1 · Identity** · D4 proves a valid configuration works. No end-to-end offboarding result establishes rejection of every old copy. Issue least-privilege identities, inventory copies and retire credentials at the issuer. Verify old access fails. Treat host credentials under R01. |
| **R24 · Read another tenant’s operational evidence** · *Support or telemetry reader* · A user with overly broad access reads shared logs, metrics, support bundles or packet captures. | **Moderate** · The reader learns tenant names, topology or access patterns. Secrets or payloads increase severity. | **External** · [Decision counters](vcluster-service-specification.md#inspect-a-decision) support attribution to policies. Log storage, access controls and retention belong to the deployment. | **P2 · Observability** · Observability captures policy attributes. No repository test establishes tenant-scoped access to an operator’s log store. Restrict exports and readers. Minimize bodies and identifiers. Escalate sensitive disclosure and revoke any exposed credentials. |
| **R20 · Read a former tenant’s retained state** · *New owner or backup reader* · A retained volume, snapshot or restored virtual control plane becomes accessible to a different owner. | **Critical** · A new principal obtains another tenant’s data, Secrets or live credentials. | **External** · The [Tenant finalizer](../internal/tenantcontroller/reconcile.go) waits for bindings and active Pods. It performs no secure erasure or backup authorization. | **P0 · Storage** · L4 concerns network teardown. [Storage checks](../tenant-api/tenant-api/k8s/vcluster_test.go) cover upgrade safety. Neither proves data separation after reuse. Verify storage ownership, reclaim policy, backups and isolated restore. Block reassignment until old credentials and copies are accounted for. |
| **R19 · Restore obsolete authorization history** · *Privileged restore operator* · A rollback or mixed release pairs obsolete Service generation records with surviving flow or network state. | **Critical** · A flow from another tenant’s previous allocation could be mistaken for a current flow. | **Partial** · [Startup](../cmd/daemon/run.go) installs a deny-only guard and [generation storage](../internal/servicepolicy/generation.go) tracks allocation history. A rollback can invalidate those assumptions. | **P0 · Reliability** · S9 covered a normal restart. L3 covered worker recovery. Neither established safety after rollback or mixed-version operation. Isolate restored systems. Verify trusted release and generation continuity against existing flows before admitting traffic. |

## Can these tenants share a cluster?

**Yes, conditionally, for the network paths defined below.** A tenant can
administer its virtual Kubernetes API and run hostile application code. It
must have no authority over the host identities, enforcement software or
network fabric that decide delivery. An operator must be able to demonstrate
that separation, including when a worker loses the host API.

| Requirement | Deployment decision |
| --- | --- |
| Two teams share workers and must be unable to send application requests to one another over managed Pod IPs or ordinary Service VIPs. | Apply the [deployment gates](#deployment-gates) and verify both directions on the actual release and topology. |
| Two applications in one tenant must be isolated from one another. | Give them different tenant identities or enforce an additional application or workload boundary. All virtual Namespaces in one tenant share the network identity. |
| Tenants require encrypted traffic, an untrusted underlay, protection against a hostile kernel or a guarantee of zero delay on revocation. | The current design alone cannot satisfy that requirement. Change the trust boundary or add and independently evaluate the required controls before admitting them. |
| Tenants require unrestricted external access, independent storage security, protection against noisy neighbors or confidentiality of shared telemetry. | These need separate designs and acceptance criteria. A successful network isolation test cannot approve them. |

Reviewers can start with the [security invariants](#security-invariants),
[decision rules](#decision-rules-and-limits) and [evidence](#traffic-coverage).
Operators can start with [who holds authority](#who-holds-authority),
[the threat register](#threat-register), [deployment gates](#deployment-gates)
and [incident response](#incident-response). Tenant administrators should read
[the tenant operating rules](#tenant-operating-rules).

### Assessment on 18 December 2026

**Deployment decision pending.** This review checked code, manifests,
the VM workflow and earlier test records. It did not observe a live
Proxmox cluster or repeat the kind experiments. The earlier tests support
the specified paths on the builds they exercised. They leave independent
receiver enforcement, behavior during some transitions and the effective
privileges in a new installation to be verified.

The local run passed 284 top-level Go tests in the root module, five
in the Tenant API module and 11 offline VM workflow tests. Five privileged
eBPF integration tests were skipped. These results establish regression
coverage for the tested code. They cannot establish which programs are
loaded on any particular worker.

## What we protect

**MisoKube automatically enforces a tenant boundary for direct Pod traffic
and selector-backed ClusterIP Services on shared workers.** Once an operator
enrolls a host Namespace and provisions a vCluster, workload owners use
ordinary Pods and Services. The NodeAgent derives the permissions as those
objects change. The boundary requires no per-tenant or per-application
`NetworkPolicy` objects.

The primary objective is to **prevent unauthorized delivery**. Suppose a
Red client knows the exact address and port of a Blue backend. Whether it
uses the Pod IP or the Service virtual IP (VIP), the Blue application must
receive none of Red's requests. A single matching request in Blue's log disproves the
claim, even if Red times out. The same rule applies in the other direction.
Revocation also protects the client from replies authorized by a retired
Service allocation. The state that makes these decisions trustworthy includes
host ownership records, Pod attachments, Service grants and the credentials
and kernel state used to maintain them.

The evaluated scope is ordinary, unfragmented unicast IPv4 TCP and UDP
between managed workloads in registered vClusters, on the same worker or
across workers, with the Service-aware programs and iptables kube-proxy.
The model also considers what a
compromised workload could send beyond that evidence. The
[traffic coverage table](#traffic-coverage) identifies the gaps.

This is a network delivery property. Workloads of the same tenant can
communicate directly, even when a Service is removed. Separate controls
govern application authorization, storage, encryption, resource fairness,
and information shared through cooperating applications or side channels.

### Assets and security objectives

| Asset | What must remain true | Consequence of loss |
| --- | --- | --- |
| Workload payloads, connections and replies | Only an authorized destination receives the payload. A retired allocation cannot authorize a tracked reply once the client worker withdraws or supersedes it. | Disclosure, requests reaching a foreign application, or an old reply accepted as current. |
| Tenant identity and placement | Operators control the binding between an organization, a Tenant name, a host Namespace and a release. Workers act on the right Pod and Node incarnations. | A principal gains the wrong network identity or a stale worker admits a workload. |
| Policy and forwarding state | API inputs, attachments, TC programs, eBPF maps, routes, nftables, conntrack and durable allocation history agree sufficiently to enforce each decision. | A wrong permit, policy outage, or inability to distinguish a replacement from its predecessor. |
| Privileged software and credentials | Only trusted builds run and only authorized principals can provision, publish, sign, restore or change enforcement. | Loss of one virtual control plane, several enrolled tenants or the host cluster. |
| Virtual control-plane state and stored data | Tenant Secrets, PVCs, snapshots, backups and deleted resources follow the owner's retention and access policy. | Disclosure after a restore or reassignment, reappearance of obsolete credentials, or permanent loss. |
| Availability and accountability | Healthy owners can reach their workloads. Operators can distinguish a policy denial from an outage and trace changes to an accountable person. | Shared failure, undetected abuse, or misleading isolation evidence. |

The first three objectives describe the network boundary. Protecting software,
credentials and operational data is necessary to rely on it. Capacity, backup,
audit and application guarantees depend on the deployment.

## Who can do what

| Actor or failure | Capabilities and consequences |
| --- | --- |
| Malicious tenant administrator | Controls its virtual API within its granted rights. Can choose names, metadata, selectors and ports, create and delete resources repeatedly, and know foreign addresses. Its requests can reach host admission through the syncer. |
| Compromised tenant Pod | Runs arbitrary code with the Pod's actual privileges and credentials, opens connections, controls payloads and timing, and may attempt source impersonation. Include raw packets wherever the runtime permits them. The tenant can control both the workload and its virtual API. |
| Failing platform component | An API partition, delayed observation, restart, stale endpoint, IP reuse or worker loss may leave honest components with different views. These failures are in scope. Loss of connectivity can be a safe outcome. |
| Outside client or neighboring VM | May reach any address exposed by the infrastructure, including node interfaces and published virtual APIs. Assume addresses and ports are known. Network filtering, endpoint authentication and authorization have distinct jobs. |
| Operator, publisher, support engineer or automation making a mistake | May select the wrong context, distribute a credential, approve the wrong artifact, restore the wrong volume, or accidentally widen access. Evaluate mistakes even when people are trusted. |
| Reader of logs, metrics, backups or CI output | May learn names, policy state, network topology or application data without ever opening a connection to another Pod. Access and retention must be tenant-scoped. |
| Compromised worker or kernel | Can alter forwarding, read local traffic or impersonate a trusted peer. Local enforcement and the trust peers place in that node are lost. Fence the worker and reassess affected tenants and credentials before readmission. |
| Compromised CNI or NodeAgent | Can change attachments or kernel enforcement. The agent also has cluster-wide Node patch permission. Treat compromise as a platform incident with possible effects beyond that worker. |
| Compromised host administrator, provisioner, host API, admission controller or syncer | Can change trusted inputs or exercise host privileges within its authority. Suspend the claim for affected boundaries, contain the component and re-establish ownership and policy from trusted state. |

Treat a tenant administrator and all its Pods as one adversary. They can
coordinate changes and requests, maintain long-lived sessions and observe
success, failure and timing. Multiple hostile tenants can cooperate against
a third. The claim still concerns delivery to that third tenant. It does
not prevent two willing parties exchanging information through another
system. A tenant can also withhold or falsify application logs it controls.
Use operator-controlled receivers for acceptance tests.

A process crash leaves a trusted system with stale or missing state. A
compromised process can deliberately issue false state. The first is a
recovery case. The second requires containment and re-establishing trust.
Treat compromise of the builder, hypervisor, VM management account, host
control plane, CA or storage administrator according to the systems and
credentials it can control. Do not assume the impact stops at one Pod.

## Where trust changes

### Provisioning and management

```mermaid
flowchart TD
    P["Publisher and build system"] -->|Image digests| R["Registry and release file"]
    R -->|Approved release| O["Platform operator"]
    O -->|Host credentials and enrollment| H["Host API and admission"]
    O -->|TLS and operator token| A["Tenant API"]
    A -->|Tenant and Helm release| H
    H -->|Native control plane| V["vCluster API and syncer"]
    V -->|Projected resources| H
    V -->|Private kubeconfig via provisioner| O
    O -->|One virtual credential| U["Tenant administrator"]
    U -->|Authenticated HTTPS NodePort| V
    V -->|Datastore| D["PVC and backups"]
    H -->|Events and object reads| W["Orchestrator and NodeAgents"]
    W -->|Decisions and counters| E["Operator evidence"]
    classDef tenant fill:#fff1cf,stroke:#9b6200,color:#392800
    class U tenant
```

Three APIs have different callers and authority. The **host API** owns the
physical cluster. The **Tenant API** is MisoKube's privileged provisioning
service. The **virtual API** belongs to a vCluster and accepts tenant
operations. The syncer projects enabled objects from the virtual API into
its host Namespace. A virtual write is untrusted input even when a trusted
service account submits the corresponding host write.

The [Tenant API](../tenant-api/README.md) listens on loopback by default
and uses HTTPS. Operators normally reach it through an authorized local
port-forward. [`GET /health`](../tenant-api/tenant-api/server/server.go)
reports process health without bearer authentication. [`POST /tenant`](../tenant-api/tenant-api/server/handlers.go)
requires the shared operator token. It can change worker count, install
or upgrade a release and return its virtual kubeconfig. The Namespace
must already be enrolled. The per-name in-process lock prevents concurrent
provisioning in that process. It supplies neither user identity nor a
transaction covering Kubernetes, Helm and credential delivery.

### Workload delivery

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

### Worked example across two workers

Blue has a client on worker A and a backend on worker B. Red has a
client on A and knows both Blue addresses. The teams use identical
virtual Namespace and Service names.

1. **Blue uses its Service.** A checks Blue's attachment. After translation
   A verifies Blue's grant and the actual backend tuple. B sees the inner
   addresses and checks its own identities. The returning packet must
   satisfy the marked flow and current grant at A.
2. **Red tries both addresses.** A must deny the direct Pod pair and
   reject the foreign VIP request. Blue still needs to reach the same
   receiver. Absence of Red's requests there establishes a different
   fact from whether B independently rejected a packet.
3. **Blue replaces the backend.** A new UID can eventually reuse the
   old address. Before A observes the change, B can check tenant
   membership without knowing the UID A intended. Delivery to a different
   Blue incarnation would matter to Service freshness. Delivery to Red
   would violate tenant isolation. Record these outcomes separately.
4. **A catches up.** Once A installs the replacement generation, replies
   carrying the previous generation must fail. New Blue requests should
   succeed. If A loses API access, record the withdrawal and expiry times
   before concluding whether an old authorization survived its deadline.

### Who holds authority

| Principal or boundary | Authority that needs protection | What an operator should verify |
| --- | --- | --- |
| Release publisher and cluster installer | The publisher chooses image contents. The installer selects digests, manifests, CAs and the target host. The CNI init container writes host files. | Separate publisher and pull credentials. Authenticate the digest file and installation code independently. Check actual container image IDs on every worker. |
| Host administrator, API, scheduler and controllers | Control Namespace bindings, Tenant objects, Pod placement, controller ownership, EndpointSlices, Service allocation, admission and credentials. | Limit direct API writes, impersonation, binding and subresource permissions. Verify audit coverage for policy changes. |
| [Tenant API account](../tenant-api/tenant-api/deploy/rbac.yaml) | Can read Namespaces and get, create and update Tenants across the host. Enrollment grants broad rights in each enrolled Namespace, including Secrets, releases, workloads, exec, PVCs, EndpointSlices and RBAC objects. | Inventory every provisioner RoleBinding. A stolen service account may act beyond the HTTP interface. A stolen HTTP bearer can invoke the provisioning operations it exposes. |
| Virtual administrator and syncer | The tenant controls virtual objects within its RBAC. The native syncer has a host identity and a specific host API path. Its actual Role depends on chart and sync settings. | Inspect the live Role, RoleBinding, projected credentials, enabled resources and host-side projections. Keep host tokens, managed Secrets and native control-plane ownership outside tenant control. |
| [Orchestrator and webhook](../config/rbac/orchestrator/role.yaml) | Can patch Nodes and Tenants, update Tenant status, read node metrics and create or update mutating webhook configurations. These cluster permissions have wider scope than one tenant. | Protect the service account, TLS keys and registration authority. Check the actual webhook target, selectors, fail policy and CA against the expected configuration. |
| [NodeAgent](../config/rbac/daemon/role.yaml), kubelet, runtime and CNI | Local host privilege controls every attached workload. The agent observes cluster objects, patches Nodes and writes platform Leases. | Check host access, mounting and ownership, effective RBAC and kernel program identity. A worker compromise can have consequences outside its local Pods. |
| Host network, hypervisor and storage operators | Control the virtual switches, underlay, VM images, snapshots, disks, backups and off-host access to node interfaces. | Establish anti-spoofing and firewall policy outside worker control. Protect backup readers and restore destinations to the same standard as the running tenant. |
| Tenant user, application and observer | A virtual kubeconfig and the service accounts in that virtual cluster determine API rights. Network membership alone permits direct access to other workloads of that tenant. | Delegate the minimum virtual rights. Log readers, CI and monitoring identities must have separate access decisions. |

This table describes the [declared bindings](../config/cluster/local_daemon.yaml).
Additional grants, admission exemptions and chart settings change the effective
authority. Include indirect access through creating a Pod, using an existing
service account, reading logs or connecting to a running container.
[Kubernetes workload creation and privilege](https://kubernetes.io/docs/concepts/security/rbac-good-practices/#workload-creation)

### Conditions for applying the claim

| What the operator must establish | What to verify |
| --- | --- |
| Host authority stays with the platform | Tenants receive only their virtual kubeconfig. Keep the HTTPS Tenant API provisioning token and host credentials with operators. Check effective host RBAC, including impersonation, workload creation, EndpointSlices, Node metadata and admission configuration. The provisioner can manage sensitive objects inside enrolled Namespaces. |
| Registration and workload restrictions are enforced | Use a dedicated host Namespace per vCluster. Verify the Namespace, Service, native API Pod and worker eligibility policies, their Deny bindings, the Pod CREATE and UPDATE webhook, its CA and effective host Pod Security Admission. Check exemptions for the syncer and target Namespace. Review existing Pods and tolerations before enrollment. |
| Workers retain exclusive control of enforcement | Use the MisoKube CNI and Service-aware traffic control (TC) programs on every participating Linux worker, with iptables kube-proxy. Keep host networking, host mounts, BPF administration, the CNI socket and host network administration outside tenant control. Verify no competing rules overwrite reserved marks or detach hooks. |
| Underlay and platform ingress are restricted | Allow VXLAN only between participating workers with source anti-spoofing enforced by infrastructure. Limit virtual API NodePorts to authorized client networks and enforce API authentication. Fence lost workers before deleting their Node records or reusing addresses. |

[Tenant resolution](../pkg/tenantmeta/metadata.go) requires the host Namespace
labels `misokube.com/managed: "true"` and `misokube.com/tenant: NAME` for tenant
workloads. A Pod carrying `misokube.com/tenant` or `misokube.io/tenant` as a
label or annotation is rejected. Confirm that the syncer can project workloads
only into its authorized host scope.

| Deployment path | Identity and consequences |
| --- | --- |
| Registered vCluster | A valid, non-default Namespace binding and matching release registration select the tenant. Ordinary workload egress outside approved paths is denied on the managed path. Host DNS is opt-in. This is the target profile. |
| Bound host Namespace without vCluster registration | The binding still determines ownership. The [legacy egress](../internal/servicepolicy/egress.go) and [host DNS](../internal/servicepolicy/dns.go) rules differ. A host-native test cannot establish virtual API or syncer isolation. |
| Unenrolled application Namespace | Pod admission and CNI ADD reject the missing binding. [Migrate existing workloads](production-install.md#enroll-and-migrate-tenant-namespaces) before upgrading. |
| Infrastructure Namespace | Only `default`, `kube-system`, `kube-public`, `kube-node-lease` and `misokube-system` receive the default identity. Keep these Namespaces under platform control. |
| Host process, `hostNetwork` Pod, unmanaged or secondary interface | A packet may never traverse the managed Pod hooks. Treat this as a separate path. Prohibit tenant access or document and validate independent isolation. |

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

### Decision rules and limits

These are **necessary conditions for permission** on the supported paths.
They describe the intended behavior of the deployed checks. They do not
constitute a formal proof or promise that an allowed request succeeds.

Let `owner(W, p, t)` denote the tenant identity of Pod `p` accepted by
worker `W` when it checks a packet at time `t`. Missing, ambiguous and
expired identities cannot authorize an ordinary pair. The platform assigns
the owner from the binding. A packet carries no trusted tenant string.
Two workers can observe different revisions at different times.

| Decision | Necessary conditions |
| --- | --- |
| Direct request from client C to backend B | The sender binds the source IP to C's ingress veth and requires `owner(W,C,t) = owner(W,B,t)` with both identities live. For remote delivery to a known local B, the receiver also requires the expected remote and local roles and matching live tenants. The forwarding path must target the authorized interface. |
| Ordinary Service request to VIP V, translated to B | At the client worker, a verified local source and current grant bind C's tenant to the owner of the Service and B. The original VIP, transport and port and the selected backend IP and port must match. The flow must carry or acquire the current generation. Local backend delivery checks the veth. Remote delivery also requires the receiving worker's ordinary identity checks. |
| Marked Service reply to C | At the client worker, the original client remains authorized, the tuple is still granted, the stored generation matches and the route reaches C's expected veth. A local backend has an additional interface check. An established connection alone is insufficient. |
| Explicit platform exception | Identify its source class, exact target and approving authority. Apply the specific rule below. Never infer general cross-tenant permission from a successful platform request. |

**Why this excludes a foreign workload under the assumptions.** For a
direct request with correct, stable and distinct host bindings, the required
tenant equality is false. For an ordinary Service the foreign client cannot
belong to the same grant as the Service and its verified backend. A misleading
virtual label cannot change either comparison. For a held reply with a
retired generation, equality with the new generation is false. This reasoning
depends on the request actually traversing the checks and the identities
remaining valid. It cannot authenticate a malicious peer or establish what
happened during an unobserved transition.

**Interpret a denial precisely.** Knowledge of another tenant's IP, a DNS
answer and a completed authorization check at one hook are different from
application delivery. A TCP handshake completing against an unauthorized
target already fails the connection-denial test. A unique request at a
foreign receiver fails delivery isolation even if the return packet drops.
Revoking a VIP leaves same-tenant direct access possible. A fresh request
to a replacement allocation differs from a delayed reply on an old flow.

### How the checks compose

1. **Establish authority (I1).** A vCluster's `misokube.com/vcluster`
   annotation must match the host Namespace's tenant label. Admission
   freezes the tenant binding and prevents adding, changing or removing
   the registration. A caller authorized to create Tenants and update the
   Namespace may add a missing managed label during migration. The Pod
   webhook checks tenant identity on CREATE and UPDATE. CNI ADD
   checks the Pod UID, binding and worker assignment, and the policy
   compiler independently resolves ownership. At startup and during
   policy refresh, the NodeAgent checks surviving allocations by Pod UID
   and revokes invalid attachments.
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
   for that taint at creation and update, including wildcards. For scheduled
   Pod updates the webhook verifies the Node's tenant membership and the
   Tenant's assigned workers. ADD checks
   live host objects and an independent 30-second local deadline. A fence
   during ADD invalidates that attempt even if recovery finishes before the
   last check. The agent attempts local rollback. DEL works without the API.
   [Worker eligibility and attachment](vcluster-service-specification.md#worker-eligibility-and-attachment) ·
   [Lease identity](../internal/policyhealth/lease.go) ·
   [Leader](../internal/tenantcontroller/policy_health.go)

### From a host object to a packet decision

A **Tenant** is a host custom resource. A **grant** is derived policy in
the NodeAgent and the worker's rules. Tenants cannot submit grants as
Kubernetes objects. For an ordinary Service the compiler checks the host
Namespace, unique VIP, Service UID, selector and controller-owned
EndpointSlices. Ready endpoints must agree with the live Pod name, UID,
address, protocol and ports. An inconsistent slice can withdraw the
entire grant. When the allocator exposes IPAddress objects, their UID and
parent reference also matter. The legacy allocator lacks this extra UID.
[Endpoint eligibility](vcluster-service-specification.md#service-endpoint-identity) ·
[Allocation identity](../internal/servicepolicy/allocations.go)

A VIP is usually absent from the Pod map. After checking the source, TC
can pass an unknown destination to Linux so kube-proxy can perform
destination NAT. This handoff is an intermediate decision. The
[IPv4 guard](../internal/servicepolicy/guard.go) runs at priority `-90`
in prerouting and forwarding. For managed original requests it checks
translation against grants, rejects unapproved translations and unknown
or ungranted VIPs, and restricts remaining egress by source class.
For direct TCP and UDP, TC marks an authorized pair and Linux checks
the forwarding interface. A missing guard, mismatched interface group
or different translation order invalidates this reasoning.

### Platform paths and exceptions

| Source and destination | Decision and boundary |
| --- | --- |
| Tenant Pod to its own virtual DNS and API | Ordinary tenant DNS uses the tenant's CoreDNS Service. The registered API VIP on TCP 443 requires the expected native backend lineage. Direct Pod reachability within a tenant is a separate path. Authenticate and authorize API users regardless of the address they use. |
| Registered tenant to host DNS | Default deny. The host operator can set `misokube.com/allow-host-dns=true` on that host Namespace. The [DNS compiler](../internal/servicepolicy/dns.go) limits access to the verified host DNS Service on port 53 over UDP and TCP. It separately authorizes verified host CoreDNS Pods to reach the host API. Opt-in changes the exposure of host names and query logs. |
| Native vCluster syncer to host API | A verified native Pod and matching controller endpoint configuration allow the configured host API over TCP 6443. The grant is scoped to the Pod network identity. All processes sharing that Pod network namespace share its network reachability. Host credentials and RBAC still govern what it can do. |
| Outside client to virtual API | The operator controls reachability to all allocated chart NodePorts. [Service admission](../config/admission/vcluster-services.yaml) restricts the registered selector, privileged caller and chart ports, including the optional kubelet port. A narrow syncer update can record the Service CIDR. The external request follows host kube-proxy. Enforce the firewall, TLS and authentication independently. |
| Workload to node IP, host metrics or arbitrary upstream | The [registered egress policy](../internal/servicepolicy/egress.go) gives ordinary tenant workloads no general exception on the managed path. A name from an ExternalName Service confers no network permission. Assess paths through shared applications, proxies and external ingress independently. |
| Host-originated or trusted host-forwarded traffic | Host processes, administrative exec, port-forward, node probes and traffic from host network namespaces have platform authority. The receiver has a separate trusted VTEP IP and MAC check for host-forwarded traffic. A tenant must have no direct or delegated access to these authorities. |

**What crosses VXLAN.** A single VNI identifies the overlay, shared by
tenants. The sender checks its local attachment. For a remote Service it
also checks the pre- and post-translation tuples. The tunnel carries the
inner addresses after translation. The receiver reconstructs ordinary Pod
ownership from **its own** endpoint and lease maps. It cannot reconstruct
the original VIP, Service generation or remote Pod UID from that frame.
For host DNS the sender enforces the VIP and backend. The receiving
program checks a remote source and a local default-tenant DNS backend
on the DNS port. It cannot verify the original Namespace opt-in from
the packet. A returning DNS response needs the marked client connection.
A peer IP and MAC check
on one path cannot prove the identity of every outer sender. Restrict
encapsulation upstream of the host and verify source address enforcement
on the VM switch or physical fabric.
[RFC 7348, security considerations](https://www.rfc-editor.org/rfc/rfc7348#section-7) ·
[Receiving program](../pkg/ebpf/bpf/node_router.c) ·
[Peer state](../pkg/ebpf/loader/peer_vteps.go)

The VXLAN forwarding database (FDB), neighbor entries and routes are
shared forwarding state. They locate a peer. They do not assign tenant
membership or encrypt traffic. A stale mapping can misroute traffic or
break connectivity. Verify peer cleanup, source validation and the
receiver's independent decision separately. The default MTU of 1,450
bytes must fit the effective underlay including encapsulation. A successful
small request establishes little about larger frames, offloads or fragments.

The NodeAgent audits the kernel peer identity map on routing events and
on a two-second timer. Local attachment checks require a successful audit
less than six seconds old. A change confined to the peer map can therefore
affect traffic before detection. The freshness gate controls admission and
policy publication. It cannot revoke packets already in flight or make a
compromised worker trustworthy. See [routing verification](performance.md)
for the fields checked, repair ordering and limits of this evidence.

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

### Authorization clocks and failure order

| Signal | Starting event and behavior | Interpretation |
| --- | --- | --- |
| Refresh | Events are batched on a 2 s tick. The idle target is about 10 s between successful refresh and the next attempt. The read context has a 5 s timeout. | These are scheduling and timeout parameters. Independent lists can describe different instants. A timeout does not guarantee every kernel operation has stopped. |
| Worker scheduling | The writer dates its 30 s Lease from the beginning of the read. The leader checks Node UID, owner, holder, duration and age. It rejects renewals more than 2 s in the future. | A 2 s reconciliation period is nominal. A failed Lease list makes the leader treat participating workers as stale if Node updates can still be written. Losing the leader can delay the taint. |
| Local attachment | A 30 s window uses worker boot time. ADD checks the same nonzero epoch before and after the authoritative reads and after network setup. | Loss of continuity invalidates an in-progress ADD even after recovery. Failed rollback needs investigation. The check is local to the agent serving that CNI request. |
| Packet authorization | Direct identities use 45 s from the start of the read. The nftables source lease uses 45 s from installation or renewal. | After refresh stops, each mechanism expires on its own clock. A later heartbeat failure can follow a partial kernel publication. Measure the actual withdrawal or expiry at the deciding hook. |
| Address retirement | At least 52 s after a fresh observation that the old Pod UID is gone or terminating. Retirement restarts on agent restart. | This reduces reuse during a stale authorization window. It does not bound the lifetime of every packet already in transit or make a lost node safe to reuse. |

An unsuccessful authoritative read cannot renew the permission derived
from that read. A **later** failure in the publication sequence is different.
The watcher can have updated one subsystem before another fails. It closes
the attachment gate and attempts to withdraw all three policies. A process
that never gets to run cleanup relies on the applicable kernel deadlines.
The static route, peer, endpoint and DNS membership maps have no equivalent
universal 45 s deletion guarantee. A clean restart, a suspended VM and a
rollback of a VM snapshot deserve distinct recovery tests.
[Snapshot reader](../internal/servicepolicy/snapshot.go) ·
[Publication order](../internal/servicepolicy/watcher.go) ·
[Lease age](../internal/policyhealth/lease.go) ·
[IPAM](../internal/nodeipam/manager.go)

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

### Protecting a worker in use

The [CNI binary](../cmd/cni/main.go) delegates requests to the NodeAgent
over `/var/run/misokube/misokube.sock`. The [listener](../pkg/transport/uds/server.go)
requires mode `0600` for the socket and requests `0700` for newly created
directories. The listener preserves regular files, symlinks and active
sockets. It replaces a stale socket only after a refused connection.
The [client](../pkg/transport/uds/client.go) checks the socket and its
immediate parent before dialing. Both must belong to the calling UID
(root on the worker) and deny group and world writes. Protect ancestor
directories and all mount paths too. A filesystem check cannot authenticate
a specific process running as root. [Permission tests](../pkg/transport/uds/permissions_test.go)

The [daemon startup path](../cmd/daemon/run.go) opens durable state, installs
a deny-only Service guard and restores local owners. The socket accepts DEL
while the first policy publication is pending. ADD and STATUS require a
verified tunnel, a converged endpoint map and fresh policy. A change to
either routing or endpoint readiness invalidates the previous attachment
interval. The worker must publish again before allowing ADD.

Protect `/var/lib/cni/tenantcni/ipam` across restarts. It holds
allocation state, including Service generation records. Do not discard it to
resolve a generation error while old conntrack state may still be active.
Reserve packet-mark bits 28 and 29 and conntrack-mark bits 16–30. The
receiving worker sets bit 28 on the authorized VXLAN path into Linux.
An nftables prerouting rule checks and clears it before conntrack, so
removing the ingress filter alone cannot authorize an unmarked packet.
This assumes a trusted worker, intact guard rules and exclusive mark use.
Check for interactions with host firewalls, other network
software and restored state.
[Generation records](../internal/servicepolicy/generation.go) ·
[Mark ownership](../internal/servicepolicy/guard.go)

Use the platform's access controls to restrict host exec, debug containers,
runtime sockets, writable host volumes, privileged DaemonSets and access to
the BPF filesystem. Inventory the actual programs on the Pod and tunnel
interfaces, the expected map references and the nftables table. A healthy
process, a pinned file or a heartbeat alone cannot attest to the integrity
of a node. Use evidence from outside the worker if its integrity is in doubt.

## Deployment gates

These checks apply before admitting mutually distrustful tenants, after
a material change and after recovery. They combine platform obligations
with MisoKube's own behavior. Passing the installer or running the demo
does not complete this review. Use isolated test tenants first.

| Gate and related threats | Evidence the responsible operator must obtain | If absent or inconsistent |
| --- | --- | --- |
| G1 · Release and target · R19, R21–R22 | Independently confirm the host API, cluster identifier, installer revision, chart, build provenance and resolved image IDs. Match every participating node to the approved release, including the CNI binary and loaded BPF programs. | Stop the rollout. Quarantine any untrusted privileged build and investigate its access. |
| G2 · Host authority · R01–R06, R11, R14–R15 | Inventory effective rights for tenant users, syncers, service accounts and support staff. Compare policies, bindings, webhook trust and exemptions to the reviewed configuration. Verify allowed and rejected admissions through the actual projection path. | Withhold tenant access. Investigate existing objects created while controls were missing. |
| G3 · Worker integrity · R06–R10, R17–R19, R29 | Confirm primary CNI, Pod and VXLAN TC hooks, kernel support, iptables kube-proxy, nftables guard, mark ownership, persistent state and protected sockets. Match Pod and Node UIDs, current Leases and readiness. Verify uniqueness of VM identities, routes and CIDRs. | Exclude affected machines. Fence any lost or untrusted worker externally before address or identity reuse. |
| G4 · Perimeter and exceptions · R08–R09, R13–R15, R25, R31–R34 | Record actual switch and firewall enforcement, authorized VXLAN peers, ingress sources, MTU, virtual API ports, DNS opt-ins, upstreams and other listeners. Account for secondary interfaces, tunnels, proxies and management paths. | Close or independently isolate unreviewed paths. A reachable untrusted overlay invalidates the worker trust assumption. |
| G5 · Tenant and credentials · R01–R05, R14, R20, R22, R25 | Map an accountable owner to the Tenant, host Namespace UID, release, storage, authorized workers, virtual API and credential issuer. Verify tenant users can operate only their intended virtual scope. Demonstrate revocation. | Pause handoff. Reissue misdirected credentials and check earlier actions and copies. |
| G6 · Data lifecycle · R19–R20, R24 | Identify volume and snapshot owners, retention, authorized readers, encryption, backup scope and restore approvals. Rehearse restore and removal in isolation, including old credential rejection. | Keep retained data and names unavailable to new owners. Require a separate storage decision. |
| G7 · Packet evidence · R07, R09, R11–R18, R26–R28, R30–R32, R34–R35 | Record actual delivery and denials for both transports, directions, placements, Pod and Service destinations, platform paths, established sessions, withdrawal and recovery. Confirm controls and observation coverage. | Fail on an unauthorized delivery. Mark missing observations inconclusive and withhold the corresponding claim. |
| G8 · Operational readiness · R10, R16–R24 | Verify time synchronization, audit retention, capacity limits, overload behavior, monitoring, recovery authority and an external means to isolate a worker. Rehearse the incident plan. | Limit the deployment to the demonstrated envelope or defer admission. |

Record **pass**, **fail**, **unknown** or **out of deployment** for each
applicable check. The last status needs evidence that the path is absent
or independently blocked. An unknown critical prerequisite blocks approval.
A control outside MisoKube needs an owner and evidence just as an in-process
check does. Record the scope and expiry of accepted residual risks. A risk
acceptance cannot turn a failed test into a passed one.

### Operator checks on the host

Use a trusted host kubeconfig and explicitly set `HOST` to the intended context.
The following read-only inventory shows part of G2 and G3. Compare the
`kube-system` Namespace UID against a previously trusted record. It is
a useful cluster marker, but a snapshot can reproduce it.

```bash
(
set -eu
kubectl --context "${HOST:?set the host context}" get namespace kube-system \
  -o 'custom-columns=CLUSTER-MARKER:.metadata.uid'
kubectl --context "$HOST" get validatingadmissionpolicybindings \
  -o 'custom-columns=NAME:.metadata.name,POLICY:.spec.policyName,ACTIONS:.spec.validationActions'
kubectl --context "$HOST" get mutatingwebhookconfiguration misokube-pod-admission \
  -o 'custom-columns=HOOKS:.webhooks[*].name,FAILURE:.webhooks[*].failurePolicy,OPERATIONS:.webhooks[*].rules[*].operations'
kubectl --context "$HOST" get nodes \
  -o 'custom-columns=NODE:.metadata.name,UID:.metadata.uid,TAINTS:.spec.taints'
kubectl --context "$HOST" -n misokube-system get leases -l misokube.com/policy-heartbeat=true \
  -o 'custom-columns=NODE:.metadata.ownerReferences[0].name,UID:.spec.holderIdentity,RENEW:.spec.renewTime'
)
```

Expect Deny bindings for `misokube-vcluster-namespace`,
`misokube-vcluster-services`, `misokube-vcluster-api-pods`,
`misokube-platform-workloads` and
`misokube-worker-eligibility`. Expect one `pods.misokube.com` webhook in
`misokube-pod-admission`, with failure policy `Fail` for Pod CREATE and
UPDATE. Check that no object or Namespace selector limits its coverage.
In `misokube-system` compare the sole recovery condition against the
[registered expression](../internal/webhook/registration.go). The exception
depends on the trusted controller username, owner reference and Pod spec.
The [platform policy](../config/admission/platform.yaml) reserves workload
writes and forbids tenant identity on these Pods. Restrict impersonation,
controller credentials, Secret access, exec, deletion and admission policy
administration through RBAC. A disruption budget only limits evictions.
Verify the Service target and CA against the expected configuration.
An old webhook CA private key is recoverable from branch history. Treat
that key as public. Run the [webhook trust check](webhook-credential-exposure.md#check-an-installation).
A `MATCH` requires replacement. Resolve `UNKNOWN` before relying on
that trust. `CLEAR` only addresses the known exposed key in the supplied
bundles. Compare each participating worker with its
[policy readiness and heartbeat](production-install.md#inspect-worker-policy-readiness).
Diagnose a missing Lease or mismatched UID even if Kubernetes reports Ready.

### Existing VM lab and private Docker Hub

The [VM workflow](../hack/proxmox/README.md) targets an existing Kubernetes
lab. The following observations cover `hack/install/dockerhub.py` and
`hack/proxmox/lab.py` added after the baseline commit. Verify the exact
files delivered to the operator.

- **Public distribution.** The project owner controls the official release channel. The [release workflow](../.github/workflows/release-rehearsal.yml) isolates the registry credential from the kind test job. Operators [verify the source revision, chart and four digests](production-install.md#install-a-published-build). A compromised publisher can still supply matching malicious images and checksums. The R21 provenance requirement remains open. Use `--public` to omit the lab pull credential.
- **Private lab images.** The lab script checks that the operator's Docker Hub repository is private. Transfer the four image digests in `images.json` through an authenticated channel. Use a separate read-only pull identity. A successful pull establishes access without proving the absence of write rights. Protect the `misokube-dockerhub` Secret in `misokube-system`. Include vCluster, DNS, storage, metrics and probe images in the review. [Docker token permissions](https://docs.docker.com/security/access-tokens/personal-access-tokens/)
- **Protect the operator machine.** The lab stores a CA key, two serving key pairs and the provisioning token under `~/.kube/misokube/.lab-<kube-system-uid>/tls/`. The lab CA lasts 365 days and serving certificates 90 days. Inventory expiry and owners before handoff. Loss of that CA can affect both services. Keep the directory out of version control, archives sent to tenants, screen shares and routine support logs.
- **Limit credential access.** Restrict Secret reads and the ability to launch Pods that can mount those Secrets. Require encryption at rest for sensitive API data and backups, and verify who controls its keys. Protect local files and CI outputs independently. [Kubernetes Secret handling](https://kubernetes.io/docs/concepts/security/secrets-good-practices/)
- **Account for lab exceptions.** The optional `--insecure-kubelet-tls` flag weakens server verification for a newly installed Metrics Server. Record it as a lab exception and restore verified trust before relying on that path. The demo's `--cleanup` option removes demo Service Namespaces. The vClusters, platform, operator credentials and retained data need separate lifecycle decisions.

### Tenant operating rules

1. **Receive access.** Verify the virtual API address, CA and intended organization with the operator. Use only a trusted kubeconfig. A kubeconfig can invoke a local credential program. Protect the initial virtual administrator credential and delegate smaller roles to people and workloads. [Kubeconfig trust](https://kubernetes.io/docs/concepts/configuration/organize-cluster-access-kubeconfig/)
2. **Deploy.** Use the virtual API for Pods and selector-backed ClusterIP Services. In the VM workflow select `--tenant NAME` or a trusted tenant `--kubeconfig FILE` and its intended context. A [Tenant manifest](../hack/e2e/fixtures/tenant-a.yaml) describes host assignment. It cannot authenticate a client. Never use the host administrator's kubeconfig to create a tenant application.
3. **Protect the application.** Assume every workload in the same tenant can attempt direct connections. Require application authentication, authorization and encryption where needed. Keep mutually distrustful applications in different tenants. Review DNS, redirects, callback destinations and any service that can forward a request on a caller's behalf.
4. **Report and retire.** Report an unexpected response, foreign payload or exposed credential with UTC time, tenant, workload identifiers and a non-sensitive correlation ID. Stop using exposed credentials and ask the issuer to invalidate them. Deleting a Service or local file leaves other paths and credential copies to address.

### Changes, offboarding and restore

- **Join, migrate or upgrade.** Verify the release and the new worker's fabric policy before admitting tenants. Confirm fresh identity, loaded policy, current peer state and both local and remote controls. Drain and fence departing workers as appropriate. Rehearse [upgrade and recovery](production-install.md#upgrade-and-recover) with existing connections. Preserve allocation history across restarts.
- **End a tenancy.** Freeze provisioning and external access, disable the old principals at their issuers and plan data retention with the owner. Stop and drain workloads while CNI DEL is available. Verify withdrawal at affected workers and check remaining connections. Inventory Secrets, bindings, release resources, PVCs and backups before removing the bound Namespace. Follow the [platform removal sequence](production-install.md#uninstall) for a full uninstall.
- **Check the finalizer.** The [Tenant controller](../internal/tenantcontroller/reconcile.go) waits for bound Namespaces and active tenant Pods, reconciles worker membership and releases the finalizer. Investigate blockers. Forcing finalizer removal forfeits those checks. Its completion cannot attest to packet expiry, credential invalidation or data erasure.
- **Restore deliberately.** Test recovery on an isolated network with a single authoritative instance. Reconcile ownership, UIDs, credentials, generations and routes against trusted state before reopening access. Verify old clients are denied. Check the actual PV reclaim policy and account separately for workload volumes, backups, snapshots and VM clones. [Persistent volume reclamation](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#reclaiming)

## Incident response

**Suspend the affected claim immediately** on a foreign payload, an
unauthorized connection, an invalid identity receiving a grant, a missing
mandatory hook or loss of trust in a privileged component. Record the first
and last known good observations, affected tenants, nodes and credentials.
If the affected set is unclear, treat the shared cluster as in scope.
Contain active exposure first. Preserve evidence in parallel when safe.

| Signal | Containment and investigation | Recovery condition |
| --- | --- | --- |
| Unexpected delivery or stale reply | Separate affected tenants using trusted infrastructure. Pause provisioning and changes to involved addresses. Correlate sender, intended destination, actual receiver, owner UIDs, policy generation and event times. Determine whether the path used managed interfaces or a platform exception. | Explain the decision and scope, correct the cause and replay a regression in an isolated environment. Verify both directions, valid controls and retirement behavior before readmission. |
| Lost worker, suspected kernel compromise or VM rollback | Disconnect the old instance at the hypervisor or fabric, including its overlay and management access. Cordon if the API is trusted. Preserve independent logs. Review node credentials, platform service accounts, Node patches and Lease writes across the cluster. | Establish exclusive ownership of addresses and state. Rebuild untrusted workers from verified artifacts and invalidate affected credentials. Verify peer cleanup, fresh UIDs, hook integrity and successful reconciliation before rejoining. |
| Stale heartbeat, failed refresh or capacity exhaustion | Stop new placements on affected workers. Check API reads, leader, clocks, publication, withdrawal, address pools, maps and conntrack. Track owner impact and expiry independently. Externally isolate the worker if traffic must stop now. | Current observations agree on UID, readiness and forwarding. Confirm headroom, ordinary delivery, expected denials and a successful new attachment. |
| Disclosed token, kubeconfig or private key | Restrict access to the affected endpoints. Identify the issuer, copies, sessions and downstream rights. Preserve account activity and rotate at the source. Scope a shared token to every enrollment it could reach. | Verify old access fails, legitimate access works and previously created credentials, bindings and workloads have been reviewed. Reissue only to verified owners. |
| Untrusted admission, image or restore source | Halt dependent writes or rollout. Identify when the authority was last trustworthy. Inventory all affected releases, nodes, projected objects and restored copies since that time. Keep suspect data and builds isolated. | Re-establish trust independently and revalidate existing state. Re-enabling admission alone leaves previously accepted objects in place. |

### Credential recovery by authority

- **Provisioning.** The [Tenant API process](../tenant-api/tenant-api/main.go) loads the HTTPS key pair and bearer configuration at startup. Update their sources and replace affected serving processes. Check every replica. Rotate the host service account separately if exposed. Investigate every virtual kubeconfig the compromised principal could retrieve.
- **Webhook.** For a compromised CA, replace the signing authority, serving key and affected trust bundles. Verify admission with a matching request and remove old trust. A routine leaf renewal under an unchanged CA solves a different problem. Follow the [key recovery procedure](webhook-credential-exposure.md#replace-affected-trust).
- **Virtual or host user.** Identify how the API authenticates the credential. Account for group membership, existing sessions and certificates that remain valid until expiry or a trust change. Restrict the endpoint while retiring access if individual revocation is unavailable. Verify the resulting effective permissions. [Kubernetes authentication](https://kubernetes.io/docs/reference/access-authn-authz/authentication/)
- **Registry.** Disable the affected token at the provider. Replace pull credentials where installed. If publishing was possible, trace the build and deployment history separately and re-establish approved digests from trusted inputs before rollout.

### Evidence and accountability

Correlate UTC timestamps, clock uncertainty, operator identity, both API
audit trails where available, object UIDs and versions, worker and interface,
transport, original and translated tuple, generation, and a synthetic request
identifier. Record when a change was requested, observed, installed and last
accepted. Include the control requests and all possible receivers. Preserve
a restricted, integrity-checked copy off the affected system with collection
time, collector, access history and retention deadline.

Use [decision logs and counters](vcluster-service-specification.md#inspect-a-decision)
on the deciding worker. Watch for `Service policy refresh failed`,
`worker policy withdrawn`, `worker policy readiness changed` and recovery.
Compare nftables counter deltas only within the same table handle. A full
replacement resets them. A zero count can also mean the packet never reached
that hook. Metrics Server and `GET /health` cannot establish packet delivery.

Use [Kubernetes audit policy](https://kubernetes.io/docs/tasks/debug/debug-cluster/audit/)
to minimize sensitive content, especially Secret bodies and credential
responses. Link the host syncer's action to the original virtual action
where possible. Record gaps explicitly. Keep tokens, kubeconfigs, private
keys, real payloads and unrestricted packet traces out of shared reports.
The incident owner documents exposure, notifies affected owners through
the agreed process and records the evidence and approver for reopening.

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
| Pod identity and placement (I1, I6) | Unit tests check Namespace binding, rejection of Pod identity claims, disallowed placement, `hostNetwork` and termination. Live S12 changes a **Service** label. | Live Pod metadata updates, attempted host rebinding, privilege restrictions and the resulting attachment seen by each worker. |
| Direct Pod IP and headless lookup (I2–I3) | TC and the Linux forward guard handle direct TCP/UDP. Live D1 checks both placements and D5 checks direct and translated flows together. A resolved headless backend IP takes the direct path. | Independent source validation at each hook, including abnormal source identities and a separate headless lookup case. |
| Service VIP and replies (I4–I5) | Live S1–S4, S7–S11 and L1 cover ownership, translation, endpoint withdrawal and replacement. The [archived held-reply tests](service-review-findings.md#service-vip-reuse) cover revocation under the earlier rules. S7 uses a privileged host fixture. | Recheck the [revised fixture](../hack/e2e/service-policy.py) with immutable bindings and an extra EndpointSlice to trigger grant withdrawal. Check a Pod reaching itself through its own Service (hairpin), and delivery during concurrent replacement and delayed worker updates. |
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

Run both Go modules from the repository root. The third command applies
to the local VM workflow and uses test doubles. Record skips separately,
especially the privileged kernel tests.

```bash
go test -count=1 ./...
(cd tenant-api/tenant-api && go test -count=1 ./...)
python3 -B hack/proxmox/test_lab.py
```

The [existing-cluster suite](../hack/e2e/vcluster-service.py) selects
**S1, S2, S3, S5, S6, S11, D1 and D4**. It creates temporary workloads
and checks selected tenant paths. It omits host fault injection, lifecycle
tests and capture. A successful demonstration covers those eight cases
on the tested deployment. Reserve disruptive tests for a disposable,
authorized environment with controlled data and an independent recovery path.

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

### Validation priorities

The following are outstanding evidence requirements. Each should have
a named owner, an agreed deployment profile and a result linked to its
release. Preserve both the last successful control and the first failure.

| Priority and owner | Question to resolve | Acceptance condition |
| --- | --- | --- |
| Before shared use · Platform administrators | Can virtual authority, a projected object or an admission exception change a host identity or obtain a host privilege? | Review effective rights and real host objects before and after permitted and rejected lifecycle operations. Every projected identity stays within its authorized scope. |
| Before shared use · Network operators | Do the actual source, receiver and underlay each enforce their assigned boundary? | Establish hook coverage independently, including managed source identity and remote tenant checks. Verify fabric restrictions on every peer. Record a receiver check as unobserved when the sender alone accounts for the denial. |
| Before claiming transition safety · Network maintainers | What happens during partitions, backend reuse, established sessions, a worker joining or leaving and overlapping policy changes? | Observe both workers, the last accepted packet and the first denial relative to each local publication or expiry. No foreign delivery is acceptable. No retired reply passes its deciding worker after withdrawal or generation change. |
| Before reusing identities or data · Platform and storage operators | Can a retired tenant, failed machine, restored backup or previous credential become current again? | Exercise a complete Tenant retirement, isolated restore and reassignment with recorded UID changes. Only the intended owner can authenticate or recover data. Old instances remain fenced. |
| Before making capacity or availability claims · Reliability team | How do legitimate clients fare under tenant churn, resource saturation, partial publication and rolling upgrades? | Define load, duration, capacity headroom, service objectives and withdrawal limits in advance. Measure owner success, tail latency, denial accuracy, recovery time and resource use together. |
| Before extending coverage · Network maintainers | Do hairpin, headless discovery, MTU limits, fragments, link traffic or new external paths change the boundary? | Establish an explicit rule, trusted enforcement point and actual receiver evidence for each path. Keep undemonstrated classes outside the stated claim. |

## Deployment decision record

Copy this record for each deployment or material revision. Keep operational
identifiers and detailed evidence in restricted storage. Share sanitized
references in reviews. The initial decision is **pending**.

| Field | Record for this deployment |
| --- | --- |
| Decision and accountability | Pending / approved for stated scope / blocked / suspended. Record UTC date, accountable operator, independent reviewer and next review date. |
| Scope and data | Tenant owners, permitted traffic and exceptions, data sensitivity, required confidentiality, maximum tolerated revocation delay and availability objectives. |
| Release and platform | Host marker and trusted API identity, source revision plus local changes, chart and image digests, Kubernetes, vCluster, kernel, CNI and proxy versions. |
| Topology and trust | Worker pool and identities, placement, hypervisor or switch controls, allowed peers, management endpoints, storage, issuer and backup owners. |
| Gates G1–G8 | One result, evidence reference, time and responsible person per gate. List missing or independently excluded paths explicitly. |
| Tests and exceptions | Invariants I1–I8, cases exercised, directions, actual receivers, baseline controls, event timeline, test failures and inconclusive results. |
| Residual risks R01–R35 | Record local exposure, consequence, treatment, affected scope, evidence, remaining uncertainty, owner and expiry for each applicable risk. |
| Recovery and review | External isolation authority, credential invalidation plan, last restoration test, notification contacts and conditions for reopening. |

### Operator handoff

Use one line per gate, test or residual risk. Replace bracketed fields
with short references to restricted evidence. Exclude credentials and
tenant payloads.

```text
Deployment [reference]    Release [revision and digest record]    UTC [date]
Scope [tenants, paths, topology and exceptions]
Decision [pending]    Operator [owner]    Reviewer [reviewer]    Review by [date]

Gate [G__]   Result [unknown]   Evidence [reference]   Owner [name]   UTC [time]
Test [I__ / case]   Controls [result]   Receivers [coverage]   Result [inconclusive]
Risk [R__]   Exposure [condition]   Treatment [action]   Owner [name]   Due [date]

Blockers [unverified assumptions or failures]
Recovery [fencing authority, revocation plan and restore evidence]
Reopen when [trigger or deadline]
```

Reopen the decision after a change to trust, workload privileges, projected
objects, deployment tooling, image provenance, network paths, kernel or
proxy behavior, lifecycle handling or operating scale. Reassess after an
incident or an expired exception even if the software has stayed the same.
