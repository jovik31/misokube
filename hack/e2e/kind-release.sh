#!/usr/bin/env bash
set -euo pipefail
umask 077

suite=full
case "${1:-}" in
    --smoke|--services|--isolation|--recovery|--scale) suite=${1#--}; shift ;;
esac
if [[ $# != 1 || -z "$1" || "$1" == -* ]]; then
    echo 'Usage: kind-release.sh [--smoke|--services|--isolation|--recovery|--scale] NEW_ARTIFACT_DIRECTORY' >&2
    exit 2
fi

# New kind hosts require a concrete choice, including an explicit opt-out.
export MISOKUBE_KUBE_PROXY_MODE=${MISOKUBE_KUBE_PROXY_MODE:-nftables}
case "$MISOKUBE_KUBE_PROXY_MODE" in
    iptables|nftables|none) ;;
    *) echo 'MISOKUBE_KUBE_PROXY_MODE must be iptables, nftables or none' >&2; exit 2 ;;
esac

tenants=(release-a release-b)
case "$suite" in
    scale)
        if [[ $MISOKUBE_KUBE_PROXY_MODE != none ]]; then
            echo 'Use MISOKUBE_KUBE_PROXY_MODE=none for the eBPF scale suite' >&2
            exit 2
        fi
        case ${MISOKUBE_SCALE_TENANTS:-3} in
            3) tenants+=(release-c) ;;
            6) tenants+=(release-{c..f}) ;;
            10) tenants+=(release-{c..j}) ;;
            *) echo 'MISOKUBE_SCALE_TENANTS must be 3, 6 or 10' >&2; exit 2 ;;
        esac
        ;;
    smoke|services) ;;
    *) tenants+=(release-c) ;;
