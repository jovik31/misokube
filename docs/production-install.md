# MIsoKube installation

The production manifest targets a fresh Linux amd64 host cluster or an upgrade
of MIsoKube already installed in `misokube-system`. The legacy install in
`default` needs a migration before switching namespaces. Use a supported host
Kubernetes release with iptables kube-proxy, the MIsoKube CNI as primary CNI,
working node metrics, and a default StorageClass for vCluster claims. Start
with a working control plane and an unconfigured primary CNI. Run the preflight
against the intended context. It checks node architecture, Pod and Service
CIDRs, kube-proxy mode, and existing registered vCluster API backends. On each
node the CNI installer checks kernel BTF and refuses a competing CNI config
before publishing its binary or configuration.
[Deployment trust boundary](vcluster-service-specification.md#deployment-trust-boundary)

Create the platform namespace and provision TLS and authentication material.
Use the platform trust check on the target cluster when migrating an existing
webhook installation. [Webhook trust and recovery](webhook-credential-exposure.md)

```bash
kubectl --context my-host apply -f config/production/namespace.yaml
kubectl --context my-host -n misokube-system create secret generic misokube-webhook-tls \
  --from-file=ca.crt=/secure/webhook/ca.crt \
  --from-file=tls.crt=/secure/webhook/tls.crt \
  --from-file=tls.key=/secure/webhook/tls.key
kubectl --context my-host -n misokube-system create secret tls tenant-api-tls \
  --cert=/secure/tenant-api/tls.crt --key=/secure/tenant-api/tls.key
kubectl --context my-host -n misokube-system create secret generic tenant-api-auth \
  --from-file=token=/secure/tenant-api/token
```

Use certificates for `misokube-webhook.misokube-system.svc` and
`tenant-api.misokube-system.svc` respectively. The webhook Secret uses the
issuer's public certificate in `ca.crt`.
Generate the Tenant API bearer token without a trailing newline since the
Secret supplies the exact token bytes.

Export the following values for both `make render-production` and
`make install-production`.

| Variable | Value |
| --- | --- |
| `MISOKUBE_DAEMON_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_ORCHESTRATOR_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_CNI_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_TENANT_API_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_POD_CIDR` | Host cluster's IPv4 Pod CIDR |
| `VCLUSTER_HOST_API_IP` | Host API's IPv4 address reachable from the syncer on TCP 6443 |
| `VCLUSTER_EXTERNAL_HOST` | DNS name or IPv4 address clients use for virtual API NodePorts |

Run the renderer before applying to review the pinned workload images, admission
policies, RBAC and endpoints. The installer uses only the explicit context.

```bash
make render-production > misokube.yaml
make preflight-production PRODUCTION_CONTEXT=my-host
make install-production PRODUCTION_CONTEXT=my-host
make verify-production PRODUCTION_CONTEXT=my-host
make enroll-tenant CONTEXT=my-host TENANT_API_NAMESPACE=misokube-system TENANT=demo
```

## Install with Helm

Package from the checkout so the chart includes the same RBAC, Deployments,
DaemonSet and admission policies as the direct installer. Apply the Namespace,
Tenant CRD and default Tenant with `bootstrap-production`. Use the same
bootstrap step for future CRD updates and keep the Secrets in `misokube-system`.
Helm handles workload and policy upgrades. [Helm CRD lifecycle](https://helm.sh/docs/chart_best_practices/custom_resource_definitions/)

```bash
make bootstrap-production PRODUCTION_CONTEXT=my-host
MISOKUBE_POD_CIDR=10.244.0.0/16 make preflight-production PRODUCTION_CONTEXT=my-host
make package-helm
helm --kube-context my-host upgrade --install misokube bin/helm/misokube-0.1.0.tgz \
  --namespace misokube-system --skip-crds --wait -f release-values.yaml
make verify-production PRODUCTION_CONTEXT=my-host
```

Use the [chart values](../charts/misokube/values.yaml) as the starting point for
`release-values.yaml`. Supply the four image digests and three network values.
The Secret values are Kubernetes Secret names. Plan a separate migration before
adopting an installation that the direct installer already manages. The chart
manages platform resources cluster-wide, so use one MIsoKube release per host
cluster.

The readiness check schedules an ephemeral tenant's Pods on two workers. It
checks the admission-injected node selectors, direct Pod traffic, a ClusterIP
and DNS, then deletes the test resources. Set `MISOKUBE_PROBE_IMAGE` if workers
need a mirrored BusyBox image. For uninterrupted admission rollouts, keep
three eligible nodes available for two host-networked replicas and one surge
replica. One elected replica writes Tenant placement and webhook registration.

## Upgrade and recover

Save the current chart, pinned image references, and a storage-level backup of
each vCluster control-plane PVC before upgrading. Keep the Kubernetes API and
administrative node access available independently of Pod networking. After a
failed Helm upgrade, roll back to the last verified revision and rerun
`verify-production`. Confirm that every node runs the selected daemon image
before reopening tenant access. Rollback to an image predating direct leases
restores that image's behavior on any worker where its TC programs load.

The Tenant API image defaults to the checksum-pinned vCluster 0.37.8 chart.
To rehearse another version on kind, set both `VCLUSTER_CHART_VERSION` and
`VCLUSTER_CHART_SHA256` at build time and deploy the image digest with the
matching MisoKube RBAC manifests.

```bash
docker build -f tenant-api/tenant-api/deploy/Dockerfile \
  -t localhost:5005/misokube/tenant-api:vcluster-0.37.8 tenant-api/tenant-api
```

Each provisioning request installs or upgrades its named vCluster with the
bundled chart. The API checks the latest Helm revision before provisioning and
rejects downgrades, skipped minor versions, and in-place upgrades to the
fresh-deployment 0.38 line. Rolling back the platform Helm release restores
the Tenant API image. Before reopening provisioning after a rollback, verify
the selected image includes the version guard. A provisioning request against
an image older than the guard can downgrade a tenant. Recover an already
upgraded vCluster through its tested backup and restore procedure. Verify the
retained PVC, API Service and existing kubeconfig when rehearsing an in-place
upgrade. [Upgrade guide](https://www.vcluster.com/docs/vcluster/operate/upgrade/upgrade-version) · [0.38 release notes](https://www.vcluster.com/docs/vcluster/reference/release-notes/0-38)

On a worker that lost power, confirm it is fenced before deleting its Node
object. Verify the replacement worker has a new Node registration, a valid Pod
CIDR and a ready CNI. Check tenant assignments and the surviving nodes' routes
before resuming work. A node-local storage class requires a backup or restore
plan for permanently lost vCluster volumes.

Direct Pod TCP and UDP traverse host connection tracking after TC validates
the tenant pair. Size the host's conntrack table for direct connections as
well as Service and egress connections. Allow forwarding on the managed Pod
and VXLAN interfaces, and reserve packet-mark bit 29 for MIsoKube.

## Uninstall

1. Stop provisioning and back up tenant control-plane and workload data.
   Export any vClusters being relocated. Keep CRDs, tenant Namespaces and PVCs
   until their owners verify recovery. A bound Namespace keeps its Tenant
   finalizer in place.
2. Cordon and drain the nodes while the CNI daemon can still handle Pod DEL.
   Move platform workloads, including DNS and storage provisioners, as required
   by the target CNI. Confirm that MisoKube-owned veths are gone on every node.
3. Uninstall the chart or remove the recorded installer resources through the
   Kubernetes API. Remove the dynamically registered
   `misokube-pod-admission` webhook once dependent workloads are drained.
4. On each drained node, run
   `sudo bash hack/install/cleanup-node.sh check <cluster-pod-cidr>`, then
   `sudo bash hack/install/cleanup-node.sh apply <cluster-pod-cidr>`.
   The command preserves the CNI binary and durable IPAM directory for recovery.
   Audit any matching unlabelled masquerade rules left by earlier releases
   before removing them. Install the replacement CNI and verify networking
   before uncordoning nodes.

The kind restore rehearsal demonstrates recovery of the vCluster control-plane
datastore using an offline archive of a disposable local-path PVC. On production
storage, use the provider's tested CSI/data backup procedure and restore
workload volumes separately. Retained databases and snapshots belong to the same
tenant principal. [vCluster backup scope](https://www.vcluster.com/docs/vcluster/operate/backup-restore/backup)

## Rehearse on kind with a local registry

Use kind v0.33.0 with the [three-worker release config](../config/cluster/kind_cluster_release.yaml).
The registry helper keeps the local image store in a Docker volume and configures
the selected cluster's containerd to pull through the loopback registry address.
[kind local registry](https://kind.sigs.k8s.io/docs/user/local-registry/)

```bash
kind create cluster --name misokube-release --config config/cluster/kind_cluster_release.yaml
make kind-release-registry KIND_CLUSTER_NAME=misokube-release
make build-daemon DAEMON_IMG=localhost:5005/misokube/daemon:rehearsal
docker push localhost:5005/misokube/daemon:rehearsal
docker image inspect localhost:5005/misokube/daemon:rehearsal --format '{{range .RepoDigests}}{{println .}}{{end}}'
```

Build and push the orchestrator, CNI and Tenant API images the same way, and use
the four registry digests in the installer or chart. Prepare lab TLS and a
working Metrics Server as for the direct installer. Run the kind storage API
setup for local-path storage. Once the release is ready, provision three tenants
and pass their kubeconfigs to the three-worker acceptance runner with
`--platform-namespace misokube-system`. [Scale acceptance](vcluster-service-specification.md#three-worker-acceptance-run)

The GitHub CI workflow uses GitHub-hosted runners to test and vet both Go
modules. It also packages and lints the chart and compares its rendered
resources with the production installer. It needs no deployment credentials
or repository secrets. Once checks have appeared on GitHub, a repository admin
can make them required in the target branch's ruleset.
[Repository workflow](../.github/workflows/ci.yml) ·
[GitHub status checks](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets#require-status-checks-to-pass-before-merging)

The on-demand [release rehearsal](../.github/workflows/release-rehearsal.yml)
builds the images and Helm package from an archive of the checked-out commit.
It runs the full vCluster acceptance suite, the three-tenant traffic matrix,
the host-native held-reply and VIP reuse checks, both worker membership
scenarios and a PVC restore. The artifact includes the source commit, image
digests and the exact Helm package. To run it locally, use a clean checkout
and pass a new artifact directory to `bash hack/e2e/kind-release.sh`.
The kind registry references are local to the rehearsal. Publish a qualified
release through the chosen registry and verify its content digests before
distributing the chart values.
