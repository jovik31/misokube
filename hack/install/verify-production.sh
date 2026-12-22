#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || -z "$1" ]]; then
    printf '%s\n' 'Usage: verify-production.sh CONTEXT' >&2
    exit 2
fi

context=$1
platform=misokube-system
image=${MISOKUBE_PROBE_IMAGE:-busybox:1.37.0}
probe="misokube-check-$(openssl rand -hex 5)"
workspace=$(mktemp -d)
tenant_created=false
namespace_created=false
k() { kubectl --context "$context" --request-timeout=130s "$@"; }
cleanup() {
    local failed=0
    if "$namespace_created"; then k delete namespace "$probe" --timeout=90s || failed=1; fi
    if "$tenant_created"; then k delete tenant "$probe" --timeout=30s || failed=1; fi
    rm -rf -- "$workspace"
    return "$failed"
}
trap cleanup EXIT

k -n "$platform" rollout status daemonset/daemon --timeout=120s
k -n "$platform" rollout status deployment/orchestrator --timeout=120s
k -n "$platform" rollout status deployment/tenant-api --timeout=120s
k -n kube-system rollout status deployment/coredns --timeout=120s

# Deployment rollout completion can precede deletion of the previous Pods.
# Wait only for draining replicas. Never filter them out of the verified list.
deadline=$((SECONDS+90))
while true; do
    k -n "$platform" get daemonsets,deployments,replicasets,pods -o json > "$workspace/rollout"
    draining=$(python3 -c 'import json,sys
print(sum(1 for obj in json.load(sys.stdin)["items"] if obj["kind"] == "Pod"
          and obj["metadata"].get("deletionTimestamp")
          and obj["metadata"].get("labels",{}).get("app") in ("daemon","orchestrator","tenant-api")))' < "$workspace/rollout")
    if (( draining == 0 || SECONDS >= deadline )); then break; fi
    sleep 2
done
python3 -B "$(dirname -- "$0")/verify_images.py" < "$workspace/rollout"

k create -f - <<EOF
apiVersion: misokube.com/v1
kind: Tenant
metadata:
  name: $probe
spec:
  zones: 2
EOF
tenant_created=true
k wait --for=condition=Assigned "tenant/$probe" --timeout=120s
k get tenant "$probe" -o json | python3 -c 'import json,sys; print(*json.load(sys.stdin)["status"]["assignedNodes"], sep="\n")' > "$workspace/workers"
mapfile -t workers < "$workspace/workers"
if (( ${#workers[@]} != 2 )); then
    printf '%s\n' 'Readiness check needs two assigned nodes.' >&2
    exit 1
fi
k create -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: $probe
  labels:
    misokube.com/managed: "true"
    misokube.com/tenant: $probe
    pod-security.kubernetes.io/enforce: baseline
EOF
namespace_created=true
# Exercise the admission policy on a Pod identified only by its Namespace.
# A generic API or webhook error must not count as a successful denial.
if denial=$(k -n "$probe" run policy-check --image="$image" --dry-run=server \
    --overrides '{"spec":{"tolerations":[{"operator":"Exists"}]}}' 2>&1) ||
    [[ "$denial" != *misokube-worker-eligibility* || "$denial" != *"denied request"* ]]; then
    printf 'Expected the worker policy to deny a wildcard toleration. Received %s\n' "$denial" >&2
    exit 1
fi
make_pod() {
    local name=$1 node=$2
    shift 2
    k -n "$probe" run "$name" --image="$image" --restart=Never --labels="app=$name" --command \
        --overrides "$(printf '{"spec":{"automountServiceAccountToken":false,"terminationGracePeriodSeconds":1,"nodeSelector":{"kubernetes.io/hostname":"%s"}}}' "$node")" -- "$@"
}
for worker in "${workers[@]}"; do
    hostname=$(k get node "$worker" -o 'jsonpath={.metadata.labels.kubernetes\.io/hostname}')
    [[ "$hostname" =~ ^[a-zA-Z0-9._-]+$ ]]
    printf '%s\n' "$hostname" >> "$workspace/hostnames"
done
mapfile -t hostnames < "$workspace/hostnames"
make_pod echo "${hostnames[0]}" sh -ec 'printf "ready\n" > /tmp/index.html; exec httpd -f -p 8080 -h /tmp'
make_pod client "${hostnames[1]}" sleep 600
k -n "$probe" create service clusterip echo --tcp=8080:8080
k -n "$probe" wait --for=condition=Ready pod/echo pod/client --timeout=120s
# Exercise UPDATE on a scheduled Pod as well as CREATE. Only a specific
# webhook denial counts, so a connection failure cannot pass the check.
k -n "$probe" annotate pod/client misokube.com/check=scheduled --dry-run=server
for key in misokube.com/tenant misokube.io/tenant; do
    for action in label annotate; do
        if denial=$(k -n "$probe" "$action" pod/client "$key=$probe" --dry-run=server 2>&1) ||
            [[ "$denial" != *"pods.misokube.com"*"denied the request"*"supplied tenant"* ]]; then
            printf 'Expected admission to reject Pod %s %s. Received %s\n' "$action" "$key" "$denial" >&2
            exit 1
        fi
    done
done
for name in echo client; do
    tenant=$(k -n "$probe" get pod "$name" -o "jsonpath={.spec.nodeSelector.misokube\\.com/tenant\\.$probe}")
    [[ "$tenant" == true ]]
    volatile_selector=$(k -n "$probe" get pod "$name" -o 'jsonpath={.spec.nodeSelector.misokube\.com/policy-ready}')
    [[ -z "$volatile_selector" ]]
    worker=$(k -n "$probe" get pod "$name" -o 'jsonpath={.spec.nodeName}')
    [[ $(k get node "$worker" -o 'jsonpath={.metadata.labels.misokube\.com/policy-ready}') == true ]]
    effects=$(k get node "$worker" -o 'jsonpath={.spec.taints[?(@.key=="misokube.com/policy-unavailable")].effect}')
    [[ "$effects" != *NoSchedule* ]]
done
edge_ip=$(k -n "$probe" get pod echo -o 'jsonpath={.status.podIP}')
observed_source=$(k -n "$probe" get pod client -o 'jsonpath={.spec.nodeName}')
observed_destination=$(k -n "$probe" get pod echo -o 'jsonpath={.spec.nodeName}')
[[ "$observed_source" == "${workers[1]}" && "$observed_destination" == "${workers[0]}" ]]

for address in "$edge_ip" "echo"; do
    result=
    for ((attempt=0; attempt<12; attempt++)); do
        if result=$(k -n "$probe" exec client -- wget -qO- -T 3 "http://$address:8080") && [[ "$result" == ready ]]; then
            break
        fi
        sleep 2
    done
    [[ "$result" == ready ]]
done
printf '%s\n' 'Cross-worker Pod IP, Service, DNS and tenant admission readiness passed.'
