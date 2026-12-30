# Install MisoKube with Helm

## Quick start for the automatic chart

Start with a **fresh IPv4 cluster waiting for its first CNI**. You need a labeled control plane, two Linux amd64 workers and kernel BTF. The standard modes use nftables or iptables kube-proxy. The older public `0.2.0-rc.2` example requires iptables. Review the host requirements in step 1 before installing. The platform namespace must allow privileged workloads. On a restrictive host, have an administrator prepare that namespace first. The chart never relaxes a host security policy.

Use a published OCI chart with automatic setup. It includes the four image digests. You need Helm and a host administrator kubeconfig. The commands below use kubectl to find your cluster settings. You can also get the same information from your cluster administrator.

### Find your cluster settings

Select the **host cluster** context and the exact chart version from the release notice. The example uses the public lab candidate. Check the names under `network` in the output.

```bash
kubectl config get-contexts -o name
HOST='my-host'
VERSION='0.2.0-rc.2'
helm show values oci://registry-1.docker.io/jovik31/misokube --version "$VERSION"
```

| Setting | Earlier name | What to enter |
| --- | --- | --- |
| `clusterPodCIDR` | `podCIDR` | The IPv4 range for Pods across the entire host cluster |
| `kubernetesAPIIPv4` | `hostAPIIPv4` | The host Kubernetes API address used by setup and vCluster syncers |
| `tenantKubeconfigHost` | `vclusterExternalHost` | The DNS name or IPv4 address tenant users connect to |

**1. Find the cluster Pod range.** Read `clusterCIDR` from kube-proxy.
For an experimental source build on a fresh host without kube-proxy,
use the cluster creation settings for this range and skip the ConfigMap
checks. See the proxy mode section below.

```bash
kubectl --context "$HOST" -n kube-system get configmap kube-proxy \
  -o 'jsonpath={.data.config\.conf}' | grep '^clusterCIDR:'
```

For `clusterCIDR: 10.244.0.0/16`, use `10.244.0.0/16`. If empty, check the cluster provisioning settings. On kubeadm clusters, look up `networking.podSubnet` with the command below. A node's `spec.podCIDR` is only its own allocation. The Service CIDR is a separate address range.

```bash
kubectl --context "$HOST" -n kube-system get configmap kubeadm-config \
  -o 'jsonpath={.data.ClusterConfiguration}' | grep '^[[:space:]]*podSubnet:'
```

**2. Find the host API address.** List the backends of the host cluster's `kubernetes` Service.

```bash
kubectl --context "$HOST" -n default get endpointslices \
  -l kubernetes.io/service-name=kubernetes \
  -o 'custom-columns=TYPE:.addressType,ADDRESSES:.endpoints[*].addresses[*],PORTS:.ports[*].port'
```

Use an IPv4 address reachable from the setup Pod and the workers on TCP 6443. For multiple control planes, prefer a stable API load-balancer IPv4 address covered by the API server certificate. Avoid the Service ClusterIP and loopback addresses from a local kubeconfig. Enter the IP alone, without `https://` or `:6443`.

**3. Choose the address for tenant clients.** List candidate node addresses.

```bash
kubectl --context "$HOST" get nodes -o wide
```

Pick a stable address that tenant machines can reach on the vCluster HTTPS NodePorts. An `INTERNAL-IP` can work over a private network or VPN. A DNS name such as `tenants.example.org` can point to a node or a load balancer forwarding those ports. Confirm routing and firewall access from the tenant network. Kubernetes cannot infer this from the node list alone.

MisoKube puts this host in the vCluster certificate and tenant kubeconfig. If Kubernetes allocates port `31202`, the resulting server URL is `https://tenants.example.org:31202`. Enter only `tenants.example.org`. This setting is for tenant access to their own Kubernetes APIs. The provisioning API on port 8080 is separate.

### Install with site.yaml

Save **one** of the following blocks in `site.yaml` and replace all three example values. Use the names from `helm show values` for the chart you selected.

**For `0.2.0-rc.2` and charts listing `clusterPodCIDR`**

```yaml
network:
  clusterPodCIDR: "10.244.0.0/16"
  kubernetesAPIIPv4: "192.0.2.10"
  tenantKubeconfigHost: "tenants.example.org"
```

<details>
<summary>Original keys for 0.2.0-rc.1</summary>

