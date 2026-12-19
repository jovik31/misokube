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
for tenant in "$@"; do
    request --max-time 240 --header @"$stage/header" --header 'Content-Type: application/json' \
        --data "{\"name\":\"$tenant\",\"zones\":3}" --output "$stage/$tenant.json" \
        "https://$host:$port/tenant" &
    pids+=("$!")
done
failed=0
for request_pid in "${pids[@]}"; do
    wait "$request_pid" || failed=1
done
if [[ "$failed" == 1 ]]; then
    kubectl --context "$context" -n "$platform" logs deployment/tenant-api --tail=30 >&2
    exit 1
fi

for tenant in "$@"; do
    python3 - "$stage/$tenant.json" "$stage/$tenant.kubeconfig" <<'PY'
import json
from pathlib import Path
import sys

result = json.loads(Path(sys.argv[1]).read_text())
Path(sys.argv[2]).write_text(result["kubeconfig"])
print(f'{result["tenant"]} assigned {result["endpoint"]}')
PY
    connected=false
    for ((attempt=0; attempt<12; attempt++)); do
        if kubectl --kubeconfig "$stage/$tenant.kubeconfig" --request-timeout=3s \
            get namespace kube-system -o name > "$stage/access.log" 2>&1; then
            connected=true
            break
        fi
        sleep 2
    done
    if [[ "$connected" != true ]]; then
        cat "$stage/access.log" >&2
        exit 1
    fi
    install -m 0600 "$stage/$tenant.kubeconfig" "$destination/$tenant.kubeconfig"
done
