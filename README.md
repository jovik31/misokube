# MisoKube

MisoKube provides tenant network isolation on Kubernetes clusters operated by
cluster administrators. Its Tenant API provisions per-tenant vClusters on
shared workers. The CNI, NodeAgent and orchestrator use administrator-owned
host Namespace bindings to enforce tenant access to managed Pod networks and
supported Services.

## Architecture

- **Tenant API and orchestrator.** Provision a vCluster in its registered host
  Namespace and assign its tenant to eligible workers.
- **CNI and NodeAgent.** Bind Pod identities to their interfaces, configure
  networking and publish policy from current host Kubernetes state.
- **Service dataplane.** Authorize supported IPv4 TCP/UDP ClusterIP traffic
  against the original Service tuple and the backend selected by kube-proxy.
  The tenant's API and CoreDNS use scoped access grants.

The supported deployment, traffic classes and trust assumptions are described
in the [vCluster Service specification](docs/vcluster-service-specification.md).
MisoKube builds on [TenantCNI](https://github.com/jovik31/TenantCNI).

## Install and verify

- [Operator installation, Helm and kind release rehearsal](docs/production-install.md)
- [Tenant API and vCluster provisioning](tenant-api/README.md)
- [Service acceptance tests and packet paths](docs/vcluster-service-specification.md#acceptance-checks)
- [Service decisions and packet counters](docs/vcluster-service-specification.md#inspect-a-decision)

NodeAgents write Service policy decisions and reconciliation summaries to their
logs. Packet and byte counters are available in worker-local nftables chains.

For installations that used an older admission webhook, check the cluster's
CA bundle for the [historical public key and recovery procedure](docs/webhook-credential-exposure.md).