```yaml
network:
  podCIDR: "10.244.0.0/16"
  hostAPIIPv4: "192.0.2.10"
  vclusterExternalHost: "tenants.example.org"
```

</details>

Charts listing `clusterPodCIDR` also accept the original site file. Supply one name per setting. Conflicting values stop installation. Keep your site file for upgrades.

```bash
helm install misokube oci://registry-1.docker.io/jovik31/misokube \
  --version "$VERSION" --kube-context "$HOST" -n misokube-system \
  --create-namespace -f site.yaml --wait --timeout 5m
helm test misokube --kube-context "$HOST" -n misokube-system --logs
```

For a verified local OCI package, replace the OCI reference and version with the path to the `.tgz`. For a standalone release bundle, also pass `-f images-values.json` last. Helm installs the CRD and default Tenant. A temporary host-networked setup Pod checks the node and network settings and creates credentials. An upgrade reuses them. Never put tokens or private keys in the site file.

The read-only Helm test checks worker health, running image IDs including the CNI installer, and webhook configuration. Before onboarding, verify metrics and storage and run the cross-worker checks in steps 5–7. Use the context and shell functions from step 1. See step 4 for inspection commands.

If setup fails, inspect the retained hook before retrying. A new attempt can replace it.

```bash
kubectl --context "$HOST" -n misokube-system get pods -o wide
kubectl --context "$HOST" -n misokube-system logs misokube-helm-setup
```

If setup succeeded, Helm removes that hook. For rollout problems, inspect the affected Pod's events and the `install-cni-plugin` init container on a failing daemon Pod. See the [operator guide](https://github.com/jovik31/misokube/blob/main/docs/operations.md) for diagnostics and tenant provisioning.

**Credential lifecycle.** In `misokube-system`, protect the immutable `misokube-serving-ca` signing Secret and `tenant-api-auth` operator token. The elected orchestrator checks the 90-day server certificates at startup and every six hours and renews them with 30 days remaining. Both services reload projected key pairs. Plan a separate CA trust rotation before the ten-year issuer expires. Back up these Secrets securely. Removing them, switching bootstrap modes or blindly reinstalling can interrupt admission. An incomplete first install requires inspection of the retained objects.

## Manual reference for externally managed installations

Use steps 1–4 in full only when the operator owns bootstrap and certificate renewal. Keep `bootstrap: external` on all upgrades of installations that used the manual bootstrap process. Automatic installations skip manual Secret creation.

> **Stop if the cluster already has a primary CNI.** Installing MisoKube changes node networking and cluster-wide Pod admission. Use a separate migration or upgrade plan for an existing installation. Keep a working host console and an approved recovery plan.

### What the operator needs

| Item | What to have ready |
| --- | --- |
| Release | A complete MisoKube release bundle and a separately authenticated SHA-256 pin for its checksum file. |
| Admin computer | Linux with Bash, Helm, kubectl, OpenSSL, GNU tar, sha256sum and standard shell utilities. Commands use Helm 4.3.1 syntax. |
| Access | A host administrator kubeconfig, node inspection access and permission to install privileged node software, RBAC, CRDs and admission policies. |
| Credentials | Two TLS server certificates, their private keys and issuer CA certificates. You can generate the operator token in step 3. |

Work from your admin computer. The release contains all manifests. You can use it without repository access, build tools or a Docker client. Workers pull four images by digest.

### What goes where

| Scope | Installed resources |
| --- | --- |
| Cluster | Tenant CRD, default Tenant, permissions and admission rules. |
| Each Linux node | The DaemonSet installs the CNI binary and configuration, then runs the NodeAgent. It manages eBPF, VXLAN and nftables. |
| Platform namespace | Two orchestrator replicas run admission and worker assignment. A separate Tenant API Deployment provisions virtual clusters. |

**The host platform is installed once.** Provision customer vClusters separately after the host passes the checks.

## 1. Check the host cluster

Open a dedicated Bash session. Use this shell throughout. The error settings end it on failure. Replace example values before use. If a command fails, stop and inspect the error. The first two steps leave the cluster unchanged.

```bash
set -euo pipefail
umask 077
export KUBECONFIG="$HOME/.kube/config"
kubectl config get-contexts
```

Choose the **host** context. Check the API address and node list against your inventory.

