#!/usr/bin/env bash
# Create a self-contained HTTP demo in an existing tenant vCluster.
set -euo pipefail

if (( $# < 1 || $# > 2 )) || [[ ! -r $1 || ! -f $1 || ${2-} != "" && ${2-} != --cleanup ]]; then
    echo "Usage: bash create-service.sh TENANT_KUBECONFIG [--cleanup]" >&2
    exit 2
fi
config=$1
mode=${2:-keep}
directory=$(cd -- "$(dirname -- "$0")" && pwd)
image=${MISOKUBE_PROBE_IMAGE:-busybox:1.37.0}
[[ $image =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$ ]] || { echo "Invalid image reference" >&2; exit 2; }
namespace="mk-demo-$(openssl rand -hex 5)"
tenant_kubectl() { kubectl --kubeconfig "$config" --request-timeout=150s "$@"; }
demo_kubectl() { tenant_kubectl -n "$namespace" "$@"; }

finish() {
    local status=$?
    if (( status != 0 )); then
        demo_kubectl get pods,services,endpointslices -o wide >&2 || true
        demo_kubectl get events --sort-by=.metadata.creationTimestamp >&2 || true
    fi
    if [[ $mode == --cleanup ]]; then
        if [[ $(tenant_kubectl get namespace "$namespace" -o jsonpath='{.metadata.uid}') != "$uid" ]]; then
            echo "Cannot confirm ownership of $namespace. Skipping deletion." >&2
            exit 1
        fi
        tenant_kubectl delete namespace "$namespace" --timeout=120s || exit 1
    else
        printf 'Inspect: kubectl --kubeconfig %q -n %q get pods,svc,endpointslices -o wide\n' "$config" "$namespace"
        printf 'Cleanup: kubectl --kubeconfig %q delete namespace %q\n' "$config" "$namespace"
    fi
    exit "$status"
}

context=$(tenant_kubectl config current-context)
echo "Tenant context: $context    Demo namespace: $namespace"
resources=$(tenant_kubectl api-resources --api-group=misokube.com -o name)
if grep -qx 'tenants\.misokube\.com' <<< "$resources"; then
    echo "This API exposes the host Tenant CRD. Supply the tenant vCluster kubeconfig." >&2
    exit 2
fi
uid=$(tenant_kubectl create namespace "$namespace" -o jsonpath='{.metadata.uid}')
[[ -n $uid ]] || { echo "Namespace creation returned no UID" >&2; exit 1; }
trap finish EXIT
sed "s|busybox:1[.]37[.]0|$image|g" "$directory/service.yaml" | demo_kubectl create -f -
demo_kubectl rollout status deployment/web --timeout=120s
demo_kubectl wait --for=condition=Ready pod/client --timeout=120s
demo_kubectl get pods,services -o wide
pod_ip=$(demo_kubectl get pods -l app=mk-web -o jsonpath='{.items[0].status.podIP}')
vip=$(demo_kubectl get service web -o jsonpath='{.spec.clusterIP}')
for ip in "$pod_ip" "$vip"; do
    [[ $ip =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || { echo "Expected an IPv4 address, got $ip" >&2; exit 1; }
done

probe() {
    local name=$1 url=$2 reply attempt
    for ((attempt=1; attempt<=12; attempt++)); do
        if reply=$(demo_kubectl exec client -- wget -Y off -T 3 -qO- "$url") && [[ $reply == misokube-ok ]]; then
            printf 'PASS  %-12s %s -> %s\n' "$name" "$url" "$reply"
            return 0
        fi
        sleep 2
    done
    printf 'FAIL  %s %s (expected misokube-ok) %s\n' "$name" "$url" "$reply" >&2
    return 1
}

probe 'Pod IP' "http://$pod_ip:8080/"
probe 'ClusterIP' "http://$vip:80/"
probe 'Service DNS' 'http://web:80/'
