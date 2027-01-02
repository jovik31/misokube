#!/usr/bin/env bash
set -euo pipefail
umask 077

if [[ $# != 3 || "$1" != kind-* || ! "$2" =~ ^[a-z0-9][a-z0-9-]+$ ]]; then
    printf '%s\n' 'Usage: kind-vcluster-restore.sh DISPOSABLE_KIND_CONTEXT TENANT TENANT_KUBECONFIG' >&2
    exit 2
fi

context=$1
tenant=$2
namespace=misokube-$tenant
test_config=$3
workspace=$(mktemp -d)
marker="restore-check-$(openssl rand -hex 5)"
paused=false
k() { kubectl --context "$context" -n "$namespace" "$@"; }
v() { kubectl --kubeconfig "$test_config" --request-timeout=8s -n default "$@"; }
cleanup() {
    local failed=$?
    if "$paused"; then k scale "statefulset/$tenant" --replicas=1 || failed=1; fi
    if [[ -s "$workspace/original.tar" ]] && (( failed != 0 )); then
        printf 'Recovery snapshot retained in %s\n' "$workspace" >&2
    else
        rm -rf -- "$workspace"
    fi
    return "$failed"
}
trap cleanup EXIT

node=$(k get pod "$tenant-0" -o 'jsonpath={.spec.nodeName}')
[[ $(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.cluster"}}' "$node") == "${context#kind-}" ]]
[[ $(k get "statefulset/$tenant" -o 'jsonpath={.spec.replicas}') == 1 ]]
volume=$(k get pvc "data-$tenant-0" -o 'jsonpath={.spec.volumeName}')
directory=$(k get pv "$volume" -o 'jsonpath={.spec.hostPath.path}')
[[ "$directory" =~ ^/var/local-path-provisioner/pvc-[a-zA-Z0-9_-]+$ ]]

# The local-path volume keeps the control plane on this worker. Check its
# Pod source and API VIP grant while the host lease remains live, separately
# from the authenticated external NodePort requests made with v().
native_policy() {
    [[ ${MISOKUBE_KUBE_PROXY_MODE:-} == none ]] || return 0
    local phase=$1 agent attempt
    local -a host=(kubectl --context "$context" -n misokube-system --request-timeout=10s)
    if [[ $phase == active ]]; then
        pod_ip=$(k get pod "$tenant-0" -o 'jsonpath={.status.podIP}')
        [[ -n $pod_ip && $(k get service "$tenant" -o 'jsonpath={.spec.clusterIP}') == "$vip" ]]
    fi
    for ((attempt=0; attempt<24; attempt++)); do
        agent=$("${host[@]}" get pods -l app=daemon --field-selector "spec.nodeName=$node,status.phase=Running" -o name)
        if [[ -n $agent ]] && "${host[@]}" exec "$agent" -c daemon -- /daemon --service-status |
            PYTHONPATH="$(dirname "$0")" python3 -B -c '
import sys
from service_status import parse_status
status = parse_status(sys.stdin.read())
vip, ip, phase = sys.argv[1:]
expected = phase == "active"
ok = (status["leaseActive"] and (ip in status["sources"]) == expected
      and (vip in status["generations"]) == expected)
sys.exit(0 if ok else 1)
' "$vip" "$pod_ip" "$phase"; then
            printf 'Native API Pod source and Service grant %s with live lease on %s\n' "$phase" "$node"
            return 0
        fi
        sleep 2
    done
    printf 'Native API Pod source and Service grant did not become %s on %s\n' "$phase" "$node" >&2
    return 1
}

pause_vcluster() {
    k scale "statefulset/$tenant" --replicas=0
    paused=true
    k wait --for=delete "pod/$tenant-0" --timeout=120s
    native_policy withdrawn
}
resume_vcluster() {
    k scale "statefulset/$tenant" --replicas=1
    paused=false
    k wait --for=create "pod/$tenant-0" --timeout=120s
    k wait --for=condition=Ready "pod/$tenant-0" --timeout=180s
    native_policy active
    for ((attempt=0; attempt<24; attempt++)); do
        if v get namespace default -o name >/dev/null 2>&1; then return 0; fi
        sleep 2
    done
    printf '%s\n' 'The vCluster API did not become reachable after resume.' >&2
    return 1
}

if [[ ${MISOKUBE_KUBE_PROXY_MODE:-} == none ]]; then
    vip=$(k get service "$tenant" -o 'jsonpath={.spec.clusterIP}')
    native_policy active
fi
v create configmap "$marker" --from-literal=value=original
pause_vcluster
docker exec "$node" tar --numeric-owner -C "$directory" -cf - . > "$workspace/original.tar"
test -s "$workspace/original.tar"
resume_vcluster
v patch configmap "$marker" --type=merge -p '{"data":{"value":"changed"}}'
[[ $(v get configmap "$marker" -o 'jsonpath={.data.value}') == changed ]]
pause_vcluster
# Extract first, then switch the volumes' backing directory while no Pod is
# mounted. Rollback remains possible until the restored directory is in place.
docker exec -i "$node" /bin/sh -ec '
    target=$1
    stage=$(mktemp -d "${target}.restore.XXXXXX")
    saved=$(mktemp -d "${target}.previous.XXXXXX")
    rmdir "$saved"
    trap '\''if [ -d "$saved" ] && [ ! -d "$target" ]; then mv -- "$saved" "$target"; fi; rm -rf -- "$stage"'\'' EXIT
    tar --numeric-owner -C "$stage" -xf -
    mv -- "$target" "$saved"
    mv -- "$stage" "$target"
    rm -rf -- "$saved"
' sh "$directory" < "$workspace/original.tar"
resume_vcluster
[[ $(v get configmap "$marker" -o 'jsonpath={.data.value}') == original ]]
v delete configmap "$marker"
printf '%s\n' 'The vCluster control-plane PVC was restored and its pre-backup API state was recovered.'