```bash
HOST='my-host'
NS=misokube-system
hostctl() { kubectl --context "$HOST" "$@"; }
hostctl cluster-info
hostctl get nodes -o wide
hostctl get nodes -o custom-columns=NODE:.metadata.name,POD_RANGE:.spec.podCIDR
hostctl get servicecidr kubernetes -o yaml
hostctl -n kube-system get configmap kube-proxy -o yaml
hostctl get ns
hostctl api-resources --api-group=admissionregistration.k8s.io
hostctl get crd tenants.misokube.com --ignore-not-found
```

### Conditions for a first install

- Confirm a labeled control plane and at least two Linux amd64 workers. Nodes may show `NotReady` while waiting for the first CNI. Investigate other causes first. Stop if MisoKube resources already exist.
- Each node needs one distinct IPv4 Pod range within the cluster Pod CIDR. Keep the IPv4 Service CIDR separate. Confirm the selected proxy mode, ServiceCIDR and ValidatingAdmissionPolicy support.
- On each node check `x86_64`, readable `/sys/kernel/btf/vmlinux`, eBPF and TC support, VXLAN, IP forwarding and `/opt/cni/bin`. With kube-proxy, also check nftables and iptables. Check `/etc/cni/net.d` for a competing network. Preserve existing configuration.
- Allow UDP 4789 only between trusted nodes. Check tunnel MTU, API access on TCP 6443, host ports 8443 for the webhook and 8080 for the Tenant API. Restrict virtual API NodePorts to authorized clients.
- Reserve packet mark bit 29 for direct Pod forwarding. With kube-proxy, also reserve packet mark bit 28 and conntrack mark bits 16–30. Verify registry reachability and synchronized clocks. Confirm effective Baseline or Restricted Pod Security for tenant workloads.

**Proxy mode.** Prefer native nftables for new Kubernetes 1.36.4 hosts.
Check the chosen package with `helm show values`. When it lists
`network.kubeProxyMode: auto`, you can omit the setting in `site.yaml`.
Automatic setup, upgrades and `helm test` accept either nftables or iptables
in the host kube-proxy ConfigMap. Set `network.kubeProxyMode` to `iptables`
or `nftables` to require an exact match. The chart leaves kube-proxy unchanged.
Use the worker's primary IPv4 or a load balancer that reaches the HTTPS
NodePort. Verify routing and firewall access from the tenant network.

**Experimental source builds** can set `network.kubeProxyMode: "none"`
on a fresh host created without kube-proxy. Use matching daemon and
orchestrator images. MisoKube uses TC eBPF for Service routing and
IPv4 Pod masquerading. Set `network.clusterPodCIDR` to the entire cluster
Pod range.
Supply a directly reachable Kubernetes API
IPv4 address on TCP 6443. The bootstrap check rejects a kube-proxy
DaemonSet or labeled Pods. This mode has limited Service coverage and
has not been qualified for production.

> **Plan for add-ons.** Only `default`, `kube-system`, `kube-public`, `kube-node-lease` and `misokube-system` receive the infrastructure tenant automatically. Review storage, metrics and monitoring placements before rollout. The stock `local-path-storage` namespace has no automatic exemption.

## 2. Verify and preview the release

### If you received an OCI chart digest

Use the **chart manifest digest** from the distributor's authenticated release notice. Work in a new directory. This path applies only to OCI releases that include the four image pins.

```bash
mkdir -m 700 "$HOME/misokube-oci"
cd "$HOME/misokube-oci"
DIGEST='sha256:replace-with-the-64-lowercase-hex-digits'
[[ "$DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]]
helm pull "oci://registry-1.docker.io/jovik31/misokube@$DIGEST"
charts=(./*.tgz)
[[ ${#charts[@]} == 1 && -f "${charts[0]}" ]]
CHART="${charts[0]}"
helm show values "$CHART"
values=(-f site.yaml)
```

Continue at **Prepare site.yaml** below. Skip the standalone bundle checks. The chart digest identifies the whole OCI artifact, including image defaults.

### If you received a standalone release bundle

Ask the distributor for the complete public release unpacked into a fresh private directory. Obtain the expected SHA-256 of `SHA256SUMS` independently through an authenticated channel. The pin must refer to the same release. A hash calculated from the download alone cannot establish trust.

```bash
cd "$HOME/misokube-release"
PIN='replace-with-the-64-lowercase-hex-digits'
[[ "$PIN" =~ ^[0-9a-f]{64}$ ]]
printf '%s  SHA256SUMS\n' "$PIN" | sha256sum --check -
sha256sum --check --strict SHA256SUMS
cat SHA256SUMS
cat source-commit
```

