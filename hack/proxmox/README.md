# Test MisoKube on Kubernetes VMs

Run these commands from the repository root on a Linux admin machine with
Bash, kubectl, OpenSSL and Python 3.10 or later. The same commands work on
Proxmox guests and other Linux VMs. The tests use Kubernetes APIs and need no
Proxmox credentials, Docker or SSH access to the workers.

## 1. Check the host

Start with the [installation guide](../../docs/production-install.md) for a
fresh cluster. Replace the sample paths and context below. Keep the host
admin file on the operator's machine. Run the preflight with the actual
cluster Pod CIDR before installation. Run the host test after installation.

```bash
export KUBECONFIG=/secure/host.yaml
kubectl config get-contexts
HOST=my-host
bash hack/install/preflight.sh "$HOST" 10.244.0.0/16
bash hack/proxmox/test-services.sh host "$HOST"
```

The host test assumes the production namespace `misokube-system` and two
eligible workers. It creates a temporary Tenant and host Namespace, checks
admission, placement, cross-worker HTTP and Service DNS, then cleans up.
It can run before any vCluster is provisioned.

## 2. Create a tenant Service

Use the [tenant kubeconfig returned by the Tenant API](../../tenant-api/README.md#provision-a-tenant).
Run the demo with just that file. This command leaves a new `mk-demo-*`
Namespace in the vCluster and prints the exact cleanup command. Append
`--cleanup` to remove that Namespace automatically, including after a failure.

```bash
bash hack/proxmox/create-service.sh /secure/blue.yaml
```

The [manifest](service.yaml) creates a web Deployment, a selector-backed
IPv4 ClusterIP Service and a client Pod. Expect three `PASS` lines. The client
checks the exact response `misokube-ok` through the Pod IP on TCP 8080, the
Service IP on TCP 80 and the name `web` on TCP 80. The Service is internal.
Test it from a Pod in the tenant. MisoKube derives the grant from the synced
Service and its ready endpoints.

For an **existing Deployment**, replace `my-app`, `default` and the target
port with your workload's values. The following is independent of the demo.

```bash
kubectl --kubeconfig /secure/blue.yaml -n default expose deployment my-app \
  --name=my-app-svc --type=ClusterIP --port=80 --target-port=8080
kubectl --kubeconfig /secure/blue.yaml -n default get svc my-app-svc -o wide
kubectl --kubeconfig /secure/blue.yaml -n default get endpointslices \
  -l kubernetes.io/service-name=my-app-svc -o wide
```

## 3. Test isolation

For the full VM checks, provision two **test** vClusters on the same host
with two shared, Ready workers. Supply each release name followed by its
own kubeconfig. Use the actual host context. The operator needs permission
to inspect tenant registrations, nodes, synced objects, logs and EndpointSlices
and to execute probes in the synced Pods and read nftables in NodeAgents.

```bash
bash hack/proxmox/test-services.sh all "$HOST" blue /secure/blue.yaml red /secure/red.yaml
```

Use `tenants` in place of `all` to skip the host test. The tenant checks
create temporary virtual Namespaces and request deletion when finished.
The [acceptance case descriptions](../../docs/vcluster-service-specification.md#acceptance-checks)
cover S1–S3, S5–S6, S11, D1 and D4. These check local and cross-worker
TCP/UDP, Pod IP and ClusterIP isolation in both directions, separate DNS,
same-name Services and virtual API access. Each run prints a private
directory for the report. Check `results.json` there and the exit code.
A failed setup or blocked case is a failed run. This mode excludes worker
restarts, packet capture, policy changes, API partitions and lifecycle tests.

## Find the failing layer

| First failure | What to check |
| --- | --- |
| Worker scheduling | Check both `misokube.com/vtep-ready` and `misokube.com/policy-ready`, Tenant assignments and Pod events. |
| Image pull | Allow access to the registry or set `MISOKUBE_PROBE_IMAGE` to a BusyBox 1.37 mirror and `MISOKUBE_ECHO_IMAGE` to a Python 3.12 Alpine mirror. |
| Direct Pod IP | Check the backend listener, CNI and routing. Across VMs check UDP 4789 between trusted worker addresses, VM and bridge firewall rules, forwarding and MTU. |
| ClusterIP only | Check the selector, ready EndpointSlice and port mapping on the host. Check kube-proxy iptables mode and NodeAgent Service decisions. |
| DNS only | Check the tenant CoreDNS Pods, its `kube-dns` Service and the client resolver. |
| Tenant checks | Verify the two tenant kubeconfigs are distinct, map to the supplied releases and can reach their virtual API endpoints. |

Use the [worker readiness commands](../../docs/production-install.md#inspect-worker-policy-readiness)
and [Service decision guide](../../docs/vcluster-service-specification.md#inspect-a-decision)
with the explicit host context. Keep kubeconfigs, tokens and raw reports private.
