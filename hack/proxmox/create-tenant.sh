#!/usr/bin/env bash
# Provision one new vCluster through the installed MisoKube Tenant API.
set -euo pipefail
umask 077

usage() {
    echo 'Usage: bash create-tenant.sh --context HOST_CONTEXT --tenant NAME [--workers N]'
    echo 'Defaults: 2 workers, TENANT_API_CA=/secure/tenant-api/ca.crt, TENANT_API_TOKEN_FILE=/secure/tenant-api/token'
    echo 'Writes ~/.kube/misokube/TENANT.yaml and checks the virtual API.'
}
context=
tenant=
workers=2
if [[ ${1:-} != -* ]] && (( $# == 2 || $# == 3 )); then
    set -- --context "$1" --tenant "$2" --workers "${3-2}"
fi
while (( $# )); do
    case $1 in
        -h|--help) usage; exit 0 ;;
        --context|--tenant|--workers)
            [[ -n ${2:-} && $2 != -* ]] || { echo "$1 requires a value" >&2; exit 2; }
            case $1 in
                --context) context=$2 ;;
                --tenant) tenant=$2 ;;
                --workers) workers=$2 ;;
            esac
            shift 2 ;;
        *) usage >&2; exit 2 ;;
    esac
done
if [[ -z ${context//[[:space:]]/} || ! $tenant =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ||
      ${#tenant} -gt 53 || $tenant == default || $tenant == system || $tenant == kube-* || ! $workers =~ ^[1-9][0-9]*$ ]]; then
    usage >&2
    exit 2
fi

ca=${TENANT_API_CA:-/secure/tenant-api/ca.crt}
token=${TENANT_API_TOKEN_FILE:-/secure/tenant-api/token}
for file in "$ca" "$token"; do
    [[ -f $file && -r $file && -s $file ]] || { echo "Missing or unreadable file: $file" >&2; exit 2; }
done
for binary in kubectl curl python3; do
    command -v "$binary" >/dev/null || { echo "Missing command: $binary" >&2; exit 2; }
done
directory=$HOME/.kube/misokube
config=$directory/$tenant.yaml
if [[ -e $config || -L $config ]]; then
    echo "Refusing to overwrite $config" >&2
    exit 1
fi

host_kubectl() { kubectl --context "$context" "$@"; }
# The API can upgrade an existing release. This demo is for fresh names only.
existing=$(host_kubectl get tenants.misokube.com "$tenant" --ignore-not-found -o name)
namespace=$(host_kubectl get namespace "misokube-$tenant" --ignore-not-found -o name)
if [[ -n $existing || -n $namespace ]]; then
    echo "Tenant $tenant or Namespace misokube-$tenant already exists. Inspect it before provisioning." >&2
    exit 1
fi

mkdir -p "$directory"
stage=$(mktemp -d "$directory/.provision.XXXXXXXX")
pid=
# Called by the EXIT trap.
# shellcheck disable=SC2317
cleanup() {
    if [[ -n $pid ]]; then
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    fi
    rm -rf -- "$stage"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
api="tenant-api.misokube-system.svc"
touch "$stage/forward.log"
kubectl --context "$context" -n misokube-system port-forward --address 127.0.0.1 \
    deployment/tenant-api :8080 >"$stage/forward.log" 2>&1 &
pid=$!
for ((attempt=0; attempt<30; attempt++)); do
    port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9][0-9]*\) ->.*/\1/p' "$stage/forward.log")
    if [[ -n $port ]] || ! kill -0 "$pid" 2>/dev/null; then break; fi
    sleep 1
done
if [[ -z $port ]]; then
    echo "Could not forward the Tenant API." >&2
    cat "$stage/forward.log" >&2
    exit 1
fi
request() {
    curl -q --silent --show-error --fail --noproxy '*' --cacert "$ca" \
        --resolve "$api:$port:127.0.0.1" "$@"
}
request --max-time 10 --output /dev/null "https://$api:$port/health"
hack=$(cd -- "$(dirname -- "$0")/.." && pwd)
echo "Enrolling $tenant on $context and requesting $workers worker(s). Provisioning can take several minutes."
bash "$hack/install/enroll-tenant.sh" "$context" misokube-system "$tenant"
set +x
printf 'Authorization: Bearer %s\n' "$(cat "$token")" |
    request --header @- --header 'Content-Type: application/json' \
        --data "{\"name\":\"$tenant\",\"zones\":$workers}" \
        --output "$stage/reply.json" "https://$api:$port/tenant"

python3 - "$stage/reply.json" "$tenant" >"$stage/config" <<'PY'
import json
import sys

with open(sys.argv[1]) as reply:
    data = json.load(reply)
name = sys.argv[2]
if data.get("tenant") != name or data.get("namespace") != "misokube-" + name:
    sys.exit("Unexpected tenant in the provisioning response")
config = data.get("kubeconfig")
if not isinstance(config, str) or not config.strip():
    sys.exit("Missing kubeconfig in the provisioning response")
sys.stdout.write(config)
PY
ln -T "$stage/config" "$config"
echo "Saved $config"
for ((attempt=0; attempt<12; attempt++)); do
    if kubectl --kubeconfig "$config" --request-timeout=5s get namespace kube-system -o name; then
        echo "PASS  $tenant virtual API is reachable"
        exit 0
    fi
    sleep 2
done
echo "Provisioned $tenant, but its API is unreachable. Check VCLUSTER_EXTERNAL_HOST and the HTTPS NodePort." >&2
# The lab driver can reuse this verified response after the network is fixed.
exit 3
