# MisoKube

MisoKube's primary contribution is **automated tenant-aware dataplane isolation**.
A cluster administrator enrolls a host Namespace and provisions a tenant.
From then on, the tenant deploys ordinary Kubernetes workloads and Services
through its vCluster. MisoKube derives and enforces the tenant boundary as
those resources change, without requiring per-tenant or per-application
`NetworkPolicy` objects.

The [host Namespace binding](tenant-api/README.md#host-enrollment-and-admission)
determines tenant identity. Host admission rejects Pods in unenrolled
application Namespaces and Pods that claim a tenant through labels or
annotations. Before upgrading, [review existing bindings and workload
templates](docs/production-install.md#enroll-and-migrate-tenant-namespaces).

## Architecture

```mermaid
flowchart TD
    Admin["Cluster administrator"] -->|Enroll| Binding["Host Namespace binding"]
    Admin -->|Provision| API["Tenant API and orchestrator"]
    API --> Cluster["vCluster on assigned workers"]
    Binding --> Agent["NodeAgent on each worker"]
    Cluster -->|Synced Pods and Services| Agent
    Agent -->|Policy heartbeat| Lease["Host Lease for worker eligibility"]
    CNI["Local CNI attachments"] --> Agent
    Agent --> Direct["eBPF checks Pod identity and tenant"]
    Agent -->|With kube-proxy| Guard["nftables checks Service access and replies"]
    Agent -->|Without kube-proxy| Native["TC eBPF authorizes and translates requests and replies"]
```

When a tenant adds a replica, the NodeAgent verifies the new Pod's identity
and updates the Service's authorized backends. If the tenant deletes the
Service, the agent withdraws its grant on reconciliation. All tenants on a
worker share one VXLAN tunnel endpoint. This design assumes trusted workers,
host control-plane components and an underlay restricted to authorized peers.

A worker that loses the host API rejects new network attachments when live
checks fail. On a failed policy refresh, the NodeAgent attempts to withdraw
existing permissions. A separate heartbeat lets the scheduler avoid stale
workers. Kernel deadlines limit stale access if the agent stalls. Detection
takes time and a partition can interrupt legitimate traffic.

## Security boundary

The [threat model](docs/threat-model.md) covers hostile tenant administrators
and workloads on managed, unfragmented IPv4 TCP and UDP paths. Applications
in the same tenant can reach one another directly. The boundary depends on
host authority, worker integrity and a restricted underlay. It provides
neither payload encryption nor instantaneous revocation.

The [attack register](docs/threat-model.md#threat-register) maps each
attacker's required access to the impact, mitigation, evidence and remaining
action. Start with [critical paths that need independent checks](docs/threat-model.md#which-attacks-need-work-first).
Before sharing workers, check the [deployment gates](docs/threat-model.md#deployment-gates)
and record [which paths were actually verified](docs/threat-model.md#deployment-decision-record).
The model also covers [tenant responsibilities](docs/threat-model.md#tenant-operating-rules)
and [incident response](docs/threat-model.md#incident-response).

## Validation

These results apply to the builds named below. They predate the current
Namespace enrollment rules, Pod update checks and kube-proxy-free mode.

The [two-worker host checks](docs/service-review-findings.md#host-network-checks-at-c3554aa)
at `c3554aa` exercised the worker policy changes together with the UDP
forwarding fix. The cluster passed cross-worker Pod IP, Service, DNS and
tenant admission readiness checks.

The 12 December worker-policy build based on `9c823fc` passed all 21
acceptance cases across two runs on a two-worker kind cluster with two
vClusters. The partition test caught loss of policy eligibility while
Kubernetes still reported the worker Ready.
[Worker eligibility and recovery](docs/vcluster-service-specification.md#worker-eligibility-and-attachment) ·
[Partition test evidence](docs/service-review-findings.md#worker-partition-test-on-12-december-2026)

The archived release rehearsal at `9c823fc` tested managed IPv4 Pod traffic and selector-backed
TCP and UDP ClusterIP Services across three vClusters. All 8,022 probes
matched expectations through Service changes and worker joins and removals.
[How isolation works](docs/vcluster-service-specification.md#automated-tenant-aware-dataplane-isolation) ·
[Threat model and security invariants](docs/threat-model.md) ·
[Results and scope](docs/service-review-findings.md#qualified-kind-release)

## Install and verify

This checkout includes an **experimental kube-proxy-free mode**. On a
fresh IPv4 kind cluster, set `MISOKUBE_KUBE_PROXY_MODE=none` for creation
and deployment. TC eBPF checks tenant access, selects eligible backends
and translates requests and replies using pinned flow maps. This mode
also [masquerades outbound Pod traffic](docs/ebpf-service-proxy.md#outbound-pod-masquerading)
in eBPF. Fresh native installations create no iptables or nftables rules.
See [setup, supported Services and kernel tests](docs/ebpf-service-proxy.md).
The published builds below predate this mode.

The [public Helm chart](charts/misokube/README.md#quick-start-for-the-automatic-chart)
includes four image digests. Prepare the required [site.yaml](charts/misokube/README.md#find-your-cluster-settings)
and select the host kubeconfig context. The [release rehearsal](https://github.com/jovik31/misokube/actions/runs/51124957702)
verified `0.2.0-rc.2` on kind.

MisoKube supplies the primary CNI. Start with a Linux amd64 Kubernetes
cluster prepared for IPv4 and a first CNI installation.
The published `0.2.0-rc.2` example below requires iptables kube-proxy.
New Kubernetes 1.36.4 clusters created from this checkout default to
**nftables**. Use `MISOKUBE_KUBE_PROXY_MODE=iptables make kind-cluster`
for compatibility. The current installer detects either mode and leaves
existing clusters unchanged. [Choosing a proxy mode](docs/production-install.md#kube-proxy-mode)
Provision storage and metrics for the vClusters. An existing primary CNI
requires a separate migration plan.

```bash
helm install misokube oci://registry-1.docker.io/jovik31/misokube \
  --version 0.2.0-rc.2 -n misokube-system --create-namespace -f site.yaml --wait
helm test misokube -n misokube-system --logs
```

See the [operator guide](docs/operations.md) for the compatibility matrix,
installation diagnostics, tenant provisioning, backup,
recovery and retirement. Metrics Server and storage remain host services.

If you install from a [release bundle](docs/production-install.md#install-a-published-build),
verify it before use. It pairs the Helm chart with the four
image digests from `docker.io/jovik31/misokube`. Public images can be
pulled without a Docker Hub account.

For an existing bundle, follow the [standalone guide](charts/misokube/README.md)
for that version. Existing installations with operator-managed Secrets must
retain `bootstrap: external` when upgrading to the new chart. The
[source-based workflow](docs/production-install.md#install-with-helm)
also uses that mode.

[CI](.github/workflows/ci.yml) runs on pull requests, merges through the
queue and pushes to `main`. Other branch pushes run only a credential scan.
Documentation-only PRs and pushes skip both. Run **CI** manually for a full branch check.
The separate **Release rehearsal** workflow is the only entry point for
publication. [Test selection, job dependencies and local commands](docs/production-install.md#continuous-integration).

- [Download a release and verify the images](docs/production-install.md#public-docker-hub-releases)
- [Operator installation, Helm and kind release rehearsal](docs/production-install.md)
- [Tenant API and vCluster provisioning](tenant-api/README.md)
- [Service packet paths](docs/vcluster-service-specification.md#control-plane-and-packet-path)
- [Acceptance tests](docs/vcluster-service-specification.md#acceptance-checks)
- [Packet authorization and worker routing](docs/forwarding.md)
- [Proxy modes, isolation tests and grant lookup timings](docs/nftables-kube-proxy.md)
- [Service decisions and packet counters](docs/vcluster-service-specification.md#inspect-a-decision)

NodeAgents log Service decisions and reconciliation summaries. With
kube-proxy, inspect packet and byte counters in worker-local nftables chains.
In the experimental mode, run [`/daemon --service-status`](docs/ebpf-service-proxy.md#inspect-a-node)
in a NodeAgent container to read the Service lease, packet counters, flows and
[per-tenant usage and drops](docs/ebpf-service-proxy.md#per-tenant-limits).

For installations that used an older admission webhook, check the cluster's
CA bundle for the [historical public key and recovery procedure](docs/webhook-credential-exposure.md).
