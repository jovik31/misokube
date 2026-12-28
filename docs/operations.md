# Operating the automatic Helm installation

[Install MisoKube](../charts/misokube/README.md#quick-start-for-the-automatic-chart) once on the host. Keep the required `site.yaml` and the verified chart digest. The administrator supplies node metrics and a default StorageClass separately. This guide uses the automatic credentials in `misokube-system`.

## Create a tenant

Follow the [tenant provisioning guide](../tenant-api/README.md#provision-a-tenant)
to enroll a host namespace, request a vCluster and verify its kubeconfig.
Keep the host provisioning token separate from the tenant credentials.

## Diagnose an installation

Select the host explicitly. Use the same context in the remainder of this guide.

```bash
HOST=kind-misokube
hostctl() { kubectl --context "$HOST" "$@"; }
helm --kube-context "$HOST" status misokube -n misokube-system
hostctl -n misokube-system get pods -o wide
hostctl -n misokube-system get events --sort-by=.metadata.creationTimestamp
hostctl get nodes -L misokube.com/vtep-ready,misokube.com/policy-ready
hostctl top nodes
hostctl get storageclass
```

After the rollout succeeds, run the Helm test to check image identities and admission.

```bash
helm --kube-context "$HOST" test misokube -n misokube-system --logs
```

| Symptom | Inspect and correct |
| --- | --- |
| Rendering fails before a Pod appears | Check `helm show values` for the chosen version. Supply the cluster Pod range, API IPv4 and tenant-facing host in `site.yaml`. Remove conflicting aliases. |
| Setup failed | Capture `hostctl -n misokube-system logs misokube-helm-setup` before retrying. Check the API address on TCP 6443, kube-proxy mode, non-overlapping Pod and Service ranges and first-CNI status. A failed hook may leave the CRD and Namespace. Inspect retained credentials and release history before recovery. |
| Agent stuck in init | Read `hostctl -n misokube-system logs POD -c install-cni-plugin`. Check kernel BTF and existing CNI configuration on that node. Preserve the existing network until a migration is planned. |
| Worker excluded | Check taints, cordon status, tunnel reachability and [worker readiness](production-install.md#inspect-worker-policy-readiness). Never force readiness labels to bypass fencing. |
| No metrics or pending volume | Check `hostctl top nodes`, `hostctl get storageclass` and the storage provisioner's health. For a pending PVC inspect its events, scheduling and volume binding mode. |
| Provisioning interrupted or HTTP 409 | Stop retries. Compare recorded Tenant and Namespace UIDs, binding, assignment, Helm history, Pods and PVCs. Preserve any existing data. The API can withhold credentials after a concurrent change. |
| Tenant API unreachable | Check `tenantKubeconfigHost`, certificate names, routing and the allocated HTTPS NodePort from the client network. |

## Backup and recovery

Record a recovery point objective and a recovery time objective for each tenant. Inventory the host and tenant before maintenance. Store the results and backups with access restricted to the recovery operators.

```bash
TENANT=blue
NS="misokube-$TENANT"
hostctl get tenant "$TENANT" -o custom-columns=NAME:.metadata.name,UID:.metadata.uid,WORKERS:.status.assignedNodes
hostctl get namespace -l "misokube.com/tenant=$TENANT" -o custom-columns=NAME:.metadata.name,UID:.metadata.uid
hostctl -n "$NS" get statefulset,pod,service,pvc -o wide
hostctl get pv -o custom-columns=VOLUME:.metadata.name,CLAIM_NS:.spec.claimRef.namespace,CLAIM:.spec.claimRef.name,RECLAIM:.spec.persistentVolumeReclaimPolicy
helm --kube-context "$HOST" -n "$NS" history "$TENANT"
helm --kube-context "$HOST" -n misokube-system history misokube
```

### Capture a recoverable set

1. Retain the verified chart, four image pins, vCluster version, site settings, UIDs, bindings and volume identifiers together. Record an application-level marker that can be checked after restore.
2. Protect the [host control plane](https://kubernetes.io/docs/tasks/administer-cluster/configure-upgrade-etcd/) with the cluster operator's encrypted backup procedure. Include the material needed to decrypt and verify restored state. Protect the serving CA, TLS Secrets and provisioning credential as high privilege data. Keep signing keys out of support bundles.
3. Freeze provisioning and application writes. Quiesce databases using their own backup tools. Back up workload data separately from the vCluster datastore. For an offline copy, stop the tenant control plane after quiescing applications, confirm its Pod has terminated and its volume has no writers, then back up `data-$TENANT-0` with the storage provider's procedure.
4. Verify completion, integrity and the off-node copy before resuming the original workloads. Record timestamps and backup IDs. [CSI snapshots](https://kubernetes.io/docs/concepts/storage/volume-snapshots/) depend on driver support. A node-local claim alone cannot survive loss of that node.

### Restore or recover a failed upgrade

1. Fence the original instance and block client access and provisioning. Preserve the failed state. Confirm the intended owner and recovery point before attaching any volume. Use an isolated recovery environment for a drill.
2. Restore the host control plane if required, then verify the platform revision, credentials, webhook trust and [worker state](production-install.md#upgrade-and-recover). Reconcile assignment and policy before reopening traffic. Do not copy stale leases or packet-processing state to replacement workers.
3. Restore the vCluster datastore to the intended offline volume using a compatible chart and datastore version. Restore application volumes consistently. A Helm rollback changes deployed resources and cannot recover lost volume contents. Follow the [version and rollback checks](production-install.md#upgrade-and-recover).
4. Start a single authoritative instance. Verify its StatefulSet, PVC, API Service and the expected marker. Check the tenant's own access, a known permitted cross-worker path and denial from a separate tenant with receiver evidence. Rotate credentials where recovery could reintroduce old trust. Keep the old instance fenced.
5. Record the observed data loss and elapsed time. Resume writes only after the owner validates data and the operator validates isolation. If validation fails, keep access closed and preserve the original and recovery copies.

The [kind restore test](../hack/e2e/kind-vcluster-restore.sh) checks a marker in an offline local-path datastore. Production storage, application consistency and full host disaster recovery require their own drills.

## Retire a tenant

1. Recheck the inventory and UIDs above. Freeze provisioning, fence the tenant endpoint and revoke access at the issuing systems. Removing a local kubeconfig alone leaves other copies valid.
2. Agree on retention or verified destruction with the data owner. Verify independent backups before deleting anything. Inspect each [PV reclaim policy](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#reclaiming). Deleting a Namespace deletes its PVCs, and `Delete` can destroy backing storage even when the StatefulSet retained the claim.
3. Drain tenant applications while the CNI can still process DEL. Stop the virtual control plane and remove only the verified tenant release and its bindings when authorized. Account for all bound Namespaces, endpoint access, external storage and credentials. Leave the host platform and other tenants in place.
4. Once the approved Namespaces are gone, remove the verified Tenant object. The [controller finalizer](../internal/tenantcontroller/reconcile.go) waits for bound Namespaces and active Pods before worker cleanup. Investigate remaining dependencies if deletion stalls. Never strip the finalizer.
5. Confirm the old API and established sessions no longer deliver traffic, old data cannot be mounted by a new principal, and unrelated tenants still work. Check worker membership and retained storage. Keep the name quarantined if any check is unresolved.

```bash
hostctl get tenant "$TENANT" --ignore-not-found
hostctl get namespace -l "misokube.com/tenant=$TENANT"
hostctl get nodes -l "misokube.com/tenant.$TENANT=true"
```

## Compatibility

New Kubernetes 1.36.4 kind clusters from this checkout default to native
nftables. The [installer](production-install.md#kube-proxy-mode) accepts
both iptables and nftables. Upgrading MisoKube leaves the host proxy in place.
Verify the virtual API HTTPS NodePort from the intended client network.

The table summarizes the [rc.2 rehearsal](https://github.com/jovik31/misokube/actions/runs/51124957702) and local checks on that chart.

| Environment | Kubernetes and tools | OS and kernel | Evidence |
| --- | --- | --- | --- |
| GitHub Actions, one control plane and three kind workers | Kubernetes 1.36.4, kind 0.33.0, Helm 4.3.1, kubectl 1.36.7 | Ubuntu 24.04 runner, Linux amd64, shared host kernel | Full release suite, publish, anonymous pull and clean install passed. Runner kernel patch level is unpinned. |
| Local Docker on WSL2, three kind workers | Kubernetes 1.36.4, kind 0.29.0, Helm 4.3.1 | Debian 13 node containers, shared `6.6.87.2-microsoft-standard-WSL2` kernel, amd64 | Public chart install, worker traffic, tenant provisioning, PVC binding and tenant API access passed. |

The rc.2 profile uses IPv4, iptables kube-proxy and MisoKube as the first CNI. The Tenant API bundles vCluster 0.37.8. The local lab used Metrics Server 0.8.0 with kind's self-signed kubelet exception and node-local storage. Use verified kubelet TLS and a suitable backup-capable storage provider for shared deployments. Other Kubernetes versions, kernels, architectures and vCluster versions need separate validation.
