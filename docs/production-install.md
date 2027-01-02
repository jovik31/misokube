# MisoKube installation

For the public automatic chart, follow the [Helm quick start](../charts/misokube/README.md#quick-start-for-the-automatic-chart).
Keep `site.yaml` for upgrades. The [operator guide](operations.md) covers
diagnostics, tenant creation, backup, disaster recovery and retirement.

For a first installation from a distributor’s release bundle, use the
[standalone Helm guide](../charts/misokube/README.md). It covers bootstrap,
credentials and cross-worker verification on an admin computer with no checkout.
The commands below are for operators with the project files. They use
`bootstrap: external` and preserve operator ownership of credentials and
the default Tenant. The automatic chart has a separate lifecycle.

The production manifest targets a fresh Linux amd64 host cluster or an upgrade
of MisoKube already installed in `misokube-system`. The legacy install in
`default` needs a migration before switching namespaces. For production,
use a supported host Kubernetes release with nftables or iptables kube-proxy.
The [experimental eBPF mode](ebpf-service-proxy.md) targets fresh test
clusters without kube-proxy. All modes require MisoKube as the primary CNI,
working node metrics and a default StorageClass for vCluster claims. Start
with a working control plane and an unconfigured primary CNI. Run the preflight
against the intended context. It checks node architecture, Pod and Service
CIDRs, kube-proxy mode, and existing registered vCluster API backends. On each
node the CNI installer checks kernel BTF and refuses a competing CNI config
before publishing its binary or configuration.

The NodeAgent and CNI run as root. Keep the host directory
`/var/run/misokube` root-owned and unwritable by group and others.
The agent binds `misokube.sock` there with mode `0600`. It refuses to
replace a live socket, symlink or regular file. Treat repeated CNI DEL
errors as incomplete cleanup and investigate the agent before draining
or removing the node. If DEL never arrived, follow the
[node-local recovery procedure](#recover-a-missing-cni-del).

Require effective Baseline or Restricted Pod Security Admission enforcement
for tenant workloads on the host. Before upgrading, [review existing
Namespaces and workloads](#enroll-and-migrate-tenant-namespaces).
Restrict virtual API NodePorts to authorized clients and
VXLAN to the trusted worker underlay.
[Deployment trust boundary](vcluster-service-specification.md#deployment-trust-boundary) ·
[Security conditions to verify](threat-model.md#conditions-for-applying-the-claim) ·
[Deployment gates and operator checks](threat-model.md#deployment-gates)

### Select the build and host settings

Use a trusted checkout or source archive matching the build. Export the
three network settings below and choose one image source.

- **Official release.** [Verify the public bundle](#install-a-published-build)
  and export both `MISOKUBE_IMAGES_FILE` and `MISOKUBE_RELEASE_SHA256`.
  Leave the four individual image variables unset. The direct installer
  and Helm select the package from the bundle automatically.
- **Your build.** Export the four distinct digest references below or set
  `MISOKUBE_IMAGES_FILE` to a JSON file with a Docker Hub `repository`
  (`owner/repository`) and a `digests` object. Supply a distinct SHA-256
  digest for each of `daemon`, `orchestrator`, `cni` and `tenant-api`.
  Clear any previous public release pin and chart override. You control
  the provenance of these inputs. By default the direct installer reads
  local manifests and the Helm targets package the checkout.

| Variable | Value |
| --- | --- |
| `MISOKUBE_DAEMON_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_ORCHESTRATOR_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_CNI_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_TENANT_API_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_POD_CIDR` | Host cluster's IPv4 Pod CIDR |
| `MISOKUBE_KUBE_PROXY_MODE` | Defaults to `auto`. Pin `nftables` or `iptables` to require that host mode. The experimental `none` option enables MisoKube Service routing on a fresh host without kube-proxy. |
| `VCLUSTER_HOST_API_IP` | Host API's IPv4 address reachable from the syncer on TCP 6443. In `none` mode all platform nodes must reach it directly. |
| `VCLUSTER_EXTERNAL_HOST` | DNS name or IPv4 address clients use for virtual API NodePorts |
| `MISOKUBE_IMAGE_PULL_SECRET` | Optional name of an existing registry Secret in `misokube-system` |
| `MISOKUBE_IMAGES_FILE` | Path to the public bundle's `images.json` or your private digest file |
| `MISOKUBE_RELEASE_SHA256` | Required for a public bundle. Copy the hash of `SHA256SUMS` from the protected publish job summary. |
| `MISOKUBE_HELM_CHART` | Optional local `.tgz` for direct, bootstrap and Helm targets. For public installs it must match the verified package byte for byte. |

For private images, both installers attach the named pull Secret to
the DaemonSet and both Deployments. This also covers the CNI init container.
Use a registry account with pull access only. The variable holds a Secret
name and should never contain a token. Leave it unset for public pulls.

### Kube-proxy mode

Use native nftables for new Kubernetes 1.36.4 hosts. This is the default
in the bundled kind profiles. The host administrator chooses the proxy
when creating a cluster. To create a new kind cluster with the previous
mode, run `MISOKUBE_KUBE_PROXY_MODE=iptables make kind-cluster`. The
creation command leaves a cluster of the same name untouched.

In the standard modes the installer reads the kube-proxy ConfigMap and
leaves the proxy unchanged. Use a matching chart, installer and orchestrator.
The published `0.2.0-rc.2` chart still requires iptables.

| Existing host | Direct installer environment | Helm `network.kubeProxyMode` |
|---|---|---|
| Accept either supported mode | Unset or `MISOKUBE_KUBE_PROXY_MODE=auto` | Omit the field or use `auto` |
| Require native nftables | `MISOKUBE_KUBE_PROXY_MODE=nftables` | `nftables` |
| Require iptables | `MISOKUBE_KUBE_PROXY_MODE=iptables` | `iptables` |
| Fresh test cluster without kube-proxy | `MISOKUBE_KUBE_PROXY_MODE=none` | `none` |

For [experimental eBPF routing](ebpf-service-proxy.md), use a fresh host
without another Service proxy and build the images and chart from the same
checkout. Keep `none` explicit during creation, installation and upgrades.
Preflight checks for a conflicting kube-proxy DaemonSet or Pods. It neither
requires the kube-proxy ConfigMap nor removes old proxy rules. Set
`network.kubernetesAPIIPv4` to a direct, reachable host API address.
Platform components need it before they can route Service traffic.
TC eBPF owns Service NAT, reply checks and
[outbound Pod masquerading](ebpf-service-proxy.md#outbound-pod-masquerading)
in this mode. The agent installs no iptables or nftables rules.

In `none` mode the default [per-tenant limits](ebpf-service-proxy.md#per-tenant-limits)
are 8,192 flows and 16,384 port reservations per node for ordinary traffic.
Verified DNS and API traffic can use another 256 flows and 512 reservations
per tenant, subject to [node limits](ebpf-service-proxy.md#dns-and-api-capacity). Set
`network.serviceTenantFlowLimit` and `network.serviceTenantReservationLimit`
in Helm or use `MISOKUBE_SERVICE_TENANT_FLOW_LIMIT` and
`MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT` with the installer.

In `none` mode, set `network.serviceMetricsPort` in Helm or
`MISOKUBE_SERVICE_METRICS_PORT` with the installer to an unused port
from 1024 through 65535 to enable Prometheus metrics on each node's
`127.0.0.1`. The default `0` disables the listener. The
[monitoring example](../examples/monitoring/README.md) includes a
local scrape configuration, alert rules and a Grafana dashboard.

An omitted or empty mode in Kubernetes' own proxy configuration means
iptables. An explicit mode mismatch or unsupported proxy fails preflight.
If kube-proxy specifies a nonempty `clusterCIDR`, it must match the host
Pod CIDR. The direct installer reads kubeadm block YAML or JSON. Automatic
Helm checks run at install, upgrade and `helm test`. Existing site files
without a proxy field continue to work. To enforce a specific mode on
every upgrade, keep the pin in your Helm values file and pass it each
time, or set `MISOKUBE_KUBE_PROXY_MODE` on each installer invocation.

Native nftables kube-proxy requires Linux 5.13 or newer. Installations
with kube-proxy retain the iptables Pod masquerade rule. A NodeAgent
upgrading from an older proxy-free build uses iptables once to remove
that build's tagged rule for the configured cluster Pod CIDR.
By default native nftables kube-proxy exposes
NodePorts on primary node addresses and leaves firewall access to the
operator. Check the [Kubernetes migration guidance](https://kubernetes.io/docs/reference/networking/virtual-ips/#migrating-from-iptables-mode-to-nftables).
Use a routable primary address or load balancer for `tenantKubeconfigHost`
and restrict the HTTPS NodePort to authorized client networks. Verify TLS
and access from those networks. The [kind tests](nftables-kube-proxy.md)
exercise a client outside the nodes on the Docker host.

### Prepare a new installation

Prepare the platform Namespace and provision TLS and authentication material.
Run these commands in order and stop if any fails. Use the platform trust check on the target cluster when migrating an existing
webhook installation. [Webhook trust and recovery](webhook-credential-exposure.md)

```bash
make preflight-production PRODUCTION_CONTEXT=my-host
make bootstrap-production PRODUCTION_CONTEXT=my-host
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

Bootstrap applies the Namespace and Tenant CRD, waits for the CRD to
become established, then applies the default Tenant. These objects remain
outside Helm ownership. When a package is selected, all three manifests
come from it. The installer checks the packaged files, installer scripts
and checkout bootstrap manifests before applying any of them. A failed
cluster write can still leave a partial installation.

### Install directly

Run the renderer before applying to review the pinned workload images, admission
policies, RBAC and endpoints. The installer uses only the explicit context.
The `make install` alias also requires `PRODUCTION_CONTEXT` and pinned
images. Earlier standalone Tenant API targets imported an image into the
local container runtime and applied resources in `default`. Use the platform
installer or Helm to deploy all four components together.

```bash
make render-production > misokube.yaml
make install-production PRODUCTION_CONTEXT=my-host
make verify-production PRODUCTION_CONTEXT=my-host
```

## Enroll and migrate tenant Namespaces

Only `default`, `kube-system`, `kube-public`, `kube-node-lease` and
`misokube-system` receive the default tenant automatically. Reserve them for
infrastructure. Every other host Namespace needs a managed tenant binding
before it can run Pods. Include storage and monitoring add-ons in your review.

For a new vCluster, run [enrollment](../hack/install/enroll-tenant.sh) after
installation, before calling the [Tenant API](../tenant-api/README.md#provision-a-tenant).
This example creates `misokube-demo`, grants the API provisioning rights
there and sets the Pod Security enforcement label to Baseline.

```bash
make enroll-tenant CONTEXT=my-host TENANT_API_NAMESPACE=misokube-system TENANT=demo
```

Before rolling out the new policy and agents on an existing host, pause
provisioning and check each Namespace against its intended owner.

1. Review the existing workloads. Verify the `misokube.com/tenant` label, the matching
   `misokube.com/vcluster` annotation for a vCluster, and effective Baseline or
   Restricted Pod Security. Host-native tenant Namespaces omit the annotation.
2. For a correctly registered vCluster, rerun enrollment with its existing name
   to add `misokube.com/managed: "true"`. The script preserves Restricted.
   For a bound host-native Namespace, add the missing managed label without
   registering a vCluster. The [Namespace policy](../config/admission/vcluster-namespace.yaml)
   requires permission to create `tenants.misokube.com` as well as authority
   to update the Namespace. The enrollment script uses a patch.
3. The tenant binding and vCluster registration are immutable. To move from
   an unbound Namespace, change tenant or change registration, back up the
   workloads and migrate them into a newly provisioned Namespace.
4. Remove `misokube.com/tenant` and `misokube.io/tenant` labels and annotations
   from Pod templates and replace affected Pods. Check projected Pods on the
   host. Admission rejects these keys even when they match the Namespace.
   The NodeAgent rechecks bindings on restart and refresh. It can revoke
   an existing attachment if the Pod identity is invalid. Verify worker
   placement and connectivity after the rollout.

## Install with Helm

Complete [host preparation](#prepare-a-new-installation) above, including the
three required Secrets. Keep the [image inputs](#select-the-build-and-host-settings)
exported for rendering, installation and verification. Replace the example
addresses and context. The targets need Bash, Make, Python 3, kubectl and
Helm. CI uses Helm 4.3.1.

```bash
export MISOKUBE_POD_CIDR=10.244.0.0/16
export VCLUSTER_HOST_API_IP=10.80.1.10
export VCLUSTER_EXTERNAL_HOST=vclusters.example.org

make render-helm > misokube-helm.yaml
# Review the render, then select the host cluster explicitly.
make install-helm PRODUCTION_CONTEXT=my-host
make verify-production PRODUCTION_CONTEXT=my-host
```

`render-helm` works offline and includes the CRD. The Namespace and default
Tenant are separate bootstrap resources. `install-helm` renders and validates
the selected chart and values, checks the host API and required Secret
names, repeats bootstrap from the same package and waits for the Helm
rollout. Use this same path for upgrades. Investigate any failed readiness
check before admitting tenants. The release owns cluster-wide resources. Use one
installation per host in `misokube-system` and plan a separate migration for
resources already managed by the direct installer.

### Native Helm commands

For site-specific values inside the checkout, create `config/local/` and
copy the [chart defaults](../charts/misokube/values.yaml) to
`config/local/values.yaml`. Git ignores this directory. Helm reads the file
only when you pass it with `-f`. Supply the four image digests and three network
values. Set `imagePullSecret` for private images. All Secret settings take
existing Secret names. For a public bundle, use its packaged chart and add
`-f images-values.json` after `-f config/local/values.yaml` for the verified digests.
For a source build, `make package-helm` assembles the shared RBAC, workloads,
admission policies and CRD into a self-contained package. The source chart
directory requires this build step.

For a local build, retain the same four image pins in the environment for
verification. Use one package for both commands. Adjust the package filename
to the version produced by `make package-helm`.

```bash
make package-helm
export MISOKUBE_HELM_CHART="$PWD/bin/helm/misokube-0.1.0.tgz"
make preflight-production PRODUCTION_CONTEXT=my-host
make bootstrap-production PRODUCTION_CONTEXT=my-host
helm --kube-context my-host upgrade --install misokube "$MISOKUBE_HELM_CHART" \
  --namespace misokube-system --skip-crds --wait --timeout 5m -f config/local/values.yaml \
  --set-string bootstrap=external
make verify-production PRODUCTION_CONTEXT=my-host
```

Repeat bootstrap for [CRD upgrades](https://helm.sh/docs/chart_best_practices/custom_resource_definitions/).
Native Helm reads the paths and values you supply directly. It bypasses the
installer's bundle validation during `helm upgrade`. Prefer `make install-helm`
for public releases.

### Verify the installation

Run `make verify-production PRODUCTION_CONTEXT=my-host` with the original
image inputs exported. After rollout and before creating temporary probes,
the verifier compares the four pins with the DaemonSet and Deployment
templates. It follows controller and ReplicaSet UIDs to the Pods, checks
replica counts and distinct agent nodes, and requires ready running
containers and successful CNI init containers. Each runtime `imageID`
must report the pinned digest.

With no image, chart or release inputs, the verifier only checks consistency
against the live controller pins. That mode cannot detect a coordinated
change to controllers and Pods. A runtime that reports only a config ID,
or a different platform digest for an image index, cannot establish the
expected digest and fails the check. Inspect the runtime and selected
Linux amd64 manifest before proceeding. This is a point-in-time check of
Kubernetes status. It relies on trusted nodes and does not attest the
installed host binary or loaded eBPF programs.

The readiness check schedules an ephemeral tenant's Pods on two workers. It
checks that host admission denies a wildcard toleration in the tenant
Namespace, verifies stable tenant selectors and worker eligibility, and
tests direct Pod traffic, a ClusterIP and DNS. It then deletes the test
resources. Set `MISOKUBE_PROBE_IMAGE` if workers
need a mirrored BusyBox image. For uninterrupted admission rollouts, keep
three eligible nodes available for two host-networked replicas and one surge
replica. Preflight warns when it cannot identify three eligible hostnames
and a spare TCP port 8443 during an upgrade. It cannot predict resource
pressure, host processes or other scheduler constraints. One elected replica
writes Tenant placement and webhook registration.
Verify that `misokube-pod-admission` contains one fail-closed
`pods.misokube.com` webhook covering Pod CREATE and UPDATE across all
Namespaces. [Admission checks](webhook-credential-exposure.md#check-an-installation)

## Inspect worker policy readiness

The NodeAgent uses the platform Namespace from the downward API. Its
`misokube-policy-heartbeats` Role allows get, create and update on Leases
in that Namespace. The leader lists Leases and patches the worker's
`misokube.com/policy-ready` label and the inverse
`misokube.com/policy-unavailable=true:NoSchedule` taint. Restrict write access to platform
identities. Keep node clocks synchronized. These Leases are independent
of the kubelet's own heartbeat.

```bash
kubectl get nodes -L misokube.com/vtep-ready,misokube.com/policy-ready
kubectl get nodes -o 'custom-columns=NAME:.metadata.name,TAINTS:.spec.taints'
kubectl -n misokube-system get leases -l misokube.com/policy-heartbeat=true \
  -o 'custom-columns=NODE:.metadata.ownerReferences[0].name,UID:.spec.holderIdentity,RENEWED:.spec.renewTime,TTL:.spec.leaseDurationSeconds'
kubectl -n misokube-system logs -l app=daemon -c daemon --prefix --since=10m --tail=-1
```

A healthy participating worker should have both labels set to `true` and
no policy taint. Compare its
Node UID with the Lease holder. An empty renewal time means the agent has
yet to publish policy. A 30-second-old heartbeat is ineligible. The leader
normally sweeps every two seconds. Check leader election, API connectivity,
time synchronization, RBAC and NodeAgent publication errors when the label
is missing. Never force it to true to unblock a rollout.

The DaemonSet runs `/daemon --check-ready`. It asks the running agent for
its local admission status over the Unix socket, checking the same deadline
and pinned direct policy as ADD. This internal request works with the
installed CNI 0.4.0 configuration. A successful probe still leaves live API
identity checks for each ADD.

In native mode the startup and liveness probes also run
`/daemon --check-live`. A stalled agent or repeated local Service state
failures can cause a container restart. An API outage can leave a
responsive agent unready. Check the [recovery timing and failure
handling](ebpf-service-proxy.md#nodeagent-recovery) before intervening.

On proxy-free test clusters, also [inspect the Service lease, TC hooks and
route](ebpf-service-proxy.md#inspect-a-node) on each node. A live lease
alone does not verify that traffic reached the intended backend.

A NoSchedule taint affects new placements for **all** Pods without a matching
toleration on that worker. The agent and orchestrator tolerate it for recovery.
The `misokube-worker-eligibility` admission policy denies tenant tolerations
for this key and wildcard tolerations covering NoSchedule at creation and
update. Use specific tolerations for unrelated infrastructure taints.

A failed policy refresh blocks new attachments and can interrupt existing
traffic on that worker. The agent retries automatically. Look for successful
policy publication, a new renewal time, the restored label and successful
Pod and Service controls before declaring recovery. A local CNI failure
after binding may leave the Pod waiting for its sandbox. Check the host Pod
events as well as scheduling. See
[worker recovery](vcluster-service-specification.md#worker-eligibility-and-attachment).

## Recover a missing CNI DEL

The shipped `/etc/cni/net.d/10-tenantcni.conf` uses CNI 0.4.0. Its runtime
dispatcher cannot invoke GC. If a sandbox disappears without a successful
DEL, the agent keeps the IP reserved across restarts, even when the veth is
gone. Leave `/var/lib/cni/tenantcni/ipam` intact.

On the **affected worker**, verify that the host CNI binary and running
NodeAgent both come from the release with recovery support. In a host shell
with `CNI_COMMAND` unset, inspect the reservations through the agent socket.

```bash
sudo /opt/cni/bin/tenantcni --list-orphans
```

The JSON `owners` array shows allocations whose Pod UID is missing from a
fresh local Pod list. `ageSeconds` measures time since allocation and is
`null` for older records without a timestamp. Age alone never permits reuse.
If the report contains a `warning`, it shows **all active reservations**.
Stop and restore Node registration or Kubernetes API access before retrying.

To recover one confirmed lost DEL, the worker needs a trusted `crictl` at
`/usr/local/bin/crictl` or `/usr/bin/crictl` and operator access to the local
containerd endpoint `unix:///run/containerd/containerd.sock`. Keep that socket
out of the DaemonSet. Copy the full `containerID`, `ifname`, `podUID` and `ip`
from one report entry into the prompt, separated by spaces.

```bash
read -r -p 'containerID ifname podUID ip > ' containerID ifname podUID ip &&
  sudo /opt/cni/bin/tenantcni --recover-orphan "$containerID" "$ifname" "$podUID" "$ip" &&
  sudo /opt/cni/bin/tenantcni --list-orphans
```

The command rereads the owner and queries all local sandboxes, including
non-ready ones. The inventory must match at least one local Pod UID and
contain neither the target sandbox ID nor the target Pod UID. The agent
rechecks the allocation and verifies that the UID and IP are absent from
a fresh list of Pods on that node, including terminating Pods. If evidence
is unavailable or ambiguous, leave the IP quarantined. Check for missing
or conflicting direct `/32` routes on managed host veths (group `0x4d4b`)
before retrying a link discovery failure. If ADD or DEL was in progress,
rerun the procedure with fresh evidence after the operation finishes.

On success the entry disappears from the report. The agent removes any
verified surviving veth, clears datapath and conntrack state, then records
retirement on disk. A failure at any step keeps the address reserved.
Reuse requires an authoritative Pod read started **after** retirement that
finds the old UID absent or terminating, followed by at least 52 seconds
and another successful check. An agent restart repeats the read and wait.

### Runtime GC with CNI 1.1.0

Keep the shipped configuration during upgrades. The installer refuses a
differing existing file. Rehearse any version change separately on a fresh
or drained worker with matching installer configuration, CNI binary, daemon
and a runtime that issues GC. Verify ADD, CHECK, DEL and GC before rollout.
The `tenantcni` plugin requires an explicit `cni.dev/valid-attachments` array
of `containerID` and `ifname` pairs. A missing or null list, duplicate entries,
or an omission conflicting with a local Pod UID or IP blocks the sweep.
Use a trusted runtime with a complete inventory. The pinned libcni can
issue DEL for omitted cached attachments before calling plugin GC.
Never synthesize an empty array to force cleanup. GC can retire reservations
for missing links under the same reuse delay. A surviving veth requires the
operator procedure above. After any GC error, inspect the report again
because other eligible entries may already have retired.

## Upgrade and recover

Save the current installer, package, image pins and a storage-level backup
of each vCluster control-plane PVC before upgrading. For public releases
retain the complete bundle and its independent pin. Keep the Kubernetes API and
administrative node access available independently of Pod networking. After a
failed Helm upgrade, roll back to the last verified revision, check the
separately managed bootstrap resources for compatibility and rerun
`verify-production` with the restored revision's image inputs. Confirm that
every node runs the selected daemon image before reopening tenant access. Rollback to an image predating direct leases
restores that image's behavior on any worker where its TC programs load.

Keep an existing [Pod webhook](../internal/webhook/registration.go) replica
available while repairing connectivity, serving certificates or trust.
The [disruption budget](https://kubernetes.io/docs/concepts/workloads/pods/disruptions/)
requires one healthy replica for voluntary evictions. Direct deletion,
scaling down and node failure can still remove both.

With zero endpoints, ordinary Pod CREATE and UPDATE requests fail closed.
To [avoid a circular dependency](https://kubernetes.io/docs/concepts/cluster-administration/admission-webhooks-good-practices/#avoid-self-mutations),
the production registration lets the trusted ReplicaSet controller
recreate the orchestrator in `misokube-system`. In the experimental
[proxy-free mode](ebpf-service-proxy.md) the trusted DaemonSet controller
can also recreate a matching NodeAgent there to restore the webhook's
Service route. These exceptions apply only to Pod CREATE. The condition
checks controller identity, owner reference, generated name, labels,
service account, host network, container configuration and absence of
tenant metadata. A copied Pod or a label alone cannot select an exception.
A custom controller username or injected sidecar can prevent recovery.
Validate your actual configuration in a lab.

Reserve this Namespace for the platform. The [native policy](../config/admission/platform.yaml)
requires [authorization](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/)
to update `misokube-platform-workloads` for covered workload writes,
except for the specified Kubernetes controllers. It also checks the
Namespace and forbids tenant identity on platform Pods. Restrict deletion,
exec, credentials and impersonation separately through RBAC. Before
depending on recovery, verify the policy, Deny binding, webhook match
condition, and two ready replicas. Older registrations can still block
their own replacements. If replicas cannot recover, restrict workload
writes and use the host's administrative recovery procedure.
Before reopening access, check both replicas and the
[registration and CA](webhook-credential-exposure.md#replace-affected-trust).
Verify allowed and denied Pod requests and review any writes during the outage.

Use the following test only in a dedicated three-worker kind lab with the
metrics API. It evicts a replica, stops both replicas, tests denied and
allowed requests and replaces the webhook CA and key. It leaves the lab
using the new serving Secret. Destroy the lab afterwards.

```bash
bash hack/e2e/kind-webhook-recovery.sh --disposable misokube-lab
```

When introducing worker readiness, roll out the RBAC, NodeAgents, leader
and webhook together. Check the Lease and both labels on every participating
worker before resuming provisioning. Review existing tenant tolerations
for the reserved key and wildcards. Recreate any Pods from experimental
builds that used the temporary policy-ready label as a required selector.
Kubelet can reject them on a slow reboot. The new selector contains the
stable tenant membership. Plan for a scheduling pause during a mixed
rollout. Reverting to an older agent also reverts its attachment and
revocation behavior.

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
CIDR, a ready CNI and its own policy heartbeat. Check tenant assignments and the surviving nodes' routes
before resuming work. A node-local storage class requires a backup or restore
plan for permanently lost vCluster volumes.

### Check direct and Service port reuse

A client can use the same local port to contact a Pod and a ClusterIP
backed by that Pod. The reply tuples must remain distinct after DNAT.
The experimental eBPF mode translates the Service source port. For
[case D5](vcluster-service-specification.md), compare the receiver's
observed port with the translated tuple in `/daemon --service-status`.

With kube-proxy on affected kernels, contacting the Service first can
cause Linux to drop the direct UDP datagram. This is a delivery failure even if both
destinations normally work in isolation.

Check for [Linux NAT fix 50d9ce9679dd](https://git.kernel.org/pub/scm/linux/kernel/git/torvalds/linux.git/commit/?id=50d9ce9679dd50df2dc51ada717fa875bc248fad)
or an equivalent vendor fix on affected kernels. Verify the behavior
with [case D5](vcluster-service-specification.md) in a disposable kind
lab on the target kernel. A version number alone cannot confirm a backport.
If the Service-first UDP probe fails, check the conntrack entries and
receiver evidence, upgrade the affected worker kernel and retest.
Keep connection tracking and the Service guard enabled.

### Check forwarding marks on each worker

The nftables guard checks below apply to the two kube-proxy modes.
With `none`, inspect the [TC programs and pinned maps](ebpf-service-proxy.md#inspect-a-node).
The eBPF Service path keeps its translation and generation in those maps.

Direct Pod TCP and UDP traverse host connection tracking after TC validates
the tenant pair. Size the host's conntrack table for direct connections as
well as Service and egress connections. Allow forwarding on the managed Pod
and VXLAN interfaces. Before upgrading, check host firewall and policy
routing rules for conflicts with the following reservations.

| Mark | Reserved bits | Purpose |
| --- | --- | --- |
| Packet | 28 (`0x10000000`) | Local VXLAN ingress TC check before nftables prerouting |
| Packet | 29 (`0x20000000`) | TC authorization for direct Pod forwarding |
| Conntrack | 16–30 | Service flow steering and generation checks |

Keep the TC program and nftables rules from the same daemon build on each
worker. The receiving worker sets bit 28 locally. Its `vxlan_ingress` chain
drops unmarked IPv4 tunnel traffic before conntrack and clears the bit on
accepted packets. An older local TC program paired with the new rules can
interrupt even established connections. Rolling back both components to an
older build removes this protection. After rollout, inspect the
`misokube_node_ingress` filter and the drop and clear rules on each worker.

```bash
sudo tc filter show dev misokube-vxlan0 ingress
sudo nft list chain ip misokube_service vxlan_ingress
```

Ordinary tunnel or TC loss triggers automatic repair. If the agent reports
a missing or changed `tc_vxlan_ifindex` map, investigate the bpffs mount
and pin lifecycle first. A new map with the same name cannot update existing
Pod programs that reference the original map. Restore the original pin or
restart the affected agent to reload those programs, then verify policy
readiness and cross-worker traffic before resuming placement.

Verify [worker readiness](#inspect-worker-policy-readiness) and cross-node
Pod and Service connectivity before resuming tenant traffic.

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
   Once the leader and agents have stopped, remove stale
   `misokube.com/policy-ready` labels, `misokube.com/policy-unavailable`
   NoSchedule taints and the platform Leases marked
   `misokube.com/policy-heartbeat=true`. These objects are created at
   runtime and can outlive a Helm uninstall while a Node remains registered.
4. On each drained node, run
   `sudo bash hack/install/cleanup-node.sh check <cluster-pod-cidr>`, then
   `sudo bash hack/install/cleanup-node.sh apply <cluster-pod-cidr>`.
   In experimental mode the command also removes the marked Service CIDR
   route, matching loopback and underlay TC filters and pinned Service
   maps. It preserves the shared `clsact` qdisc, CNI binary and durable IPAM
   directory for recovery.
   Audit any matching unlabelled masquerade rules left by earlier releases
   before removing them. Install the replacement CNI and verify networking
   before uncordoning nodes.

The kind restore rehearsal demonstrates recovery of the vCluster control-plane
datastore using an offline archive of a disposable local-path PVC. On production
storage, use the provider's tested CSI/data backup procedure and restore
workload volumes separately. Retained databases and snapshots belong to the same
tenant principal. [vCluster backup scope](https://www.vcluster.com/docs/vcluster/operate/backup-restore/backup)

## Rehearse on kind with a local registry

Run the release rehearsal from a clean Git checkout with Docker Buildx, kind,
kubectl, Helm, OpenSSL and Python 3 with PyYAML available. Pass a new artifact directory.
The [tool installer](../.github/actions/cluster-tools/action.yml) pins client
versions used by CI. The [release workflow](../.github/workflows/release-rehearsal.yml) uses a disposable
[three-worker kind cluster](../config/cluster/kind_cluster_release.yaml).
Check `sysctl fs.inotify.max_user_instances` on the Docker host. CI raises
its disposable runner's limit to at least 1024. In a shared WSL lab with
a limit of 128, containerd failed to create inotify watchers and kube-proxy
reported `too many open files` during a worker restart. Kubernetes can
report a Ready Node while its API Service is still unreachable from the
worker. Check kube-proxy logs and the containerd and kubelet journals for
watcher failures. Restore runtime and API Service connectivity before
diagnosing the agent's startup timeout. A run requiring operator repair
does not demonstrate automatic recovery. Repeat the test with sufficient
headroom on a disposable host.

```bash
mkdir -p artifacts
bash hack/e2e/kind-release.sh artifacts/release-rehearsal
MISOKUBE_KUBE_PROXY_MODE=iptables bash hack/e2e/kind-release.sh artifacts/release-iptables
MISOKUBE_KUBE_PROXY_MODE=none bash hack/e2e/kind-release.sh --services artifacts/ebpf-services
MISOKUBE_KUBE_PROXY_MODE=none bash hack/e2e/kind-release.sh --scale artifacts/ebpf-scale
MISOKUBE_KUBE_PROXY_MODE=none bash hack/e2e/kind-release.sh --recovery artifacts/ebpf-recovery
```

The script uses a disposable BuildKit builder and a Git archive of the
checked-out commit. CI passes the checksummed build archives to the same
script. Both paths record the revision, image digests, Helm package and
test evidence. The full rehearsal runs the
full vCluster acceptance suite, the three-tenant traffic matrix, held-reply
and VIP reuse checks, both worker membership scenarios and a PVC restore.
The experimental `--services` run checks two vClusters, external API
access, control-plane agent recovery and the 17 Service, DNS and direct
traffic cases. It omits worker churn, scale and storage recovery.
The [native scale and recovery jobs](ebpf-service-proxy.md#scale-and-worker-recovery)
cover traffic during Service and Pod replacement, graceful and abrupt
worker removal, and a vCluster PVC restore. The scale job uses three
vClusters by default. Choose six or ten with `MISOKUBE_SCALE_TENANTS`.
[Release evidence](service-review-findings.md)

### Rehearse a populated orchestrator upgrade

Run this separately from the clean-install suite. Use an isolated cluster
matching the release lab, the packaged chart, Helm, PyYAML, metrics, and
a disposable vCluster provisioned on that host. Preload BusyBox 1.37.0 on
the workers. Start from the current chart with the previously tested
orchestrator digest. Supply a different candidate digest from the same
lab registry. Both images must support the installed platform policies
and data formats. Destroy the cluster afterwards.

```bash
python3 hack/e2e/kind-orchestrator-rollout.py --disposable misokube-lab \
  --tenant phase-a --tenant-config "$TENANT_KUBECONFIG" \
  --chart "$MISOKUBE_HELM_CHART" --candidate "$MISOKUBE_ORCHESTRATOR_IMAGE"
```

The [driver](../hack/e2e/kind-orchestrator-rollout.py) compares the Helm
manifests and refuses changes beyond the orchestrator image before
creating test data. It retains the CRD and bootstrap resources, upgrades,
rolls back to the starting revision and reapplies the candidate. Each leg
requires simultaneous ready old and new replicas and checks pinned runtime
image IDs after drain. It repeatedly reads a tenant API marker with the
original kubeconfig, compares PVC identity and volume binding, and probes
Pod and ClusterIP traffic on a separate native tenant. It checks the
[durable allocations and VIP generation](../hack/e2e/rollout_state.py)
against live state, including a newly retired address inside its minimum
retention window. These are sampled checks. Other component downgrades,
CRD transitions and vCluster storage migrations require separate tests.

### Worker and network checks

For the extra kind worker, the test mounts the running kernel's configuration
read-only when it exists in `/boot`. If kubeadm's only reported preflight
error is the missing kernel configuration module, the test logs the failure
and retries once with `--ignore-preflight-errors=SystemVerification`.
This skips that group of kubeadm checks for the disposable worker. It still
requires registration, readiness, the CNI socket, a fresh policy heartbeat
and the traffic checks. Keep normal preflight checks on production nodes.

For an existing disposable cluster, use `make kind-release-registry` to
configure the loopback image registry. The [acceptance suite](vcluster-service-specification.md#acceptance-checks)
can run against vClusters you already provisioned with the Tenant API.

## Continuous integration

Use **CI** for validation and **Release rehearsal** for a release candidate.
Both use the same test stages. Only a manual release request on `main` can
publish to Docker Hub. Each full run tests isolation and recovery on separate
clusters for both kube-proxy modes. Two additional jobs test eBPF routing
without kube-proxy using host tenants and real vClusters. Only the nftables
isolation job stages the candidate. Publication requires all jobs to pass.

```mermaid
flowchart TD
    CI[CI] --> Scope[Select modules and suite]
    CI --> Lint[Lint]
    CI --> Vet[Vet and generated clients]
    Scope --> Security[Secrets and Go security]
    Scope --> Unit[Unit tests and coverage]
    Lint & Vet & Security & Unit --> Integration[IPAM and eBPF / Helm and installer]
    Integration -->|Deployment required| Build[Build and scan four images]
    Build -->|Smoke| Smoke[Two tenants on nftables]
    Build -->|Full| Isolation[Isolation on both kube-proxy modes]
    Build -->|Full| Recovery[Recovery on both kube-proxy modes]
    Build -->|Full| Native[eBPF routing with host tenants and vClusters]
    Isolation & Recovery & Native -->|Manual release with publish on main| Compare[Compare public tags]
    Compare -->|New images or chart| Publish[Protected publication]
    Publish -->|New chart digest| Verify[Anonymous install on clean kind]
```

| Event | Automatic and requested checks |
| --- | --- |
| Feature branch push | Gitleaks only. Open a PR or dispatch **CI** for the test pipeline. |
| Documentation-only PR or branch push | No automatic run when every change matches `docs/**` or `**/*.md`. |
| PR limited to Go test sources or offline Python tests, optionally with docs | Stops after integration. |
| Other PR, merge queue or push to `main` | Build and smoke. PRs changing BPF programs, native Service hooks or policy compilation, suite selection, image transfer, release or lifecycle drivers run the full suite. |
| Manual **CI** or **Release rehearsal** | Build and full suite. Publication is off by default. |

[Suite selection](../hack/ci/select-suite.sh) uses both sides of PR renames.
A PR confined to one module that does not trigger the full suite runs that module's Go race
and security jobs. Shared or unknown paths, merged revisions and manual runs
check both modules. Vet, lint, secret detection, offline script tests and
integration cover the whole repository. New PR revisions supersede older
runs for the same PR. Releases serialize per ref.

| Workflow | Responsibility |
| --- | --- |
| [CI](../.github/workflows/ci.yml) | Select the jobs, enforce dependencies and cancel superseded PR runs. |
| [Lint](../.github/workflows/lint.yml) | Go formatting, Staticcheck, actionlint, Bash, ShellCheck, Python, Ruff, YAML, eBPF C and Dockerfiles. |
| [Go verification](../.github/workflows/vet.yml) | Vet, module verification, tidy checks and Kubernetes client regeneration. |
| [Security](../.github/workflows/security.yml) | Gitleaks checks ignored paths, the source tree and introduced commits on Git events. Run govulncheck and Gosec by module. |
| [Unit](../.github/workflows/unit.yml) | Race tests, per-function coverage reports and offline installer, release and test harness checks. |
| [Integration](../.github/workflows/integration.yml) | IPAM persistence and live eBPF in one job. Helm lint, installer parity and release bundle integrity in another. |
| [Build](../.github/workflows/build.yml) | Build all four Linux amd64 images once and scan the exported archives with Trivy. |
| [End to end](../.github/workflows/e2e.yml) | Verify the build inputs and run smoke or the full kube-proxy and eBPF test suites. |
| [Release rehearsal](../.github/workflows/release-rehearsal.yml) | Request full CI and optionally promote a passing revision. |
| [Publish](../.github/workflows/publish.yml) | Compare tested image IDs, publish missing images and optionally publish the pinned OCI chart. |
| [Verify release](../.github/workflows/verify-release.yml) | Install the public digest without publisher credentials and check live networking and admission. |

Gitleaks findings and failed scanner execution block CI. Existing dependency
and code findings need triage. Reachable Go advisories, high-confidence
high-severity Gosec findings and high or critical Trivy findings generate
warnings. A green run can include these warnings. Review the security and
build logs before publishing. Coverage is reported per module without a
minimum threshold.

The unit suite excludes tests named `TestIntegration*`. CI runs the
kernel integration tests separately with `bash hack/e2e/test-ebpf.sh`.
The runner lists the compiled tests without privileges, checks that each
ran once and rejects skipped tests and subtests.
These cover local and remote Pod lifecycle, restart recovery, replacement
at full endpoint capacity, TC attachments, shared map identity and redirect
pin loss. The peer test also reconciles a frozen, full identity map to
detect redundant writes. Run trusted code on a disposable
Linux amd64 Docker host.
Test containers have isolated networking, a read-only root and the
`NET_ADMIN`, `BPF` and `PERFMON` capabilities. The Service-aware packet
tests and [socket delivery checks](service-review-findings.md#independent-receiver-check)
run together. When `nf_conntrack` is a loaded module, that group receives
`SYS_ADMIN` for kernel module BTF enumeration. The Service hook recovery
test also uses `SYS_ADMIN` to reopen TC programs by kernel ID. The
[proxy-free socket test](ebpf-service-proxy.md#verification-and-recovery)
uses it to create private Pod network namespaces. Map integration tests
use a private BPF filesystem.
The test script compiles with `misokube_test_bpffs` to mount the private
filesystem at `/run/test-bpffs` on runners that restrict writes under `/sys`.
Regular builds and the live kind test use the node path `/sys/fs/bpf`.

Run `bash hack/e2e/test-ebpf.sh --direct-policy` separately to check
concurrent identity renewal. This mode requires `SYS_ADMIN` to reopen
inner maps by ID and uses its own private BPF filesystem.

The smoke suite pushes the loaded images to a loopback registry and exercises
the automatic chart with `helm install` and `helm test` on a fresh three-worker
cluster. It checks admission,
provisions two vClusters through the Tenant API and runs S1, S2, S3, S5,
S6 and D1. These cover local and remote ClusterIPs, direct Pod traffic and
tenant DNS. Cross-tenant TCP and UDP probes check both the client response
and backend delivery, with successful same-tenant probes before and after.
DNS probes separately check resolution and lack of cross-tenant replies.

To reproduce the checks, use a clean commit and the tools listed above.
The offline script and chart checks require PyYAML 6.0.2.
The lint workflow lists tool versions. Use new output directories.

```bash
mkdir -p artifacts
make fmt-check lint lint-scripts lint-bpf lint-dockerfiles
make verify-modules vet unit
go test -race -count=1 -run '^TestIntegration' ./internal/nodeipam
bash hack/e2e/test-ebpf.sh
make kind-node-image
bash hack/e2e/test-service-proxy.sh
bash hack/install/test-chart.sh artifacts/checked-chart
python3 -B hack/install/check-release-bundle.py artifacts/checked-chart/misokube-*.tgz
bash hack/e2e/kind-release.sh --smoke artifacts/ci-smoke
```

For an additional disruptive test, start with a dedicated, already installed
three-worker kind cluster named `misokube-...`. Run the following separately
from the smoke suite. Substitute the kind cluster name for `misokube-lab`.
The script loads a fresh kubeconfig from kind. It creates a temporary Tenant
and workloads, exercises GC against the worker's sandbox inventory, removes
one peer route and verifies its repair with the original TC program. It
then removes the second worker's TC filter and VXLAN interface separately, restarts
its NodeAgent and tests Tenant teardown and recreation. It checks STATUS and
DEL during repair, routing epochs, Lease renewal and cross-worker Pod and
Service responses. Discard the lab after testing.

```bash
bash hack/e2e/kind-hardening.sh --disposable misokube-lab
```

The `misokube-helm-<sha>` artifact contains the chart, revision and checksums.
Smoke evidence is in `misokube-smoke-<sha>`. Full runs produce
`misokube-nftables-isolation-<sha>` and `misokube-nftables-recovery-<sha>`.
The iptables jobs retain `misokube-isolation-<sha>` and
`misokube-recovery-<sha>`. The proxy-free Helm jobs produce
`misokube-ebpf-services-<sha>`, `misokube-ebpf-scale-<sha>` and
`misokube-ebpf-recovery-<sha>`. Select `extended_scale` in a manual **CI**
run to add `misokube-ebpf-scale-6-<sha>` and `misokube-ebpf-scale-10-<sha>`.
Each records the selected mode in `proxy-mode`
and sanitized HTTPS access results in `nodeport.jsonl`. For the kube-proxy
jobs use `--isolation` or `--recovery` in place of `--smoke`. Omitting the
flag runs both groups sequentially in one disposable cluster. Use
`MISOKUBE_KUBE_PROXY_MODE=none` with `--services` for the eBPF Helm job.
Use trusted runs and check `source-commit` and `sha256sum --check SHA256SUMS`
before using a chart with your own pinned images. The chart artifact contains
no published image references. For public deployments, download the matching
[release bundle](#install-a-published-build). CI needs no deployment secrets.

## Public Docker Hub releases

The project owner publishes official Linux amd64 images to
`docker.io/jovik31/misokube`. Cluster operators can pull them anonymously.
Use the four digests and Helm chart from the same release bundle.
The daemon includes the eBPF programs, the CNI image supplies the host
binary, the orchestrator handles assignment and admission, and the Tenant
API image includes the pinned vCluster chart.

### Install a published build

1. Open the project's [Release rehearsal runs](https://github.com/jovik31/misokube/actions/workflows/release-rehearsal.yml).
   Choose a successful publication on `main` for the intended revision.
   Copy `MISOKUBE_RELEASE_SHA256` from the **Publish new images and verify
   the complete release** job summary for that attempt. It is the SHA-256
   of `SHA256SUMS`, expressed as 64 lowercase hex characters.
2. Download `misokube-public-<git-sha>-<attempt>` from the same attempt and
   extract it into a fresh directory. Keep `source-commit`, `images.json`,
   `images-values.json`, `SHA256SUMS` and the chart together. A rehearsal
   alone produces no new public bundle. An image-only request also skips
   publication when all four images already exist. A versioned chart
   release can reuse all four images.
3. Set both variables below, replacing the example pin with the value
   copied from GitHub. Compare the printed commit with the trusted run
   revision. Stop on any mismatch.

```bash
export MISOKUBE_RELEASE_SHA256='<paste the 64 hex characters from the publish job>'
export MISOKUBE_IMAGES_FILE=/secure/release/images.json
(
  cd /secure/release &&
  printf '%s  SHA256SUMS\n' "$MISOKUBE_RELEASE_SHA256" | sha256sum --check - &&
  sha256sum --check SHA256SUMS &&
  cat source-commit
)
```

The trust anchor is the protected job summary. Computing the pin from
the download itself would also accept a substituted bundle. This procedure
relies on trusted GitHub access, release automation and installer source.
It provides no signed build attestation.

Use the matching checkout or source archive and keep both exports for
[direct installation](#select-the-build-and-host-settings)
or [Helm](#install-with-helm).
The wrappers recheck the pin, file hashes, image references and revision
against the packaged chart before writing resources. A Git checkout must
match the recorded commit. With an archive the installer compares the
packaged script hashes and bootstrap files without relying on Git history.
If the package lacks this metadata, obtain a compatible bundle and installer.
The direct installer reads the chart manifests without requiring Helm.
All paths still need TLS and a Tenant API token.

To check the four references from the bundle directory on a machine with Docker,
run the following command. The cluster nodes must also have registry access.

```bash
python3 - <<'PY'
import json
import subprocess
from pathlib import Path

images = json.loads(Path("images-values.json").read_text())["images"]
for name in ("daemon", "orchestrator", "cni", "tenantAPI"):
    subprocess.run(["docker", "pull", "--platform", "linux/amd64", images[name]], check=True)
PY
```
