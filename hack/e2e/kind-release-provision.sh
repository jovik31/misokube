#!/usr/bin/env bash
set -euo pipefail

if [[ $# -lt 6 || "$1" != kind-* ]]; then
    printf '%s\n' 'Usage: kind-release-provision.sh KIND_CONTEXT PLATFORM_NAMESPACE CA_FILE TOKEN_FILE KUBECONFIG_DIR TENANT...' >&2
    exit 2
fi

context=$1
platform=$2
ca=$3
token=$4
destination=$5
shift 5

umask 077
mkdir -p "$destination"
root=$(cd -- "$(dirname -- "$0")/../.." && pwd)
stage=$(mktemp -d)
pid=
cleanup() {
    if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; fi
    rm -rf -- "$stage"
}
trap cleanup EXIT

host=tenant-api."$platform".svc
printf 'Authorization: Bearer %s\n' "$(cat "$token")" > "$stage/header"
kubectl --context "$context" -n "$platform" port-forward --address 127.0.0.1 \
    deployment/tenant-api :8080 > "$stage/forward.log" 2>&1 &
pid=$!
port=
for ((attempt=0; attempt<25; attempt++)); do
    port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9][0-9]*\) ->.*/\1/p' "$stage/forward.log")
    if [[ -n "$port" ]] || ! kill -0 "$pid" 2>/dev/null; then break; fi
    sleep 1
done
if [[ -z "$port" ]]; then
    cat "$stage/forward.log" >&2
    exit 1
fi

request() {
    curl -q --silent --show-error --fail --noproxy '*' --cacert "$ca" \
        --resolve "$host:$port:127.0.0.1" "$@"
}
request --max-time 10 "https://$host:$port/health"
printf '\n'

for tenant in "$@"; do
    bash "$root/hack/install/enroll-tenant.sh" "$context" "$platform" "$tenant"
done
pids=()
wait_for_batch() {
    local failed=0 request_pid
    for request_pid in "${pids[@]}"; do
        wait "$request_pid" || failed=1
    done
    if [[ "$failed" == 1 ]]; then
        kubectl --context "$context" -n "$platform" logs deployment/tenant-api --tail=30 >&2
        exit 1
    fi
    pids=()
}
for tenant in "$@"; do
    request --max-time 240 --header @"$stage/header" --header 'Content-Type: application/json' \
        --data "{\"name\":\"$tenant\",\"zones\":3}" --output "$stage/$tenant.json" \
        "https://$host:$port/tenant" &
    pids+=("$!")
    # Keep Helm installs and initial API readiness checks bounded even for ten tenants.
    if (( ${#pids[@]} == 3 )); then wait_for_batch; fi
done
wait_for_batch

# Only the operator's provisioning API uses the loopback port-forward. Test
# each virtual API from the runner through the worker's actual HTTPS NodePort.
for tenant in "$@"; do
    python3 "$root/hack/e2e/kind-nodeport.py" "$context" "$tenant" "$stage" >> "$stage/nodeport.jsonl"
    install -m 0600 "$stage/$tenant.kubeconfig" "$destination/$tenant.kubeconfig"
    printf '%s passed external HTTPS NodePort access and anonymous denial\n' "$tenant"
done
if [[ -n ${MISOKUBE_NODEPORT_EVIDENCE:-} ]]; then
    install -m 0600 "$stage/nodeport.jsonl" "$MISOKUBE_NODEPORT_EVIDENCE"
fi
