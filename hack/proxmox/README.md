# Install and test MisoKube on existing Kubernetes VMs

Start from the repository root or the extracted directory that contains
`hack/`. The full lab ZIP includes the image build sources. With the operator
ZIP, use the matching public release bundle or a trusted private `images.json`
and start at installation.
The [lab script](lab.py) uses Kubernetes APIs. It leaves the Proxmox VMs,
Kubernetes control plane and worker membership in place. Use a dedicated lab.
Review the [VM trust and credential requirements](../../docs/threat-model.md#existing-vm-lab-and-private-docker-hub)
before publishing images or handing out tenant access.

| What you have | Where to start |
| --- | --- |
| Kubernetes with no primary CNI | Use an approved [public release](../../docs/production-install.md#public-docker-hub-releases) or publish private images, then run `install`. |
| MisoKube already in `misokube-system` | Run `demo` with the operator credentials. |
| A tenant vCluster with its own kubeconfig | [Create a Service](#3-create-a-tenant-service). |
| A cluster using another primary CNI | Stop. Plan a separate migration or use a cluster prepared for MisoKube. |

## Publish four images to private Docker Hub

On a Linux build machine with Docker Buildx and Python 3.10+, create a
**private** Docker Hub repository under your own account or organization.
Replace the sample account names with yours.
Use a Docker Hub personal access token with read and write access at the
hidden prompt. Use `--token-file /secure/publisher-token` for automation.

```bash
python3 hack/proxmox/lab.py publish \
  --repository myorg/misokube --username mypublisher --output images.json
```

The publisher [checks repository visibility](https://docs.docker.com/reference/api/hub/latest/operations/GetRepository/)
before building. One repository holds distinct tags for the Linux amd64
daemon, CNI, orchestrator and Tenant API. Each run uses a new tag suffix.
After all four pushes, the script writes the repository and four SHA-256
digests into a new `images.json`. Transfer this file through a trusted channel
to the operator along with the same code or ZIP. The operator should verify
its origin because the CNI and NodeAgent run with host privileges. Never
transfer the publisher token. A failed publish may leave some tags on Docker Hub.

## Install and run the complete demo

On the Linux admin machine, use Bash, kubectl, curl, OpenSSL and Python 3.10+.
Use the same OS account throughout. This workflow needs one labeled control
plane, at least two Linux amd64 workers, kernel BTF, IPv4 Pod CIDRs on the
nodes, the `ServiceCIDR` API and iptables kube-proxy. The initial install
expects nodes waiting for their first CNI. It stops on Ready nodes or a
platform Namespace it does not own. Check [host prerequisites](../../docs/production-install.md).

Use the real host kubeconfig and context. Replace the three example network
values. `--pod-cidr` covers the entire Pod network. `--api-ip` is the host
API IPv4 reachable by the vCluster syncers on TCP 6443. `--external-host` is
the node IP or DNS name reachable from the operator for the allocated HTTPS
NodePorts. Restrict those ports to trusted clients and UDP 4789 to the workers.

Choose one image source. Start with a clean shell to avoid mixing previous
image or chart overrides with the selected release.

- **Public release.** [Verify the complete bundle](../../docs/production-install.md#install-a-published-build)
  and keep all files together. Use an operator ZIP or checkout from the same
  commit. Copy `MISOKUBE_RELEASE_SHA256` from the protected GitHub publish job
  summary for that exact run attempt. Deriving it from the download would
  defeat the independent check. Keep both exports below for repeat tests.
- **Private build.** Use the digest file transferred by your publisher.
  Replace the first two exports below with `export MISOKUBE_IMAGES_FILE="$PWD/images.json"`
  and replace `--public` with `--pull-user myreader`. Leave
  `MISOKUBE_RELEASE_SHA256` unset.

```bash
export MISOKUBE_RELEASE_SHA256='<paste the 64 hex characters from the publish job>'
export MISOKUBE_IMAGES_FILE=/secure/release/images.json
export KUBECONFIG=/etc/kubernetes/admin.conf
kubectl config get-contexts
HOST=$(kubectl config current-context)
kubectl --context "$HOST" get nodes -o wide

python3 hack/proxmox/lab.py install \
  --context "$HOST" --images "$MISOKUBE_IMAGES_FILE" --public \
  --pod-cidr 10.244.0.0/16 --api-ip 192.0.2.10 --external-host 192.0.2.11 \
  --lab-addons
```

Public mode verifies anonymous access to all four digests and omits the
registry Secret. For private images, supply a **separate read-only Docker Hub token**.
For automation use `--pull-token-file /secure/reader-token`. The script checks
pull access to each digest. The operator controls the token's permissions.
The token becomes the `misokube-dockerhub` image pull Secret in
`misokube-system`. Only the four MisoKube components are published. Nodes
also need access to the public vCluster, DNS, storage, metrics and probe images.

The command runs these steps in order.

1. Validate the selected images and render the installation before writing
   cluster resources. For official releases this verifies the pinned bundle,
   installer and bootstrap manifests. Check host networking, required APIs,
   node roles and image access.
2. Generate lab TLS certificates for the webhook and Tenant API and a random
   operator bearer token. The serving certificates last 90 days. Protect and
   back up `~/.kube/misokube/.lab-<host-uid>/`, including the CA private key.
3. Install the CRD, default Tenant, permissions, CNI, NodeAgents, orchestrator,
   admission controls and Tenant API. Wait for healthy workers and node metrics.
4. Verify all four running image digests, including the completed CNI
   installers, then run the temporary cross-worker host test. Create `blue`
   and `red` on all eligible workers. Each receives its own vCluster,
   retained PVC and kubeconfig.
5. Run the eight tenant checks. Create and probe a separate HTTP Service in
   each vCluster using Pod IP, ClusterIP and Service DNS.

`--lab-addons` supplies a missing default StorageClass using
[local-path provisioner](https://github.com/rancher/local-path-provisioner)
and a missing [Metrics Server](https://github.com/kubernetes-sigs/metrics-server).
The script verifies both downloaded manifests by SHA-256. Local volumes
stay on their node. Use existing storage and metrics by omitting the flag.
The new Metrics Server checks kubelet certificates against the cluster CA.
For a disposable lab using self-signed kubelet certificates, explicitly add
`--insecure-kubelet-tls` when installing the add-ons. This disables that
verification for Metrics Server. Existing add-ons keep their settings.

Use `--skip-demo` to stop after platform readiness. This also skips runtime
digest verification. Run `bash hack/proxmox/test-services.sh host "$HOST"`
with the same exports to perform that check separately.
Use `--cleanup` to remove
the two Service demo Namespaces after testing. The tenants and storage persist.
The default keeps the Services and prints an inspection and cleanup command
for each. A failed run exits nonzero and leaves installed resources available
for diagnosis.

## Run again or use an installed platform

Use `demo` after a successful install or to resume after a failed test.
Restore the original image exports first. Without them the host test checks
consistency against the live controllers alone. Runtime `imageID` must include
the pinned digest. Config IDs or a platform digest different from a pinned
image index will fail [runtime verification](../../docs/production-install.md#verify-the-installation).

The same operator can reuse kubeconfigs recorded for this host. Each run
creates new Service demo Namespaces. For an independently installed platform,
set `TENANT_API_CA` and `TENANT_API_TOKEN_FILE` as in step 2 below. Use new
tenant names if an earlier manual deployment already owns `blue` or `red`.

```bash
python3 hack/proxmox/lab.py demo --context "$HOST" --cleanup
# For a separate pair, add --blue lab-blue --red lab-red
```

If platform installation itself failed, correct the failing dependency and
repeat `install` with the original release inputs, local state and settings.
The installer checks the platform Namespace UID before resuming. It does
not reset Kubernetes, remove another CNI or delete existing tenants.
The following sections cover individual stages and troubleshooting.

## 1. Check the host

These scripts assume the VMs already form a Kubernetes cluster. Choose the
host admin kubeconfig and replace `my-host` with a context name shown by
`kubectl config get-contexts`. Keep that file on the operator's machine.

```bash
export KUBECONFIG=/secure/host.yaml
kubectl config get-contexts
HOST=my-host
```

For a manual installation, follow the
[installation guide](../../docs/production-install.md). Run
`bash hack/install/preflight.sh "$HOST" 10.244.0.0/16` with your actual Pod
CIDR before installing MisoKube. After installation, check the host.

```bash
kubectl --context "$HOST" -n misokube-system rollout status deployment/tenant-api
kubectl --context "$HOST" get storageclass
bash hack/proxmox/test-services.sh host "$HOST"
```

The host test assumes the production namespace `misokube-system` and two
eligible workers. It creates a temporary Tenant and host Namespace, checks
admission, placement, cross-worker HTTP and Service DNS, then cleans up.
It can run before any vCluster is provisioned. It leaves no tenant kubeconfig.

## 2. Create the blue and red tenants

Use the host admin account with port-forward access. Check that the host has
working node metrics and a default StorageClass for the vCluster PVCs.
The syncer must reach `VCLUSTER_HOST_API_IP` on TCP 6443. Your admin machine
must reach the allocated HTTPS NodePorts on `VCLUSTER_EXTERNAL_HOST`.
Allow these ports only from authorized networks.

Set the paths to the public CA certificate for `tenant-api.misokube-system.svc`
and the operator token used to create the `tenant-api-auth` Secret at install
time. Keep the token and host credentials private. Use fresh tenant names.

```bash
export TENANT_API_CA=/secure/tenant-api/ca.crt
export TENANT_API_TOKEN_FILE=/secure/tenant-api/token
TENANTS="$HOME/.kube/misokube"
bash hack/proxmox/create-tenant.sh --context "$HOST" --tenant blue --workers 2
bash hack/proxmox/create-tenant.sh --context "$HOST" --tenant red --workers 2
```

`--workers` specifies the number of workers per tenant (`spec.zones`).
For a single Service demo, create just `blue`. For the isolation suite, both
tenants need two workers in common. On a lab with three eligible workers,
request `3` for both tenants to ensure that overlap.

For each tenant, the [helper](create-tenant.sh) opens a temporary loopback
port-forward and checks the Tenant API over verified HTTPS. It then
[enrolls the host Namespace](../install/enroll-tenant.sh) and grants the
provisioner permissions there. For `blue`, it sends
`POST /tenant` with `{"name":"blue","zones":2}`. The API creates the Tenant,
waits for worker assignment and provisions the vCluster in `misokube-blue`.
The helper saves the returned kubeconfig with mode `0600` and checks access.
Allow several minutes. Only give a tenant its own kubeconfig.

```bash
kubectl --context "$HOST" get tenants.misokube.com blue red \
  -o 'custom-columns=TENANT:.metadata.name,WORKERS:.status.assignedNodes'
kubectl --kubeconfig "$TENANTS/blue.yaml" get namespace kube-system
kubectl --kubeconfig "$TENANTS/red.yaml" get namespace kube-system
```

Tenants and their storage persist after the tests. The helper stops if it
finds a matching Tenant, host Namespace or local kubeconfig. If the final
access check fails, keep the saved kubeconfig and retry the corresponding
`kubectl` command above after checking the NodePort and firewall. If creation
stopped earlier, inspect the host before retrying. These commands check `blue`.

```bash
kubectl --context "$HOST" get tenants.misokube.com blue -o yaml
kubectl --context "$HOST" -n misokube-blue get pods,pvc,svc
kubectl --context "$HOST" -n misokube-system logs deployment/tenant-api --tail=50
```

For an already enrolled Namespace, review the
[manual API procedure](../../tenant-api/README.md#provision-a-tenant).
Use the existing tenant name and worker count in the request. Repeating
`POST /tenant` can change the assignment and upgrade an existing release.

## 3. Create a tenant Service

Choose **one** of these commands. The first uses the file saved by
`create-tenant.sh`. The second works with any saved tenant kubeconfig. The
third selects a named tenant context from `$KUBECONFIG` or `~/.kube/config`.
Use `kubectl config get-contexts` to list the available names. Add
`--kubeconfig FILE --context NAME` together for a file with multiple contexts.

```bash
bash hack/proxmox/create-service.sh --tenant blue
bash hack/proxmox/create-service.sh --kubeconfig "$HOME/.kube/misokube/blue.yaml"
bash hack/proxmox/create-service.sh --context blue-vcluster
```

The script leaves a new `mk-demo-*` Namespace in the vCluster and prints
the cleanup command. Append `--cleanup` to remove that Namespace automatically.
Use `--help` for all options. It never silently selects the host context.

A [Tenant manifest](../e2e/fixtures/tenant-a.yaml)
requests worker assignment. It contains no cluster endpoint or credentials.
Provision a vCluster first and use the kubeconfig returned by the Tenant API.
A leading slash selects a path from the VM filesystem root. Running as root
normally searches `/root/.kube`. Use the original operator account or pass
the full path to its authorized tenant kubeconfig.

The [manifest](service.yaml) creates a web Deployment, a selector-backed
IPv4 ClusterIP Service and a client Pod. Expect three `PASS` lines. The client
checks the exact response `misokube-ok` through the Pod IP on TCP 8080, the
Service IP on TCP 80 and the name `web` on TCP 80. The Service is internal.
Test it from a Pod in the tenant. MisoKube derives the grant from the synced
Service and its ready endpoints.

For an **existing Deployment**, replace `my-app`, `default` and the target
port with your workload's values. The following is independent of the demo.

```bash
kubectl --kubeconfig "$TENANTS/blue.yaml" -n default expose deployment my-app \
  --name=my-app-svc --type=ClusterIP --port=80 --target-port=8080
kubectl --kubeconfig "$TENANTS/blue.yaml" -n default get svc my-app-svc -o wide
kubectl --kubeconfig "$TENANTS/blue.yaml" -n default get endpointslices \
  -l kubernetes.io/service-name=my-app-svc -o wide
```

## 4. Test isolation

For the full VM checks, provision two **test** vClusters on the same host
with two shared, Ready workers. Supply each release name followed by its
own kubeconfig. Use the actual host context. The operator needs permission
to inspect tenant registrations, nodes, synced objects, logs and EndpointSlices
and to execute probes in the synced Pods and read nftables in NodeAgents.

```bash
bash hack/proxmox/test-services.sh tenants "$HOST" blue "$TENANTS/blue.yaml" red "$TENANTS/red.yaml"
```

Use `all` in place of `tenants` to repeat the host test as well. The tenant checks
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