esac
metrics_port=0
if [[ $MISOKUBE_KUBE_PROXY_MODE == none ]]; then metrics_port=9965; fi
export MISOKUBE_SERVICE_METRICS_PORT=$metrics_port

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
scale_snapshot() {
    # Keep restart counts for the virtual and host control planes even when
    # a failed workload prevents the final traffic report. Avoid Pod specs.
    k --request-timeout=8s get pods -A -o 'custom-columns=NS:.metadata.namespace,POD:.metadata.name,UID:.metadata.uid,READY:.status.containerStatuses[*].ready,RESTARTS:.status.containerStatuses[*].restartCount,LAST:.status.containerStatuses[*].lastState.terminated.reason' \
        > "$artifacts/pods-$1.txt"
}
cleanup() {
    local failed=0
    if [[ $suite == scale && ! -s $artifacts/pods-after.txt ]]; then
        scale_snapshot after || true
    fi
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
if [[ $MISOKUBE_KUBE_PROXY_MODE != none ]]; then
    proxy_config > "$workspace/proxy-before"
    test -s "$workspace/proxy-before"
fi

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
  serviceMetricsPort: $metrics_port
images:
  daemon: "$(cat "$artifacts/daemon.ref")"
  orchestrator: "$(cat "$artifacts/orchestrator.ref")"
  cni: "$(cat "$artifacts/cni.ref")"
  tenantAPI: "$(cat "$artifacts/tenant-api.ref")"
EOF
helm --kube-context "$context" install misokube "${charts[0]}" --namespace "$platform" \
    --create-namespace -f "$workspace/site.yaml" --set-string "network.kubeProxyMode=$MISOKUBE_KUBE_PROXY_MODE" --wait --timeout 5m
if [[ $suite == recovery || $suite == full ]]; then
    # Older site files omit kubeProxyMode. A proxy-free install always
    # needs an explicit opt-in, including upgrades with reset values.
    mode_args=()
    if [[ $MISOKUBE_KUBE_PROXY_MODE == none ]]; then
        mode_args=(--set-string network.kubeProxyMode=none)
    fi
    helm --kube-context "$context" upgrade misokube "${charts[0]}" --namespace "$platform" \
        --reset-values -f "$workspace/site.yaml" "${mode_args[@]}" --wait --timeout 5m
fi
helm --kube-context "$context" test misokube --namespace "$platform" --logs --timeout 3m
if [[ $MISOKUBE_KUBE_PROXY_MODE == none ]]; then
    bash hack/install/preflight.sh "$context" "$MISOKUBE_POD_CIDR"
else
    proxy_config | cmp "$workspace/proxy-before" -
fi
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
MISOKUBE_NODEPORT_EVIDENCE="$artifacts/nodeport.jsonl" \
    bash hack/e2e/kind-release-provision.sh "$context" "$platform" "$workspace/ca.crt" "$workspace/token" "$workspace/tenants" "${tenants[@]}"
test -s "$artifacts/nodeport.jsonl"
helm --kube-context "$context" --namespace misokube-release-a list --output json > "$artifacts/vcluster-release.json"

if [[ $MISOKUBE_KUBE_PROXY_MODE == none && $suite != smoke && $suite != scale ]]; then
    python3 hack/e2e/kind-agent-recovery.py --disposable "$cluster" | tee "$artifacts/agent-recovery.log"
fi

# The services suite runs the complete two-tenant matrix without worker churn.
if [[ $suite != recovery && $suite != scale ]]; then
    cases=(--lifecycle)
    if [[ $suite == services ]]; then cases=(); fi
    if [[ $suite == smoke ]]; then cases=(--cases S1 S2 S3 S5 S6 D1); fi
    python3 hack/e2e/vcluster-service.py --context "$context" --platform-namespace "$platform" "${cases[@]}" \
        --blue-vcluster release-a --red-vcluster release-b --blue-kubeconfig "$workspace/tenants/release-a.kubeconfig" \
        --red-kubeconfig "$workspace/tenants/release-b.kubeconfig" --artifacts "$artifacts/acceptance"
    if [[ $suite == smoke ]]; then exit 0; fi
fi
tenant_args=()
for tenant in "${tenants[@]}"; do
    tenant_args+=(--tenant "$tenant=$workspace/tenants/$tenant.kubeconfig")
done
measure() {
    local phase=$1
    shift
    if [[ $MISOKUBE_KUBE_PROXY_MODE == none ]]; then
        python3 hack/e2e/kind-scale-metrics.py --name "$cluster" --metrics-port "$MISOKUBE_SERVICE_METRICS_PORT" \
            --phase "$phase" --output "$artifacts/$phase-metrics.json" -- "$@"
    else
        "$@"
    fi
}

if [[ $suite == scale || $suite == isolation || $suite == full ]]; then
    if [[ $suite == scale ]]; then scale_snapshot before; fi
    load_args=()
    if [[ $MISOKUBE_KUBE_PROXY_MODE == none ]]; then
        load_args=(--continuous-qps 3 --churn-rounds 2)
    fi
    measure traffic python3 hack/e2e/vcluster-scale.py --context "$context" --platform-namespace "$platform" \
        --replicas-per-worker 1 "${tenant_args[@]}" "${load_args[@]}" --artifacts "$artifacts/traffic"
    if [[ $suite == scale ]]; then scale_snapshot after; fi
fi
if [[ $suite == isolation || $suite == full ]]; then
    for mode in reply-revocation vip-reuse; do
        python3 hack/e2e/service-policy.py --context "$context" --tenants release-a release-b "--$mode" |
            tee "$artifacts/$mode.log"
    done
fi

if [[ $suite == recovery || $suite == full ]]; then
    for mode in graceful abrupt; do
        measure "worker-$mode" python3 hack/e2e/kind-worker-lifecycle.py --context "$context" --platform-namespace "$platform" \
            --mode "$mode" "${tenant_args[@]}" --artifacts "$artifacts/worker-$mode"
    done
    bash hack/e2e/kind-vcluster-restore.sh "$context" release-c "$workspace/tenants/release-c.kubeconfig" > "$artifacts/restore.log" 2>&1
fi
kubectl --context "$context" -n "$platform" logs -l app=daemon --prefix --tail=-1 \
    | awk '/Kubernetes API usage/' > "$artifacts/node-api-usage.log"
(
    cd -- "$artifacts"
    evidence=(source-commit proxy-mode nodeport.jsonl ./*.tgz ./*.ref)
    if [[ $MISOKUBE_KUBE_PROXY_MODE == nftables ]]; then evidence+=(nftables.log); fi
    if [[ $MISOKUBE_KUBE_PROXY_MODE == none ]]; then
        if [[ $suite == scale ]]; then evidence+=(pods-before.txt pods-after.txt); fi
        if [[ $suite != scale ]]; then evidence+=(agent-recovery.log); fi
        if [[ $suite == scale || $suite == isolation || $suite == full ]]; then
            evidence+=(traffic-metrics.json traffic/{continuous,inventory,lifecycle,baseline,withdrawn,withdrawn-2,restored}.json)
        fi
        if [[ $suite == recovery || $suite == full ]]; then
            evidence+=(worker-graceful-metrics.json worker-abrupt-metrics.json restore.log)
            evidence+=(worker-{graceful,abrupt}/{baseline,joined,removed,joined-ebpf,service-reschedule}.json)
            evidence+=(worker-abrupt/{replacement,replacement-node,replacement-ebpf,final-assignments}.json)
        fi
    fi
    sha256sum "${evidence[@]}" > SHA256SUMS
)
