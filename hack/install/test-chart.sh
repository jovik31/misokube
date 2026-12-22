#!/usr/bin/env bash
# Run from the checkout with kubectl, Helm and PyYAML. No cluster or registry access.
set -euo pipefail

if [[ $# != 1 || -z "$1" ]]; then
    echo 'Usage: test-chart.sh NEW_PACKAGE_DIRECTORY' >&2
    exit 2
fi
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir -- "$1"
output=$(cd -- "$1" && pwd)
export MISOKUBE_POD_CIDR=10.244.0.0/16
export VCLUSTER_HOST_API_IP=10.80.1.10
export VCLUSTER_EXTERNAL_HOST=vclusters.example.invalid
unset MISOKUBE_HELM_CHART MISOKUBE_IMAGES_FILE MISOKUBE_IMAGE_PULL_SECRET MISOKUBE_RELEASE_SHA256
repo=docker.io/example/misokube
export MISOKUBE_DAEMON_IMAGE MISOKUBE_ORCHESTRATOR_IMAGE MISOKUBE_CNI_IMAGE MISOKUBE_TENANT_API_IMAGE
printf -v MISOKUBE_DAEMON_IMAGE '%s@sha256:%064d' "$repo" 1
printf -v MISOKUBE_ORCHESTRATOR_IMAGE '%s@sha256:%064d' "$repo" 2
printf -v MISOKUBE_CNI_IMAGE '%s@sha256:%064d' "$repo" 3
printf -v MISOKUBE_TENANT_API_IMAGE '%s@sha256:%064d' "$repo" 4
cat > "$work/helm-values.yaml" <<EOF
bootstrap: external
images:
  daemon: "$MISOKUBE_DAEMON_IMAGE"
  orchestrator: "$MISOKUBE_ORCHESTRATOR_IMAGE"
  cni: "$MISOKUBE_CNI_IMAGE"
  tenantAPI: "$MISOKUBE_TENANT_API_IMAGE"
network:
  clusterPodCIDR: "$MISOKUBE_POD_CIDR"
  kubernetesAPIIPv4: "$VCLUSTER_HOST_API_IP"
  tenantKubeconfigHost: "$VCLUSTER_EXTERNAL_HOST"
EOF
bash hack/install/package-chart.sh "$output"
charts=("$output"/misokube-*.tgz)
test "${#charts[@]}" -eq 1
chart=${charts[0]}
helm lint --strict --namespace misokube-system -f "$work/helm-values.yaml" "$chart"
# An upgrade with the original site file must produce the same workload
# templates, hook arguments and endpoint checksum as the new settings.
sed -e 's/clusterPodCIDR:/podCIDR:/' -e 's/kubernetesAPIIPv4:/hostAPIIPv4:/' \
    -e 's/tenantKubeconfigHost:/vclusterExternalHost:/' "$work/helm-values.yaml" > "$work/legacy.yaml"
for mode in automatic external; do
    for file in helm-values legacy; do
        helm template misokube "$chart" --namespace misokube-system --is-upgrade \
            -f "$work/$file.yaml" --set-string "bootstrap=$mode" > "$work/$file.render"
    done
    cmp "$work/helm-values.render" "$work/legacy.render"
done
helm template misokube "$chart" --namespace misokube-system -f "$work/helm-values.yaml" \
    -f charts/misokube/site.example.yaml --set-string bootstrap=automatic > "$work/example.yaml"
grep -q 'VCLUSTER_EXTERNAL_HOST: "tenants.example.org"' "$work/example.yaml"
grep -q 'VCLUSTER_HOST_API_IP: "192.0.2.10"' "$work/example.yaml"
for secret in "" "misokube-dockerhub"; do
    MISOKUBE_IMAGE_PULL_SECRET="$secret" make render-production > "$work/misokube.yaml"
    helm template misokube "$chart" --namespace misokube-system --include-crds \
        -f "$work/helm-values.yaml" --set-string imagePullSecret="$secret" > "$work/helm.yaml"
    MISOKUBE_IMAGE_PULL_SECRET="$secret" MISOKUBE_HELM_CHART="$chart" make render-helm > "$work/wrapper.yaml"
    cmp "$work/helm.yaml" "$work/wrapper.yaml"
    python3 hack/install/check-chart-parity.py "$work/misokube.yaml" "$work/helm.yaml"
done

reject() {
    if helm template misokube "$chart" -f "$work/helm-values.yaml" "$@" > "$work/rejected" 2>&1; then
        printf 'The chart accepted invalid settings: %s\n' "$*" >&2
        exit 1
    fi
}
reject --namespace default
reject --namespace misokube-system --set-string bootstrap=unknown
reject --namespace misokube-system --set-string bootstrap=automatic,secrets.tenantAPIAuth=other
for bad in images.daemon=example/daemon:latest network.kubernetesAPIIPv4=127.0.0.1 \
    network.clusterPodCIDR=invalid network.tenantKubeconfigHost=https://node:31202 imagePullSecret=invalid/name; do
    reject --namespace misokube-system --set-string "$bad"
done
for key in clusterPodCIDR kubernetesAPIIPv4 tenantKubeconfigHost; do
    reject --namespace misokube-system --set-string "network.$key="
    grep -Fq "Set network.$key" "$work/rejected"
done
for conflict in podCIDR=10.247.0.0/16 hostAPIIPv4=192.0.2.99 vclusterExternalHost=other.example.org; do
    reject --namespace misokube-system --set-string "network.$conflict"
    grep -Fq "conflicts with network.${conflict%%=*}" "$work/rejected"
done

# Test a local digest manifest and a fully pinned public release bundle.
cat > "$work/images.json" <<EOF
{"repository":"example/misokube","digests":{
    "daemon":"${MISOKUBE_DAEMON_IMAGE#*@}","orchestrator":"${MISOKUBE_ORCHESTRATOR_IMAGE#*@}",
    "cni":"${MISOKUBE_CNI_IMAGE#*@}","tenant-api":"${MISOKUBE_TENANT_API_IMAGE#*@}"}}
EOF
unset MISOKUBE_DAEMON_IMAGE MISOKUBE_ORCHESTRATOR_IMAGE MISOKUBE_CNI_IMAGE MISOKUBE_TENANT_API_IMAGE
MISOKUBE_IMAGES_FILE="$work/images.json" make render-helm > "$work/source.yaml"
helm template misokube "$chart" --namespace misokube-system --include-crds \
    -f "$work/helm-values.yaml" > "$work/public.yaml"
cmp "$work/source.yaml" "$work/public.yaml"

python3 -B hack/install/check-release-bundle.py "$chart" "$work/images.json"
python3 -B hack/install/test_publish_oci.py
python3 -B hack/e2e/test_orchestrator_rollout.py
