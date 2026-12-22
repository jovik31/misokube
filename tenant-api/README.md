# MisoKube Tenant API

The Tenant API provisions one vCluster in its registered host Namespace. A
host administrator enrolls the Namespace first. On `POST /tenant`, the
API creates or updates the MisoKube Tenant, waits for worker assignment and
installs the bundled vCluster chart. The response includes the virtual API
endpoint and its kubeconfig. The Helm release name is limited to 53 characters.

A request tracks the Namespace UID, Tenant UID, generation and requested
worker count. Provisioning needs a live registration and `Assigned=True`
for that generation. The API rechecks them before and after the Helm write,
while waiting for readiness and around the kubeconfig read. A changed target
returns HTTP 409 and withholds credentials. The Kubernetes reads and Helm
writes are separate operations. If a change overlaps an install, inspect the
Namespace and Tenant UIDs, Helm history, workloads and retained volume before
retrying. Never uninstall a replacement release by its old name alone.

New assignments require workers with current policy. An existing assignment
can survive an API outage while new Pods wait for an eligible worker. Check
[worker policy readiness](../docs/production-install.md#inspect-worker-policy-readiness)
when provisioning stalls.

Kubernetes allocates the virtual API's HTTPS NodePort. The provisioner
preserves the port on upgrade. Before returning it, the API verifies that the
HTTPS EndpointSlice belongs to the API Service and points to a ready Pod
owned by the expected StatefulSet. Clients may need a short retry while
kube-proxy programs the NodePort.
[Readiness checks](tenant-api/k8s/vcluster.go) ·
[vCluster Service and DNS policy](../docs/vcluster-service-specification.md#service-endpoint-identity)

The standard image bundles vCluster 0.37.8. Each new vCluster uses a
StatefulSet with a retained PVC, so the host needs a default StorageClass.
The API returns HTTP 409 for an unsupported upgrade or downgrade. Export
and migrate Deployment-backed vClusters before using this provisioning path.
Keep the existing Pod and its data until the export completes.
[Version guard and recovery](../docs/production-install.md#upgrade-and-recover)

## Host enrollment and admission

The Tenant's `metadata.name` identifies the tenant and `spec.zones` requests
its worker count. Enrollment binds the host Namespace to that name with the
labels `misokube.com/managed: "true"` and `misokube.com/tenant: NAME`. For a
vCluster, the `misokube.com/vcluster` annotation must also match the name.
Enrollment enforces Baseline Pod Security and preserves an existing Restricted
policy. The API can read Namespaces and manage Tenant records cluster-wide.
Enrollment delegates Helm and syncer permissions within the bound Namespace.
[Tenant API roles](tenant-api/deploy/rbac.yaml)

Pod admission reads the Namespace binding to set the
`misokube.com/tenant.NAME=true` node selector. It rejects Pods that supply
`misokube.com/tenant` or `misokube.io/tenant` as a label or annotation.
Unenrolled application Namespaces cannot host tenant Pods. Only the
[listed infrastructure Namespaces](../pkg/tenantmeta/metadata.go) receive
the default tenant automatically.

On Kubernetes 1.30 and later, the [Namespace admission policy](../config/admission/vcluster-namespace.yaml)
makes the tenant binding and vCluster registration immutable. Before enabling
the policy on an existing cluster, review each enrolled Namespace and run the
[enrollment script](../hack/install/enroll-tenant.sh) as a cluster administrator
to add the managed label to existing vCluster bindings. Check that the labels,
registration and Pod Security level match the requirements above. The kind and
production installers include the policy. For a manual installation, run
`kubectl --context my-host apply -f config/admission/vcluster-namespace.yaml`
from the repository root.

## Network access

Keep kube-proxy for Service translation and virtual API NodePort access.
The provisioner configures the host API IPv4 address before the vCluster
syncer starts. The verified syncer reaches that address on TCP 6443 from
the Pod network. Pods in the same tenant, including CoreDNS, can reach
the registered virtual API's ClusterIP on TCP 443.

The [Service admission policy](../config/admission/vcluster-services.yaml)
blocks external IPs, LoadBalancer Services and general NodePort Services in
registered Namespaces. The provisioner can expose the registered vCluster's
HTTPS and kubelet proxy ports. The syncer can cache the Service CIDR without
changing those ports or selectors. Restrict virtual API NodePorts to authorized
client networks and VXLAN traffic to the trusted worker underlay.
[Deployment trust boundary](../docs/vcluster-service-specification.md#deployment-trust-boundary)

## Provision a tenant

For a new tenant, the [VM guide](../hack/proxmox/README.md#2-create-the-blue-and-red-tenants)
combines enrollment, provisioning and access verification in one script.
The following steps show the same process manually.

Follow the [host installation guide](../docs/production-install.md) to
deploy the API and create its TLS and bearer-token Secrets in
`misokube-system`. Set `VCLUSTER_EXTERNAL_HOST` to the DNS name or IPv4
address clients use and `VCLUSTER_HOST_API_IP` to the host API's IPv4 address
reachable from the syncer.

Enroll `misokube-NAME` on the same host context. Choose a DNS label of up
to 53 characters for `NAME`. The names
`default`, `system` and names beginning with `kube-` are reserved.
For example, `system` would resolve to the platform's own `misokube-system`
Namespace. For an existing Namespace, review the workloads and verify
effective Pod Security Admission before enrollment.

```bash
bash hack/install/enroll-tenant.sh my-host misokube-system demo
```

The provisioner uses host networking on a control-plane node and binds HTTPS
to `127.0.0.1:8080` by default. When upgrading, apply the current platform
manifests to remove any old provisioning NodePort. Start a port-forward using
an operator account with Kubernetes port-forward access.

```bash
kubectl --context my-host -n misokube-system \
  port-forward --address 127.0.0.1 deployment/tenant-api 8080:8080
```

In a second Bash shell, use the public CA for the provisioner's certificate
and the operator bearer token from the installation step. The example saves
the returned kubeconfig in a private local file.

```bash
(
  set -euo pipefail
  umask 077
  api_host=tenant-api.misokube-system.svc
  reply=$(mktemp)
  trap 'rm -f -- "$reply"' EXIT

  printf 'Authorization: Bearer %s\n' "$(cat /secure/tenant-api/token)" |
    curl -q --silent --show-error --fail --noproxy '*' \
      --cacert /secure/tenant-api/ca.crt \
      --resolve "$api_host:8080:127.0.0.1" \
      -H @- -H 'Content-Type: application/json' \
      -d '{"name":"demo","zones":2}' \
      --output "$reply" "https://$api_host:8080/tenant"

  mkdir -p "$HOME/.kube"
  kubeconfig=$(mktemp "$HOME/.kube/misokube-demo.XXXXXX")
  python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["kubeconfig"], end="")' \
    "$reply" > "$kubeconfig"
  printf 'Tenant kubeconfig saved to %s\n' "$kubeconfig"
  kubectl --kubeconfig "$kubeconfig" --request-timeout=5s get namespace kube-system
)
```

Keep the kubeconfig and bearer token private. The bearer token grants
provisioning access across enrolled tenants. The API's `GET /health` reports
process health. Service policy decisions and traffic counters are available
through [NodeAgent observability](../docs/vcluster-service-specification.md#inspect-a-decision).

Keep this operator endpoint on loopback. Grant port-forward access only to
trusted administrators. Tenants use their own virtual API credentials.
