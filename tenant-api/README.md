# MIsoKube tenant API

The API creates a MIsoKube `Tenant`, waits until the Tenant is assigned,
installs the bundled vCluster Helm chart in the registered `misokube-NAME`
namespace, and returns its kubeconfig. Kubernetes allocates the virtual API's
HTTPS NodePort and the API preserves it on subsequent releases. Provisioning
waits for a ready HTTPS EndpointSlice. Clients can briefly need to retry while
kube-proxy programs the NodePort.

Standard images bundle vCluster 0.37.8. The API checks the existing Helm
release before provisioning and returns HTTP 409 for an unsupported version
transition. [Upgrade and recovery](../docs/production-install.md#upgrade-and-recover)

The Tenant CRD accepts `spec.zones` and uses `metadata.name` for tenant
identity. A platform operator enrolls each host namespace before calling the
API. Enrollment establishes the Namespace binding, applies Pod Security
Baseline or preserves Restricted, and grants the API Helm and syncer
delegation permissions in that namespace. The API has cluster-scope access
to read Namespaces and manage Tenant records. Admission uses the Namespace
binding to assign the corresponding `misokube.com/tenant.NAME=true` node
selector. [Tenant API roles](tenant-api/deploy/rbac.yaml)

On Kubernetes 1.30 and later, install the host admission policy with
`kubectl apply -f config/admission/vcluster-namespace.yaml` from the repository
root. The kind deployment target installs it automatically. Check that existing
registered Namespaces have matching tenant and registration values and enforce
at least Baseline before enabling the policy. A registered Namespace keeps its
tenant binding for its lifetime.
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

## Operator access

After deploying the API and its roles, run enrollment on the host context.
For `make install-production`, use `TENANT_API_NAMESPACE=misokube-system`.
Enroll existing tenant Namespaces before upgrading their API permissions.

```bash
make enroll-tenant CONTEXT=my-host TENANT_API_NAMESPACE=default TENANT=demo
```

Create the bearer and TLS Secrets from files supplied by your secret store or
certificate issuer. The token file must contain only the token. Use a serving
certificate valid for `tenant-api.default.svc` and keep its CA certificate
available to operator clients.

```bash
kubectl create secret generic tenant-api-auth \
  --namespace default \
  --from-file=token=/secure/path/tenant-api-token
kubectl create secret tls tenant-api-tls \
  --namespace default \
  --cert=/secure/path/tls.crt \
  --key=/secure/path/tls.key
```

Set `VCLUSTER_EXTERNAL_HOST` and, for a DNS endpoint or different host API
address, `VCLUSTER_HOST_API_IP` when deploying the default-namespace lab
manifest. For the production namespace and TLS names, use the
[production installer](../docs/production-install.md). Start the port-forward
in the namespace where the API runs.

```bash
kubectl --namespace default port-forward deployment/tenant-api 8080:8080
```

In another shell, connect with certificate verification enabled.

```bash
curl --cacert /secure/path/ca.crt \
  --resolve tenant-api.default.svc:8080:127.0.0.1 \
  https://tenant-api.default.svc:8080/health

printf 'Authorization: Bearer %s\n' "$(cat /secure/path/tenant-api-token)" |
curl --cacert /secure/path/ca.crt \
  --resolve tenant-api.default.svc:8080:127.0.0.1 \
  -X POST https://tenant-api.default.svc:8080/tenant \
  -H @- \
  -H 'Content-Type: application/json' \
  -d '{"name":"demo","zones":2}'
```

Restrict access to both Secrets and enable encryption at rest for the host
cluster's Kubernetes Secrets. Restart the Deployment after replacing the
serving certificate to load the new key pair.

For an existing, privately reachable ingress deployment, the optional legacy
NGINX example uses verified HTTPS to reach the backend. Replace the example
hostname, supply the backend CA in the `ca.crt` field of
`default/tenant-api-backend-trust`, and set `TENANT_API_LISTEN_ADDRESS=:8080`
only when the control-plane endpoint is restricted to that operator network.
