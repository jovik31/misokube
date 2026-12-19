#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || -z "$1" ]]; then
    printf '%s\n' 'Usage: package-chart.sh OUTPUT_DIRECTORY' >&2
    exit 2
fi

root=$(cd -- "$(dirname -- "$0")/../.." && pwd)
destination=$1
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
chart="$stage/misokube"
mkdir -p "$chart/files" "$chart/crds" "$chart/templates" "$destination"
# A local values override, kubeconfig or token must never enter a published chart.
source_chart="$root/charts/misokube"
cp "$source_chart"/{Chart.yaml,README.md,values.yaml,values.schema.json} "$chart/"
cp "$source_chart"/templates/{endpoints.yaml,platform.yaml,NOTES.txt} "$chart/templates/"

cp "$root/config/crd/bases/misokube.com_tenants.yaml" "$chart/crds/"
cp "$root/config/cluster/local_daemon.yaml" "$chart/files/runtime.yaml"
cp "$root/config/admission/vcluster-namespace.yaml" "$chart/files/"
cp "$root/config/admission/vcluster-services.yaml" "$chart/files/"
cp "$root/config/rbac/daemon/role.yaml" "$chart/files/daemon-role.yaml"
cp "$root/config/rbac/orchestrator/role.yaml" "$chart/files/orchestrator-role.yaml"
tenant_api="$root/tenant-api/tenant-api/deploy"
cp "$tenant_api/rbac.yaml" "$chart/files/tenant-api-rbac.yaml"
cp "$tenant_api/deployment.yaml" "$chart/files/tenant-api-deployment.yaml"
cp "$tenant_api/service.yaml" "$chart/files/tenant-api-service.yaml"

helm package "$chart" --destination "$destination"
