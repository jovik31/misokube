#!/usr/bin/env bash
set -euo pipefail

usage() {
    printf '%s\n' 'Usage: production.sh render | render-helm | bootstrap CONTEXT | apply CONTEXT | install-helm CONTEXT' >&2
    exit 2
}

mode=${1:-}
case "$mode" in
    render|render-helm) [[ $# == 1 ]] || usage ;;
    bootstrap|apply|install-helm) [[ $# == 2 && -n "$2" ]] || usage ;;
    *) usage ;;
esac

root=$(cd -- "$(dirname -- "$0")/../.." && pwd)
crd="$root/config/crd/bases/misokube.com_tenants.yaml"
tenant_api="$root/tenant-api/tenant-api/deploy"

if [[ "$mode" != render && "$mode" != render-helm ]]; then
    legacy_daemon=$(kubectl --context "$2" -n default get daemonset daemon --ignore-not-found \
        -o 'jsonpath={.spec.template.spec.serviceAccountName}')
    if [[ "$legacy_daemon" == daemon-service-account ]]; then
        printf '%s\n' 'Migrate the existing MisoKube installation in default before installing in misokube-system.' >&2
        exit 1
    fi
fi

bootstrap() {
    local context=$1
    kubectl --context "$context" apply -f "$root/config/production/namespace.yaml" -f "$crd"
    kubectl --context "$context" wait --for=condition=Established crd/tenants.misokube.com --timeout=90s
    kubectl --context "$context" apply -f "$tenant_api/default-tenant.yaml"
}

if [[ "$mode" == bootstrap ]]; then
    bootstrap "$2"
    exit 0
fi

if [[ -n ${MISOKUBE_IMAGES_FILE:-} ]]; then
    # Only the four fixed keys and validated references leave the JSON reader.
    settings=$(python3 -B "$root/hack/install/dockerhub.py" "$MISOKUBE_IMAGES_FILE")
    while IFS='=' read -r name image; do
        if [[ -n ${!name:-} && ${!name} != "$image" ]]; then
            echo "$name conflicts with MISOKUBE_IMAGES_FILE" >&2
            exit 2
        fi
        export "$name=$image"
    done <<< "$settings"
fi

for variable in MISOKUBE_DAEMON_IMAGE MISOKUBE_ORCHESTRATOR_IMAGE MISOKUBE_CNI_IMAGE MISOKUBE_TENANT_API_IMAGE; do
    if ! [[ ${!variable:-} =~ ^[a-zA-Z0-9._:/-]+@sha256:[a-f0-9]{64}$ ]]; then
        printf '%s must specify an image by SHA-256 digest\n' "$variable" >&2
        exit 2
    fi
done

export MISOKUBE_POD_CIDR VCLUSTER_HOST_API_IP VCLUSTER_EXTERNAL_HOST
python3 - <<'PY'
import ipaddress
import os
import re
import sys

external = os.environ.get("VCLUSTER_EXTERNAL_HOST", "")
label = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
if len(external) > 253 or not all(re.fullmatch(label, part) for part in external.split(".")):
    sys.exit("VCLUSTER_EXTERNAL_HOST must be a DNS name or IPv4 address")

try:
    ipaddress.IPv4Network(os.environ.get("MISOKUBE_POD_CIDR", ""))
except ValueError:
    sys.exit("MISOKUBE_POD_CIDR must specify the cluster-wide IPv4 Pod CIDR")

try:
    host_api = ipaddress.IPv4Address(os.environ.get("VCLUSTER_HOST_API_IP", ""))
    if host_api.is_loopback or host_api.is_link_local or host_api.is_multicast or host_api.is_unspecified:
        raise ValueError
except ValueError:
    sys.exit("VCLUSTER_HOST_API_IP must specify the reachable IPv4 address of the host API")
PY

stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT

if [[ -n ${MISOKUBE_IMAGE_PULL_SECRET:-} ]] &&
    [[ ! $MISOKUBE_IMAGE_PULL_SECRET =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ || ${#MISOKUBE_IMAGE_PULL_SECRET} -gt 63 ]]; then
    echo 'MISOKUBE_IMAGE_PULL_SECRET must be a DNS label of up to 63 characters' >&2
    exit 2
fi

prepare_install() {
    local context=$1
    bash "$root/hack/install/preflight.sh" "$context" "$MISOKUBE_POD_CIDR"
    kubectl --context "$context" -n misokube-system get secret \
        misokube-webhook-tls tenant-api-tls tenant-api-auth ${MISOKUBE_IMAGE_PULL_SECRET:+"$MISOKUBE_IMAGE_PULL_SECRET"} -o name >&2
    bootstrap "$context"
}

if [[ "$mode" == render-helm || "$mode" == install-helm ]]; then
    chart=${MISOKUBE_HELM_CHART:-}
    if [[ -z "$chart" ]]; then
        bash "$root/hack/install/package-chart.sh" "$stage" >&2
        charts=("$stage"/misokube-*.tgz)
        chart=${charts[0]}
    fi
    if [[ ! -f "$chart" || ! -r "$chart" || "$chart" != *.tgz ]]; then
        echo 'MISOKUBE_HELM_CHART must point to a readable local chart package (.tgz)' >&2
        exit 2
    fi
    options=(
        --namespace misokube-system
        --set-string "images.daemon=$MISOKUBE_DAEMON_IMAGE"
        --set-string "images.orchestrator=$MISOKUBE_ORCHESTRATOR_IMAGE"
        --set-string "images.cni=$MISOKUBE_CNI_IMAGE"
        --set-string "images.tenantAPI=$MISOKUBE_TENANT_API_IMAGE"
        --set-string "network.podCIDR=$MISOKUBE_POD_CIDR"
        --set-string "network.hostAPIIPv4=$VCLUSTER_HOST_API_IP"
        --set-string "network.vclusterExternalHost=$VCLUSTER_EXTERNAL_HOST"
        --set-string "imagePullSecret=${MISOKUBE_IMAGE_PULL_SECRET:-}"
    )
    # Check the package and values before writing any bootstrap resources.
    helm template misokube "$chart" --include-crds "${options[@]}" > "$stage/rendered.yaml"
    if [[ "$mode" == render-helm ]]; then
        cat "$stage/rendered.yaml"
    else
        prepare_install "$2"
        helm --kube-context "$2" upgrade --install misokube "$chart" --skip-crds \
            --wait --timeout 5m "${options[@]}"
    fi
    exit 0
fi

cp "$root/config/production/namespace.yaml" "$stage/namespace.yaml"
cp "$crd" "$stage/tenants.yaml"
cp "$root/config/rbac/daemon/role.yaml" "$stage/daemon-rbac.yaml"
cp "$root/config/rbac/orchestrator/role.yaml" "$stage/orchestrator-rbac.yaml"
cp "$root/config/cluster/local_daemon.yaml" "$stage/runtime.yaml"
cp "$tenant_api/rbac.yaml" "$stage/tenant-api-rbac.yaml"
cp "$tenant_api/deployment.yaml" "$stage/tenant-api.yaml"
cp "$tenant_api/service.yaml" "$stage/tenant-api-service.yaml"

cat > "$stage/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: misokube-system
resources:
  - namespace.yaml
  - tenants.yaml
  - daemon-rbac.yaml
  - orchestrator-rbac.yaml
  - runtime.yaml
  - tenant-api-rbac.yaml
  - tenant-api.yaml
  - tenant-api-service.yaml
images:
  - name: localhost/misokube/daemon
    newName: "${MISOKUBE_DAEMON_IMAGE%@*}"
    digest: "${MISOKUBE_DAEMON_IMAGE##*@}"
  - name: localhost/misokube/orchestrator
    newName: "${MISOKUBE_ORCHESTRATOR_IMAGE%@*}"
    digest: "${MISOKUBE_ORCHESTRATOR_IMAGE##*@}"
  - name: localhost/misokube/cni
    newName: "${MISOKUBE_CNI_IMAGE%@*}"
    digest: "${MISOKUBE_CNI_IMAGE##*@}"
  - name: localhost/misokube/tenant-api
    newName: "${MISOKUBE_TENANT_API_IMAGE%@*}"
    digest: "${MISOKUBE_TENANT_API_IMAGE##*@}"
configMapGenerator:
  - name: tenant-api-endpoints
    literals:
      - VCLUSTER_EXTERNAL_HOST=$VCLUSTER_EXTERNAL_HOST
      - VCLUSTER_HOST_API_IP=$VCLUSTER_HOST_API_IP
patches:
  - patch: |
      apiVersion: apps/v1
      kind: DaemonSet
      metadata:
        name: daemon
      spec:
        template:
          spec:
            containers:
              - name: daemon
                env:
                  - name: CLUSTER_POD_CIDR
                    value: "$MISOKUBE_POD_CIDR"
  - patch: |
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: tenant-api
      spec:
        template:
          spec:
            containers:
              - name: tenant-api
                imagePullPolicy: IfNotPresent
EOF

if [[ -n ${MISOKUBE_IMAGE_PULL_SECRET:-} ]]; then
    # One Pod-level reference also covers the DaemonSet's CNI init container.
    cat >> "$stage/kustomization.yaml" <<EOF
  - target:
      group: apps
      version: v1
      kind: "DaemonSet|Deployment"
      name: "daemon|orchestrator|tenant-api"
    patch: |-
      - op: add
        path: /spec/template/spec/imagePullSecrets
        value:
          - name: "$MISOKUBE_IMAGE_PULL_SECRET"
EOF
fi

# Keep cluster-scoped kinds that are unknown to older Kustomize versions out of
# its namespace transformer.
{
    kubectl kustomize "$stage"
    for manifest in "$root/config/admission/vcluster-namespace.yaml" \
        "$root/config/admission/vcluster-services.yaml" "$tenant_api/default-tenant.yaml"; do
        printf '%s\n' '---'
        cat "$manifest"
    done
} > "$stage/rendered.yaml"
if [[ "$mode" == render ]]; then
    cat "$stage/rendered.yaml"
else
    prepare_install "$2"
    kubectl --context "$2" apply -f "$stage/rendered.yaml"
fi
