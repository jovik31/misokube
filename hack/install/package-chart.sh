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
cp "$root/charts/misokube/Chart.yaml" "$chart/"
python3 -B "$root/hack/install/release_bundle.py" package "$chart"

helm package "$chart" --destination "$destination"
