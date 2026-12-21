# MisoKube Tenant API

The Tenant API provisions one vCluster in its registered host Namespace. A
host administrator enrolls the Namespace first. On `POST /tenant`, the
API creates or updates the MisoKube Tenant, waits for worker assignment and
installs the bundled vCluster chart. The response includes the virtual API
endpoint and its kubeconfig.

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
[Version guard and recovery](../docs/production-install.md#upgrade-and-recover)

The Tenant CRD accepts `spec.zones` and uses `metadata.name` for tenant
identity. A platform operator enrolls each host namespace before calling the
API. Enrollment sets the administrator-managed `misokube.com/managed: "true"`
and `misokube.com/tenant: TENANT` Namespace labels, applies Pod Security
Baseline or preserves Restricted, and grants the API Helm and syncer
delegation permissions in that namespace. These Namespace labels—not Pod
labels or annotations—are the tenant identity source. Pod-supplied
`misokube.com/tenant` labels and `misokube.com/tenant` / `misokube.io/tenant`
annotations are rejected. The API has cluster-scope access
to read Namespaces and manage Tenant records. Admission uses the Namespace
binding to assign the corresponding `misokube.com/tenant.NAME=true` node
selector. [Tenant API roles](tenant-api/deploy/rbac.yaml)

On Kubernetes 1.30 and later, install the host admission policy with
`kubectl apply -f config/admission/vcluster-namespace.yaml` from the repository
root. The kind and production Helm installations include it. Before enabling
the policy, ensure each enrolled Namespace has the managed marker, a matching
tenant label and (for vClusters) registration annotation, and enforces at least
Baseline. The enrollment script can add the managed marker to an existing
binding; run it as a cluster administrator before enabling the policy. After
enrollment, the binding is immutable. Unenrolled application Namespaces cannot
host MIsoKube Pods. Only the explicit infrastructure Namespace allowlist in
`pkg/tenantmeta` receives the default tenant automatically.
[Namespace admission policy](../config/admission/vcluster-namespace.yaml)

The Tenant API runs on the control-plane node with host networking and binds
HTTPS to `127.0.0.1:8080` by default. Operators connect with Kubernetes
port-forward through Kubernetes RBAC. Apply the updated Service manifest to
remove the old provisioning NodePort. The bearer token for `/tenant` gives
operator access across tenants. Distribute it to platform operators only.

Keep kube-proxy for Kubernetes Service translation and external NodePort access
to the provisioned virtual APIs. The vCluster control plane runs on the Pod network
and uses the configured host API IPv4 address on TCP 6443 to bootstrap. Set
`VCLUSTER_HOST_API_IP` if this differs from `VCLUSTER_EXTERNAL_HOST` or if the
external address is a DNS name. The host API route is restricted to the
verified vCluster syncer. The Service
guard permits access to the vCluster's registered API VIP on TCP 443 from its
own tenant, including its CoreDNS Pods.

New vClusters use a StatefulSet with a retained PVC. The host needs a default
StorageClass that can bind the claim. The provisioner sets the host API
endpoint before starting the syncer. For an existing Deployment-backed
release, export the virtual cluster state and migrate it before using the
persistent provisioning path. Keep the existing Pod and its data through
the export.

The host Service admission policy blocks external IPs and general NodePort
and LoadBalancer Services in registered Namespaces. The platform provisioner
can create the registered control-plane Service with the chart's HTTPS and
kubelet proxy ports. The syncer can cache its Service CIDR without changing
those ports or selectors.
Restrict those NodePorts to authorized client networks and keep VXLAN traffic
within the trusted node underlay.
[Service admission policy](../config/admission/vcluster-services.yaml) ·
[Deployment trust boundary](../docs/vcluster-service-specification.md#deployment-trust-boundary)

Enroll the tenant on the same host context. Enrollment establishes its
`misokube-NAME` Namespace binding and delegates Helm and syncer permissions
in that Namespace. For an existing Namespace, review the workloads and verify
effective Pod Security Admission before enrollment.
[Enrollment script](../hack/install/enroll-tenant.sh) · [Tenant API roles](tenant-api/deploy/rbac.yaml)

```bash
make enroll-tenant CONTEXT=my-host TENANT_API_NAMESPACE=misokube-system TENANT=demo
```

The provisioner binds HTTPS to `127.0.0.1:8080` by default. Start a
port-forward using an operator account with Kubernetes port-forward access.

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
    curl --silent --show-error --fail --noproxy '*' \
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

The repository also includes a [default-namespace ingress example](nginx/ingress.yaml)
for existing private operator deployments. The Service and certificate DNS
name in that example follow the layout of the default-namespace lab.
