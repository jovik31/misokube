#!/usr/bin/env bash
# Verify pull, installation and live networking with no release credentials.
set -euo pipefail
umask 077
if [[ $# != 1 || ! "$1" =~ ^sha256:[a-f0-9]{64}$ ]]; then
    echo 'Usage: kind-public-chart.sh CHART_MANIFEST_DIGEST' >&2
    exit 2
fi
root=$(cd -- "$(dirname -- "$0")/../.." && pwd)
workspace=$(mktemp -d)
cluster="misokube-public-$(openssl rand -hex 5)"
context="kind-$cluster"
export KUBECONFIG="$workspace/host.config"
export HELM_REGISTRY_CONFIG="$workspace/registry.json"
export DOCKER_CONFIG="$workspace/docker"
mkdir "$DOCKER_CONFIG"
cleanup() {
    local failed=0
    kind delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG" || failed=1
    rm -rf -- "$workspace"
    return "$failed"
}
trap cleanup EXIT
k() { kubectl --context "$context" "$@"; }

kind create cluster --config "$root/config/cluster/kind_cluster_release.yaml" --name "$cluster" --kubeconfig "$KUBECONFIG"
cd "$workspace"
api=$(k -n default get endpointslice -l kubernetes.io/service-name=kubernetes -o jsonpath='{.items[0].endpoints[0].addresses[0]}')
node=$(k get node "$cluster-worker" -o 'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}')
cat > site.yaml <<EOF
network:
  clusterPodCIDR: "10.244.0.0/16"
  kubernetesAPIIPv4: "$api"
  tenantKubeconfigHost: "$node"
EOF

helm --kube-context "$context" install misokube "oci://registry-1.docker.io/jovik31/misokube@$1" \
    --namespace misokube-system --create-namespace -f site.yaml --wait --timeout 5m
helm --kube-context "$context" test misokube --namespace misokube-system --logs --timeout 3m
bash "$root/hack/e2e/kind-metrics.sh" "$context"
bash "$root/hack/install/verify-production.sh" "$context"
