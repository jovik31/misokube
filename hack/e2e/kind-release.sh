#!/usr/bin/env bash
set -euo pipefail
umask 077

suite=full
case "${1:-}" in
    --smoke|--isolation|--recovery) suite=${1#--}; shift ;;
esac
if [[ $# != 1 || -z "$1" || "$1" == -* ]]; then
    echo 'Usage: kind-release.sh [--smoke|--isolation|--recovery] NEW_ARTIFACT_DIRECTORY' >&2
    exit 2
fi

# This script provisions a new host. The installer also supports detecting
# either mode on an existing host, but kind needs a concrete choice here.
export MISOKUBE_KUBE_PROXY_MODE=${MISOKUBE_KUBE_PROXY_MODE:-nftables}
case "$MISOKUBE_KUBE_PROXY_MODE" in
    iptables|nftables) ;;
    *) echo 'MISOKUBE_KUBE_PROXY_MODE must be iptables or nftables' >&2; exit 2 ;;
esac

root=$(cd -- "$(dirname -- "$0")/../.." && pwd)
source_commit=$(git -C "$root" rev-parse HEAD)
if [[ -n $(git -C "$root" status --porcelain) ]]; then
    printf '%s\n' 'Commit the release candidate before rehearsing it.' >&2
    exit 2
fi

mkdir -- "$1"
artifacts=$(cd -- "$1" && pwd)
workspace=$(mktemp -d)
cluster="misokube-release-$(openssl rand -hex 4)"
context="kind-$cluster"
platform=misokube-system
export KUBECONFIG="$workspace/host.kubeconfig"
export PYTHONDONTWRITEBYTECODE=1

k() { kubectl --context "$context" "$@"; }
cleanup() {
    local failed=0
    kind delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG" || failed=1
    rm -rf -- "$workspace"
    return "$failed"
}
trap cleanup EXIT

printf '%s\n' "$source_commit" > "$artifacts/source-commit"
printf '%s\n' "$MISOKUBE_KUBE_PROXY_MODE" > "$artifacts/proxy-mode"
mkdir "$workspace/source"
git -C "$root" archive "$source_commit" | tar -xf - -C "$workspace/source"
cd -- "$workspace/source"
python3 hack/e2e/kind-proxy-config.py config/cluster/kind_cluster_release.yaml > "$workspace/kind.yaml"

# CI installs the exact package checked by integration. A standalone
# rehearsal can still package the clean source archive itself.
if [[ -n ${MISOKUBE_TEST_CHARTS:-} ]]; then
    bash hack/ci/load-chart.sh "$MISOKUBE_TEST_CHARTS" "$artifacts" "$source_commit"
else
    MISOKUBE_SOURCE_COMMIT="$source_commit" bash hack/install/package-chart.sh "$artifacts"
fi
charts=("$artifacts"/misokube-*.tgz)
test "${#charts[@]}" -eq 1
test -s "${charts[0]}"

images=${MISOKUBE_TEST_IMAGES:-"$workspace/images"}
if [[ -z ${MISOKUBE_TEST_IMAGES:-} ]]; then
    bash hack/e2e/release-images.sh build "$images" "$source_commit"
fi
bash hack/e2e/release-images.sh load "$images" "$source_commit"

kind create cluster --config "$workspace/kind.yaml" --name "$cluster" --kubeconfig "$KUBECONFIG"
k get nodes -o wide > "$artifacts/nodes-before-cni.txt"
k -n kube-system get pods -l k8s-app=kube-dns -o wide > "$artifacts/dns-before-cni.txt"
for node in $(kind get nodes --name "$cluster"); do
    docker exec "$node" sh -ec 'test ! -x /opt/cni/bin/tenantcni; test -z "$(find /etc/cni/net.d -maxdepth 1 -type f -print 2>/dev/null)"'
done
bash hack/e2e/kind-release-registry.sh "$cluster"

export MISOKUBE_POD_CIDR=10.244.0.0/16
api_ipv4=$(k -n default get endpointslice -l kubernetes.io/service-name=kubernetes -o jsonpath='{.items[0].endpoints[0].addresses[0]}')
external_ipv4=$(k get node "$cluster-worker" -o 'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}')
bash hack/install/preflight.sh "$context" "$MISOKUBE_POD_CIDR"
proxy_config() { k -n kube-system get configmap kube-proxy -o 'jsonpath={.data.config\.conf}'; }
proxy_config > "$workspace/proxy-before"
test -s "$workspace/proxy-before"

for image in daemon orchestrator cni tenant-api; do
    tag="localhost:5005/misokube/$image:$cluster"
    docker tag "localhost/misokube/$image:ci-$source_commit" "$tag"
    docker push "$tag" > "$artifacts/$image-push.txt" 2>&1
    digest=$(awk '/digest: sha256:/ {print $3}' "$artifacts/$image-push.txt")
    [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
    printf 'localhost:5005/misokube/%s@%s\n' "$image" "$digest" > "$artifacts/$image.ref"
done

# The rehearsal uses local image pins. The published OCI chart embeds its pins.
cat > "$workspace/site.yaml" <<EOF
network:
  clusterPodCIDR: "$MISOKUBE_POD_CIDR"
  kubernetesAPIIPv4: "$api_ipv4"
  tenantKubeconfigHost: "$external_ipv4"
images:
  daemon: "$(cat "$artifacts/daemon.ref")"
  orchestrator: "$(cat "$artifacts/orchestrator.ref")"
  cni: "$(cat "$artifacts/cni.ref")"
  tenantAPI: "$(cat "$artifacts/tenant-api.ref")"
EOF
helm --kube-context "$context" install misokube "${charts[0]}" --namespace "$platform" \
    --create-namespace -f "$workspace/site.yaml" --set-string "network.kubeProxyMode=$MISOKUBE_KUBE_PROXY_MODE" --wait --timeout 5m
if [[ $suite == recovery || $suite == full ]]; then
    # Older site files omit kubeProxyMode. Exercise the default upgrade and
    # test hooks with that input on each backend, without inheriting the pin.
    helm --kube-context "$context" upgrade misokube "${charts[0]}" --namespace "$platform" \
        --reset-values -f "$workspace/site.yaml" --wait --timeout 5m
fi
helm --kube-context "$context" test misokube --namespace "$platform" --logs --timeout 3m
proxy_config | cmp "$workspace/proxy-before" -
if [[ $MISOKUBE_KUBE_PROXY_MODE == nftables ]]; then
    python3 hack/e2e/kind-nftables.py --name "$cluster" | tee "$artifacts/nftables.log"
fi
k -n "$platform" get secret tenant-api-tls -o 'jsonpath={.data.ca\.crt}' | base64 -d > "$workspace/ca.crt"
k -n "$platform" get secret tenant-api-auth -o 'jsonpath={.data.token}' | base64 -d > "$workspace/token"
test -s "$workspace/ca.crt" && test -s "$workspace/token" || exit 1

bash hack/e2e/kind-storage-api.sh "$context"
bash hack/e2e/kind-metrics.sh "$context"
MISOKUBE_DAEMON_IMAGE="$(cat "$artifacts/daemon.ref")" MISOKUBE_ORCHESTRATOR_IMAGE="$(cat "$artifacts/orchestrator.ref")" \
    MISOKUBE_CNI_IMAGE="$(cat "$artifacts/cni.ref")" MISOKUBE_TENANT_API_IMAGE="$(cat "$artifacts/tenant-api.ref")" \
    bash hack/install/verify-production.sh "$context"
tenants=(release-a release-b)
if [[ $suite != smoke ]]; then tenants+=(release-c); fi
MISOKUBE_NODEPORT_EVIDENCE="$artifacts/nodeport.jsonl" \
    bash hack/e2e/kind-release-provision.sh "$context" "$platform" "$workspace/ca.crt" "$workspace/token" "$workspace/tenants" "${tenants[@]}"
test -s "$artifacts/nodeport.jsonl"
helm --kube-context "$context" --namespace misokube-release-a list --output json > "$artifacts/vcluster-release.json"

# Full local mode runs all scenarios. CI runs the two groups independently.
if [[ $suite != recovery ]]; then
    cases=(--lifecycle)
    if [[ $suite == smoke ]]; then cases=(--cases S1 S2 S3 S5 S6 D1); fi
    python3 hack/e2e/vcluster-service.py --context "$context" --platform-namespace "$platform" "${cases[@]}" \
        --blue-vcluster release-a --red-vcluster release-b --blue-kubeconfig "$workspace/tenants/release-a.kubeconfig" \
        --red-kubeconfig "$workspace/tenants/release-b.kubeconfig" --artifacts "$artifacts/acceptance"
    if [[ $suite == smoke ]]; then exit 0; fi
    python3 hack/e2e/vcluster-scale.py --context "$context" --platform-namespace "$platform" --replicas-per-worker 1 \
        --tenant "release-a=$workspace/tenants/release-a.kubeconfig" --tenant "release-b=$workspace/tenants/release-b.kubeconfig" \
        --tenant "release-c=$workspace/tenants/release-c.kubeconfig" --artifacts "$artifacts/traffic"
    for mode in reply-revocation vip-reuse; do
        python3 hack/e2e/service-policy.py --context "$context" --tenants release-a release-b "--$mode" |
            tee "$artifacts/$mode.log"
    done
fi

if [[ $suite != isolation ]]; then
    for mode in graceful abrupt; do
        python3 hack/e2e/kind-worker-lifecycle.py --context "$context" --platform-namespace "$platform" --mode "$mode" \
            --tenant "release-a=$workspace/tenants/release-a.kubeconfig" --tenant "release-b=$workspace/tenants/release-b.kubeconfig" \
            --tenant "release-c=$workspace/tenants/release-c.kubeconfig" --artifacts "$artifacts/worker-$mode"
    done
    bash hack/e2e/kind-vcluster-restore.sh "$context" release-c "$workspace/tenants/release-c.kubeconfig" > "$artifacts/restore.log" 2>&1
fi
kubectl --context "$context" -n "$platform" logs -l app=daemon --prefix --tail=-1 \
    | awk '/Kubernetes API usage/' > "$artifacts/node-api-usage.log"
(
    cd -- "$artifacts"
    evidence=(source-commit proxy-mode nodeport.jsonl ./*.tgz ./*.ref)
    if [[ $MISOKUBE_KUBE_PROXY_MODE == nftables ]]; then evidence+=(nftables.log); fi
    sha256sum "${evidence[@]}" > SHA256SUMS
)
