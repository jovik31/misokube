#!/usr/bin/env bash
set -euo pipefail

context=$1
[[ "$context" == kind-?* ]] || { echo "Use a disposable kind context" >&2; exit 1; }
k() { kubectl --context "$context" "$@"; }
deployment=deployment/local-path-provisioner
if [[ -z "$(k -n local-path-storage get "$deployment" --ignore-not-found -o name)" ]]; then
    exit 0
fi

# Keep kind's storage addon and its helper Pods in a trusted infrastructure
# Namespace. Use only the bundled manifest from the matching disposable node.
# Never extend the production default-tenant allowlist for a test addon.
control_plane="${context#kind-}-control-plane"
[[ "$(k get node "$control_plane" -o name)" == "node/$control_plane" ]]
manifest=$(docker exec "$control_plane" cat /kind/manifests/default-storage.yaml)
[[ "$manifest" == *'name: local-path-storage'* && "$manifest" == *'name: local-path-provisioner'* ]]
# Exclude the Namespace object. Keep the provisioner and its namespaced RBAC
# together, including the subject of its existing ClusterRoleBinding.
resources=$(printf '%s\n' "$manifest" | sed '1,/^---$/d; s/namespace: local-path-storage$/namespace: kube-system/')
[[ "$resources" == *'kind: Deployment'* && "$resources" != *'kind: Namespace'* ]]
k -n local-path-storage scale "$deployment" --replicas=0
printf '%s\n' "$resources" | k apply -f -

# The kind storage controller runs outside the host network. Give it the
# direct API address so it can bind claims without the guarded API VIP.
endpoint=$(k -n default get endpointslice -l kubernetes.io/service-name=kubernetes \
    -o jsonpath='{.items[0].endpoints[0].addresses[0]}{" "}{.items[0].ports[0].port}')
read -r address port <<< "$endpoint"
[[ -n "$address" && -n "$port" ]]
k -n kube-system set env "$deployment" \
    KUBERNETES_SERVICE_HOST="$address" KUBERNETES_SERVICE_PORT="$port"
