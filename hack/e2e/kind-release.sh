#!/usr/bin/env bash
set -euo pipefail
umask 077

smoke=false
if [[ ${1:-} == --smoke ]]; then
    smoke=true
    shift
fi
if [[ $# != 1 || -z "$1" || "$1" == -* ]]; then
    printf '%s\n' 'Usage: kind-release.sh [--smoke] NEW_ARTIFACT_DIRECTORY' >&2
    exit 2
fi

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
mkdir "$workspace/source"
git -C "$root" archive "$source_commit" | tar -xf - -C "$workspace/source"
cd -- "$workspace/source"

kind create cluster --config config/cluster/kind_cluster_release.yaml --name "$cluster" --kubeconfig "$KUBECONFIG"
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

for image in daemon orchestrator cni tenant-api; do
    tag="localhost:5005/misokube/$image:$cluster"
    if [[ "$image" == tenant-api ]]; then
        docker build -f tenant-api/tenant-api/deploy/Dockerfile -t "$tag" tenant-api/tenant-api > "$artifacts/$image-build.txt" 2>&1
    else
        docker build --build-arg "BINARY=$image" -t "$tag" . > "$artifacts/$image-build.txt" 2>&1
    fi
    docker push "$tag" > "$artifacts/$image-push.txt" 2>&1
    docker image inspect "$tag" --format '{{range .RepoDigests}}{{println .}}{{end}}' |
        awk -v image="localhost:5005/misokube/$image@sha256:" 'index($0, image) == 1' > "$artifacts/$image.ref"
    test "$(wc -l < "$artifacts/$image.ref")" -eq 1
done

k apply -f config/production/namespace.yaml
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc -days 2 -subj '/CN=MisoKube release rehearsal CA' \
    -addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign,cRLSign' \
    -keyout "$workspace/ca.key" -out "$workspace/ca.crt"
for name in misokube-webhook tenant-api; do
    dns="$name.$platform.svc"
    openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc -subj "/CN=$dns" \
        -keyout "$workspace/$name.key" -out "$workspace/$name.csr"
    printf 'subjectAltName=DNS:%s,DNS:%s.cluster.local\nextendedKeyUsage=serverAuth\n' "$dns" "$dns" > "$workspace/$name.ext"
    openssl x509 -req -in "$workspace/$name.csr" -CA "$workspace/ca.crt" -CAkey "$workspace/ca.key" \
        -days 1 -extfile "$workspace/$name.ext" -out "$workspace/$name.crt"
done
k -n "$platform" create secret generic misokube-webhook-tls --from-file=ca.crt="$workspace/ca.crt" \
    --from-file=tls.crt="$workspace/misokube-webhook.crt" --from-file=tls.key="$workspace/misokube-webhook.key"
k -n "$platform" create secret tls tenant-api-tls --cert="$workspace/tenant-api.crt" --key="$workspace/tenant-api.key"
printf '%s' "$(openssl rand -hex 32)" > "$workspace/token"
k -n "$platform" create secret generic tenant-api-auth --from-file=token="$workspace/token"

bash hack/install/package-chart.sh "$artifacts"
charts=("$artifacts"/misokube-*.tgz)
test "${#charts[@]}" -eq 1
MISOKUBE_HELM_CHART="${charts[0]}" \
    MISOKUBE_DAEMON_IMAGE="$(cat "$artifacts/daemon.ref")" MISOKUBE_ORCHESTRATOR_IMAGE="$(cat "$artifacts/orchestrator.ref")" \
    MISOKUBE_CNI_IMAGE="$(cat "$artifacts/cni.ref")" MISOKUBE_TENANT_API_IMAGE="$(cat "$artifacts/tenant-api.ref")" \
    VCLUSTER_HOST_API_IP="$api_ipv4" VCLUSTER_EXTERNAL_HOST="$external_ipv4" \
    make install-helm PRODUCTION_CONTEXT="$context"

bash hack/e2e/kind-storage-api.sh "$context"
k apply -f https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.8.0/components.yaml
k -n kube-system patch deployment metrics-server --type=json -p '[{"op":"add","path":"/spec/template/spec/hostNetwork","value":true},{"op":"replace","path":"/spec/template/spec/containers/0/args","value":["--cert-dir=/tmp","--secure-port=4443","--kubelet-preferred-address-types=InternalIP,ExternalIP,Hostname","--kubelet-use-node-status-port","--metric-resolution=15s","--kubelet-insecure-tls"]},{"op":"replace","path":"/spec/template/spec/containers/0/ports/0/containerPort","value":4443}]'
k -n kube-system rollout status deployment/metrics-server --timeout=180s
bash hack/install/verify-production.sh "$context"
tenants=(release-a release-b)
cases=(--cases S1 S2 S3 S5 S6 D1)
if ! "$smoke"; then
    tenants+=(release-c)
    cases=(--lifecycle)
fi
bash hack/e2e/kind-release-provision.sh "$context" "$platform" "$workspace/ca.crt" "$workspace/token" "$workspace/tenants" "${tenants[@]}"
helm --kube-context "$context" --namespace misokube-release-a list --output json > "$artifacts/vcluster-release.json"
python3 hack/e2e/vcluster-service.py --context "$context" --platform-namespace "$platform" "${cases[@]}" \
    --blue-vcluster release-a --red-vcluster release-b --blue-kubeconfig "$workspace/tenants/release-a.kubeconfig" \
    --red-kubeconfig "$workspace/tenants/release-b.kubeconfig" --artifacts "$artifacts/acceptance"
if "$smoke"; then
    # Only the full suite produces the checksums required by the release job.
    exit 0
fi
python3 hack/e2e/vcluster-scale.py --context "$context" --platform-namespace "$platform" --replicas-per-worker 1 \
    --tenant "release-a=$workspace/tenants/release-a.kubeconfig" --tenant "release-b=$workspace/tenants/release-b.kubeconfig" \
    --tenant "release-c=$workspace/tenants/release-c.kubeconfig" --artifacts "$artifacts/traffic"
for mode in reply-revocation vip-reuse; do
    python3 hack/e2e/service-policy.py --context "$context" --tenants release-a release-b "--$mode" |
        tee "$artifacts/$mode.log"
done
for mode in graceful abrupt; do
    python3 hack/e2e/kind-worker-lifecycle.py --context "$context" --platform-namespace "$platform" --mode "$mode" \
        --tenant "release-a=$workspace/tenants/release-a.kubeconfig" --tenant "release-b=$workspace/tenants/release-b.kubeconfig" \
        --tenant "release-c=$workspace/tenants/release-c.kubeconfig" --artifacts "$artifacts/worker-$mode"
done
bash hack/e2e/kind-vcluster-restore.sh "$context" release-c "$workspace/tenants/release-c.kubeconfig" > "$artifacts/restore.log" 2>&1
kubectl --context "$context" -n "$platform" logs -l app=daemon --prefix --tail=-1 \
    | awk '/Kubernetes API usage/' > "$artifacts/node-api-usage.log"
(
    cd -- "$artifacts"
    sha256sum source-commit ./*.tgz ./*.ref > SHA256SUMS
)
