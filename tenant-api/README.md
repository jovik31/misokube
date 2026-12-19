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

## Provision a tenant

For a new tenant, the [VM guide](../hack/proxmox/README.md#2-create-the-blue-and-red-tenants)
combines enrollment, provisioning and access verification in one script.
The following steps show the same process manually.

Follow the [host installation guide](../docs/production-install.md) to
deploy the API and create its TLS and bearer-token Secrets in
`misokube-system`. Configure `VCLUSTER_EXTERNAL_HOST` for clients and
`VCLUSTER_HOST_API_IP` for the host API address that the syncer uses on
TCP 6443. Restrict virtual API NodePorts to authorized client networks.
[Deployment trust boundary](../docs/vcluster-service-specification.md#deployment-trust-boundary)

Enroll the tenant on the same host context. Enrollment establishes its
`misokube-NAME` Namespace binding and delegates Helm and syncer permissions
in that Namespace. Choose a DNS label of up to 53 characters. The names
`default`, `system` and names beginning with `kube-` are reserved.
For example, `system` would resolve to the platform's own `misokube-system`
Namespace. For an existing Namespace, review the workloads and verify
effective Pod Security Admission before enrollment.
[Enrollment script](../hack/install/enroll-tenant.sh) · [Tenant API roles](tenant-api/deploy/rbac.yaml)

```bash
bash hack/install/enroll-tenant.sh my-host misokube-system demo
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
