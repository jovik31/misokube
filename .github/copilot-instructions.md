# MisoKube contributor guide

MisoKube provides tenant network isolation on administrator-operated Kubernetes
clusters. Use the [current Service specification](../docs/vcluster-service-specification.md)
for ownership, packet flow and recovery semantics.

- The orchestrator starts in [cmd/orchestrator](../cmd/orchestrator/) and
  [internal/tenantcontroller](../internal/tenantcontroller/) owns Tenant
  assignment and deletion reconciliation.
- The [NodeAgent](../cmd/daemon/) handles CNI requests and worker networking.
  [Pod attachment](../internal/podnetwork/) and [node routing](../internal/noderouting/)
  install veths and routes. The [eBPF loader](../pkg/ebpf/loader/) installs
  the Pod-veth and VXLAN TC programs.
- The [Service policy package](../internal/servicepolicy/) validates host
  identities and endpoint tuples, publishes nftables policy and tracks
  allocation generations.
- The [Tenant API](../tenant-api/) is a separate Go module under
  [tenant-api/tenant-api](../tenant-api/tenant-api/).
- The [Helm chart](../charts/misokube/) and the direct installer share the
  [production manifests](../config/) and are checked for parity in
  [CI](workflows/ci.yml).

Run `go test ./...` and `go vet ./...` from each Go module. Run
`make bpf-generate` after changing the BPF C programs. See the
[installation guide](../docs/production-install.md) for the disposable kind
release rehearsal and the [acceptance suite](../docs/vcluster-service-specification.md#acceptance-checks)
for individual traffic checks.
