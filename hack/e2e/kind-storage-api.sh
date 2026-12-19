#!/usr/bin/env bash
set -euo pipefail

context=$1
k() { kubectl --context "$context" "$@"; }
deployment=deployment/local-path-provisioner
if [[ -z "$(k -n local-path-storage get "$deployment" --ignore-not-found -o name)" ]]; then
    exit 0
fi

# The kind storage controller runs outside the host network. Give it the
# direct API address so it can bind claims without the guarded API VIP.
endpoint=$(k -n default get endpointslice -l kubernetes.io/service-name=kubernetes \
    -o jsonpath='{.items[0].endpoints[0].addresses[0]}{" "}{.items[0].ports[0].port}')
read -r address port <<< "$endpoint"
[[ -n "$address" && -n "$port" ]]
k -n local-path-storage set env "$deployment" \
    KUBERNETES_SERVICE_HOST="$address" KUBERNETES_SERVICE_PORT="$port"
