#!/usr/bin/env bash
# Run from an admin workstation. The current kubectl context is never changed.
set -euo pipefail
umask 077

usage() {
    cat <<'EOF'
Usage:
  bash test-services.sh host HOST_CONTEXT
  bash test-services.sh tenants HOST_CONTEXT BLUE_NAME BLUE_CONFIG RED_NAME RED_CONFIG
  bash test-services.sh all HOST_CONTEXT BLUE_NAME BLUE_CONFIG RED_NAME RED_CONFIG

host     Verify the installed platform using a temporary host Tenant and Namespace.
tenants  Check two provisioned vClusters using temporary virtual Namespaces.
all      Run both checks. Set KUBECONFIG to the host admin file if necessary.
EOF
}

if [[ ${1:-} == --help ]]; then usage; exit 0; fi
case "${1:-}:$#" in
    host:2|tenants:6|all:6) ;;
    *) usage >&2; exit 2 ;;
esac
mode=$1
context=$2
[[ -n ${context//[[:space:]]/} ]] || { usage >&2; exit 2; }
hack=$(cd -- "$(dirname -- "$0")/.." && pwd)
for binary in kubectl python3 openssl; do
    command -v "$binary" >/dev/null || { echo "Missing command: $binary" >&2; exit 2; }
done
if [[ $mode != host ]]; then
    if [[ -z $3 || -z $5 || $3 == "$5" || ! -f $4 || ! -r $4 || ! -f $6 || ! -r $6 || $4 -ef $6 ]]; then
        echo "Supply two distinct vCluster release names and readable tenant kubeconfigs." >&2
        exit 2
    fi
fi

host_kubectl() { kubectl --context "$context" --request-timeout=15s "$@"; }
echo "Host context: $context"
host_kubectl get nodes -o wide -L misokube.com/vtep-ready,misokube.com/policy-ready
host_kubectl -n misokube-system get daemonset/daemon deployment/orchestrator deployment/tenant-api
host_kubectl get tenants.misokube.com

if [[ $mode != tenants ]]; then
    echo "Checking host admission, worker placement, cross-worker HTTP and DNS"
    bash "$hack/install/verify-production.sh" "$context"
fi
if [[ $mode != host ]]; then
    echo "Checking local and remote TCP/UDP, DNS, virtual API access and cross-tenant isolation"
    python3 -B "$hack/e2e/vcluster-service.py" --existing-cluster \
        --context "$context" --platform-namespace misokube-system \
        --blue-vcluster "$3" --blue-kubeconfig "$4" \
        --red-vcluster "$5" --red-kubeconfig "$6" \
        --probe-image "${MISOKUBE_ECHO_IMAGE:-python:3.12-alpine}"
fi
echo "PASS  $mode checks completed"