Expect four successful file checks covering `source-commit`, `images.json`, `images-values.json` and exactly one `misokube-*.tgz`. Match the revision to the release notice. Stop on any missing, extra or mismatched file. Keep all files together. Use `helm show readme "$CHART"` after setting `CHART` below to read the instructions packaged with that release.

```bash
charts=(./misokube-*.tgz)
[[ ${#charts[@]} == 1 && -f "${charts[0]}" ]]
CHART="${charts[0]}"
cat images-values.json
values=(-f site.yaml -f images-values.json)
```

### Prepare site.yaml

Verify four distinct `@sha256` image references for daemon, CNI, orchestrator and Tenant API. Check the three archive paths in step 3. [Find your cluster settings](#find-your-cluster-settings) and save the matching `site.yaml` in your working directory before rendering.

```bash
tar -tzf "$CHART"
values+=(--set-string bootstrap=external)
helm template misokube "$CHART" -n "$NS" --include-crds \
  "${values[@]}" > rendered.yaml
```

**Review the preview.** Use the cluster-wide Pod range, the host API IP reachable by syncers on TCP 6443 and a node IP or DNS name reachable by tenant clients on HTTPS NodePorts. Inspect image pins, host mounts, permissions and admission scope in `rendered.yaml`. Leave image values last. The preview is for inspection only.

## 3. Bootstrap and provision credentials

This is the first step that writes to the cluster. Reconfirm the context. Create the platform Namespace, Tenant definition and default Tenant from the verified archive. The operator owns these resources outside Helm.

```bash
hostctl cluster-info
tar -xOzf "$CHART" misokube/files/namespace.yaml | hostctl create -f -
tar -xOzf "$CHART" misokube/crds/misokube.com_tenants.yaml \
  | hostctl create -f -
hostctl wait crd/tenants.misokube.com \
  --for=condition=Established --timeout=90s
tar -xOzf "$CHART" misokube/files/default-tenant.yaml \
  | hostctl create -f -
```

### Request the two server certificates

Use your certificate authority. Each leaf certificate needs the [service DNS name](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/#service-reference) below as a subject alternative name and server authentication usage. Store the PEM files in the indicated directories. Use a matching unencrypted server key readable only by the operator. Keep CA signing keys with the issuer.

| Directory | Required DNS name and files |
| --- | --- |
| `/secure/webhook/` | `misokube-webhook.misokube-system.svc` • `ca.crt`, `tls.crt`, `tls.key` |
| `/secure/tenant-api/` | `tenant-api.misokube-system.svc` • `ca.crt`, `tls.crt`, `tls.key`, `token` |

Supply a random bearer token without a trailing newline or let the commands generate one in the protected directory. Retain it for the provisioning administrator. Restrict platform access and enable [Kubernetes Secret encryption at rest](https://kubernetes.io/docs/concepts/configuration/secret/#information-security-for-secrets).

```bash
W=/secure/webhook
T=/secure/tenant-api
if [[ ! -e "$T/token" ]]; then
  (set -C; openssl rand -hex 32 | tr -d '\n' > "$T/token")
fi
test -s "$T/token"
[[ $(wc -l < "$T/token") -eq 0 ]]
hostctl -n "$NS" create secret generic misokube-webhook-tls \
  --from-file=ca.crt="$W/ca.crt" --from-file=tls.crt="$W/tls.crt" \
  --from-file=tls.key="$W/tls.key"
hostctl -n "$NS" create secret tls tenant-api-tls \
  --cert="$T/tls.crt" --key="$T/tls.key"
hostctl -n "$NS" create secret generic tenant-api-auth \
  --from-file=token="$T/token"
```

Keep tokens and keys out of Helm values. Record certificate renewal dates and retain the Tenant API CA certificate for clients.

## 4. Install and inspect the rollout

Install the single host release. The Namespace already exists and the Tenant CRD is established. Use the same values and chart you reviewed. The CNI installer runs in the host-networked DaemonSet before ordinary Pod networking is available.

```bash
helm install misokube "$CHART" --kube-context "$HOST" \
  -n "$NS" --skip-crds --wait --timeout 5m "${values[@]}"
helm status misokube --kube-context "$HOST" -n "$NS"
hostctl -n "$NS" get ds,deploy,pods -o wide
hostctl get nodes -L misokube.com/vtep-ready,misokube.com/policy-ready
hostctl get nodes -o custom-columns=NODE:.metadata.name,TAINTS:.spec.taints
hostctl -n kube-system rollout status deploy/coredns --timeout=2m
hostctl get mutatingwebhookconfiguration misokube-pod-admission -o yaml
```

### Expected results

| Check | Required result |
| --- | --- |
| Host release | Helm reports `deployed`. Every expected node has a Ready `daemon` Pod. Both orchestrators and the Tenant API are available. |
| Workers | At least two workers are Ready with both MisoKube labels `true` and no `misokube.com/policy-unavailable` taint. |
| Admission | One `pods.misokube.com` webhook covers Pod CREATE and UPDATE across namespaces, with `failurePolicy: Fail` and a populated CA bundle. |

Inspect the runtime image IDs, including the completed CNI init container. Match the SHA-256 digests to the four verified references from step 2. Treat any missing digest, nonzero installer exit code or unexpected image as unresolved.

```bash
hostctl -n "$NS" get pods -o custom-columns=\
'POD:.metadata.name,IMAGE:.status.containerStatuses[*].imageID'
hostctl -n "$NS" get pods -l app=daemon -o custom-columns=\
'NODE:.spec.nodeName,CNI:.status.initContainerStatuses[*].imageID'
hostctl -n "$NS" get pods -l app=daemon -o custom-columns=\
'POD:.metadata.name,EXIT:.status.initContainerStatuses[*].state.terminated.exitCode'
hostctl top nodes
hostctl get storageclass
```

Node metrics must work for assignment. Prepare one working default StorageClass for vCluster claims. If add-ons required networking before they could start, complete their setup now and repeat the checks.

## 5. Prepare a temporary tenant

Run this test before onboarding customers. It uses a host-native Tenant with two assigned workers, a dedicated namespace and a disposable HTTP Service. It requires the public `busybox:1.37.0` image or a trusted mirror.

```bash
PROBE="mk-check-$(openssl rand -hex 5)"
printf 'Keep this test name for cleanup: %s\n' "$PROBE"
hostctl create -f - <<YAML
apiVersion: misokube.com/v1
kind: Tenant
metadata:
  name: $PROBE
spec:
  zones: 2
YAML
hostctl wait "tenant/$PROBE" --for=condition=Assigned --timeout=2m
hostctl create -f - <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: $PROBE
  labels:
    misokube.com/managed: "true"
    misokube.com/tenant: "$PROBE"
    pod-security.kubernetes.io/enforce: baseline
YAML
probe_ctl() { hostctl -n "$PROBE" "$@"; }
hostctl get "tenant/$PROBE" -o yaml
```

### Check that Pod admission enforces the binding

The following request deliberately supplies a tenant label on a Pod. The webhook should derive the identity exclusively from the namespace binding. The server-side dry run leaves no Pod behind.

```bash
if result=$(probe_ctl run identity-check --image=busybox:1.37.0 \
  --labels="misokube.com/tenant=$PROBE" --dry-run=server 2>&1)
then
  echo 'Unexpected admission. Stop and investigate.'
  exit 1
fi
printf '%s\n' "$result"
[[ "$result" == *pods.misokube.com*"denied the request"*"supplied tenant"* ]]
```

> **Require a specific denial.** A timeout, authentication failure or unreachable webhook cannot establish a successful policy check. If a check fails, keep the test name and follow step 7.

## 6. Prove cross-worker delivery

Read the two assigned node names. Pin the server and client using each node's hostname label, leaving Kubernetes to schedule the Pods. Run these commands in the same shell as step 5.

```bash
nodes=$(hostctl get "tenant/$PROBE" \
  -o jsonpath='{.status.assignedNodes[*]}')
read -r first second extra <<< "$nodes"
[[ -n "$first" && -n "$second" && "$first" != "$second" && -z "$extra" ]]
start_probe() {
  local name=$1 node=$2 label
  shift 2
  label=$(hostctl get node "$node" \
    -o jsonpath='{.metadata.labels.kubernetes\.io/hostname}')
  [[ -n "$label" ]]
  probe_ctl run "$name" --image=busybox:1.37.0 --restart=Never \
    --labels="app=$name" --command \
    --overrides="{\"spec\":{\"automountServiceAccountToken\":false,\
\"nodeSelector\":{\"kubernetes.io/hostname\":\"$label\"}}}" -- "$@"
}
start_probe echo "$first" sh -ec \
  'echo ready > /tmp/index.html && exec httpd -f -p 8080 -h /tmp'
start_probe client "$second" sleep 900
probe_ctl create service clusterip echo --tcp=8080:8080
probe_ctl wait pod/echo pod/client --for=condition=Ready --timeout=2m
probe_ctl get pods -o wide
[[ $(probe_ctl get pod echo -o jsonpath='{.spec.nodeName}') == "$first" ]]
[[ $(probe_ctl get pod client -o jsonpath='{.spec.nodeName}') == "$second" ]]
```

### Exercise three paths

After the endpoint is ready, check the response body from each address. If Service programming is still converging, inspect `probe_ctl get endpointslice` and retry the block before the client exits.

```bash
pod_ip=$(probe_ctl get pod echo -o jsonpath='{.status.podIP}')
vip=$(probe_ctl get svc echo -o jsonpath='{.spec.clusterIP}')
for addr in "$pod_ip" "$vip" echo
do
  body=$(probe_ctl exec client -- wget -qO- -T 5 "http://$addr:8080")
  [[ "$body" == ready ]]
  printf 'PASS  %s\n' "$addr"
done
```

Expect three PASS lines in order for the Pod IP, ClusterIP and Service DNS name. A healthy Helm release alone cannot establish this result.

## 7. Clean up and hand over

Delete only the test resources created in step 5. In a new shell, repeat the connection setup in step 1 and set `PROBE` to the exact recorded name. Verify ownership before deleting anything. Never use a customer namespace for this test.

```bash
[[ "$PROBE" =~ ^mk-check-[0-9a-f]{10}$ ]]
hostctl get "namespace/$PROBE" "tenant/$PROBE" -o name
hostctl delete "namespace/$PROBE" --timeout=2m
hostctl delete "tenant/$PROBE" --timeout=1m
```

### If a check fails

| Symptom | First action |
| --- | --- |
| Checksum or file mismatch | Stop before extraction. Request a fresh package and a separately verified pin from the distributor. |
| Automatic setup fails | Read `kubectl --context "$HOST" -n misokube-system logs misokube-helm-setup`. Check the API address, Pod CIDR, existing credentials and CNI state. The CRD and namespace can exist even after preflight fails. |
| Helm test gets a refused connection to port 6443 after a restart | Compare `network.kubernetesAPIIPv4` in the installed values with the [host API endpoints](#find-your-cluster-settings). A former control-plane IP can now belong to a worker. Verify the address against the API certificate, correct the site file and apply the same chart version with the existing settings. Rerun the Helm test and verify any existing vCluster syncers separately. |
| Tenant remains unassigned | Check `kubectl --context "$HOST" top nodes` and worker eligibility. The Helm test can pass before node metrics are available. |
| CNI installer fails | Check its logs, existing CNI configurations, mounted host paths, kernel BTF and image pull events. |
| Worker stays ineligible | Check agent logs, API reachability, clocks and policy Leases. Keep readiness labels and taints under controller management. |
| Admission timeout | Verify the webhook CA, certificate DNS name, Service endpoints and API server reachability to the backend on TCP 8443. |
| Pod IP fails | Check placement, both worker labels, VXLAN connectivity, MTU and forwarding rules. |
| Only Service or DNS fails | Inspect the ready EndpointSlice and the active kube-proxy rules. If the VIP works, check CoreDNS and the client resolver. |

```bash
hostctl -n "$NS" get events --sort-by=.lastTimestamp
hostctl -n "$NS" get leases
hostctl -n "$NS" logs -l app=daemon -c install-cni-plugin --tail=30
hostctl -n "$NS" logs -l app=daemon -c daemon --tail=30 --prefix
```

A failed installation can leave partial state. Preserve the release, credentials and bootstrap objects. Collect the error and inspect `helm status` before recovery. Blindly removing the CNI, webhook or Tenant CRD can disrupt the cluster.

> **Acceptance boundary.** Record the release pin, context, node versions and probe results. These checks cover installation, one admission denial and same-tenant TCP traffic. Before sharing workers, verify cross-tenant denial, vCluster access, storage recovery and direct plus Service UDP port reuse on the target kernels. Give each tenant only its own kubeconfig.
