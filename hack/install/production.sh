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

case "${MISOKUBE_KUBE_PROXY_MODE:-auto}" in
    auto|iptables|nftables) ;;
    none)
        flows=${MISOKUBE_SERVICE_TENANT_FLOW_LIMIT:-8192}
        reservations=${MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT:-16384}
        if [[ ! $flows =~ ^[1-9][0-9]{0,4}$ || ! $reservations =~ ^[1-9][0-9]{0,5}$ ]] ||
            (( flows > 65535 || reservations > 131071 || reservations < flows )); then
            echo 'MISOKUBE_SERVICE_TENANT_FLOW_LIMIT must be 1..65535 and MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT must be between that value and 131071' >&2
            exit 2
        fi
        metrics_port=${MISOKUBE_SERVICE_METRICS_PORT:-0}
        if [[ ! $metrics_port =~ ^(0|[1-9][0-9]{3,4})$ ]] ||
            (( metrics_port != 0 && (metrics_port < 1024 || metrics_port > 65535) )); then
            echo 'MISOKUBE_SERVICE_METRICS_PORT must be 0 (disabled) or 1024..65535' >&2
            exit 2
        fi
        ;;
    *) echo 'MISOKUBE_KUBE_PROXY_MODE must be auto, iptables, nftables or none' >&2; exit 2 ;;
esac

root=$(cd -- "$(dirname -- "$0")/../.." && pwd)
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT

# Snapshot the verified chart and its manifests before any cluster access.
settings=$(python3 -B "$root/hack/install/release_bundle.py" stage "$stage" "$mode")
while IFS='=' read -r name image; do
    if [[ -n "$name" ]]; then export "$name=$image"; fi
done <<< "$settings"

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
    kubectl --context "$context" apply -f "$stage/namespace.yaml" -f "$stage/misokube.com_tenants.yaml"
    kubectl --context "$context" wait --for=condition=Established crd/tenants.misokube.com --timeout=90s
    kubectl --context "$context" apply -f "$stage/default-tenant.yaml"
}

if [[ "$mode" == bootstrap ]]; then
    bootstrap "$2"
    exit 0
fi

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
    chart="$stage/release.tgz"
    options=(
        --namespace misokube-system
        --set-string bootstrap=external
        --set-string "images.daemon=$MISOKUBE_DAEMON_IMAGE"
        --set-string "images.orchestrator=$MISOKUBE_ORCHESTRATOR_IMAGE"
        --set-string "images.cni=$MISOKUBE_CNI_IMAGE"
        --set-string "images.tenantAPI=$MISOKUBE_TENANT_API_IMAGE"
        --set-string "network.clusterPodCIDR=$MISOKUBE_POD_CIDR"
        --set-string "network.kubeProxyMode=${MISOKUBE_KUBE_PROXY_MODE:-auto}"
        --set-string "network.kubernetesAPIIPv4=$VCLUSTER_HOST_API_IP"
        --set-string "network.tenantKubeconfigHost=$VCLUSTER_EXTERNAL_HOST"
        --set-string "imagePullSecret=${MISOKUBE_IMAGE_PULL_SECRET:-}"
    )
    if [[ ${MISOKUBE_KUBE_PROXY_MODE:-auto} == none ]]; then
        options+=(--set "network.serviceTenantFlowLimit=$flows,network.serviceTenantReservationLimit=$reservations")
        if (( metrics_port )); then
            options+=(--set "network.serviceMetricsPort=$metrics_port")
        fi
    fi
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

cat > "$stage/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: misokube-system
resources:
  - namespace.yaml
  - misokube.com_tenants.yaml
  - daemon-role.yaml
  - orchestrator-role.yaml
  - runtime.yaml
  - tenant-api-rbac.yaml
  - tenant-api-deployment.yaml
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

if [[ ${MISOKUBE_KUBE_PROXY_MODE:-auto} == none ]]; then
    cat >> "$stage/kustomization.yaml" <<EOF
  - target:
      group: apps
      version: v1
      kind: "DaemonSet|Deployment"
      name: "daemon|orchestrator|tenant-api"
    patch: |-
      - op: add
        path: /spec/template/spec/containers/0/env/-
        value: {name: KUBERNETES_SERVICE_HOST, value: "$VCLUSTER_HOST_API_IP"}
      - op: add
        path: /spec/template/spec/containers/0/env/-
        value: {name: KUBERNETES_SERVICE_PORT, value: "6443"}
  - target:
      group: apps
      version: v1
      kind: DaemonSet
      name: daemon
    patch: |-
      - op: add
        path: /spec/template/spec/containers/0/env/-
        value: {name: MISOKUBE_KUBE_PROXY_MODE, value: "none"}
      - op: add
        path: /spec/template/spec/containers/0/env/-
        value: {name: MISOKUBE_SERVICE_TENANT_FLOW_LIMIT, value: "$flows"}
      - op: add
        path: /spec/template/spec/containers/0/env/-
        value: {name: MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT, value: "$reservations"}
      - op: add
        path: /spec/template/spec/containers/0/startupProbe
        value:
          exec:
            command: ["/daemon", "--check-live"]
          periodSeconds: 5
          timeoutSeconds: 2
          failureThreshold: 36
          terminationGracePeriodSeconds: 2
      - op: add
        path: /spec/template/spec/containers/0/livenessProbe
        value:
          exec:
            command: ["/daemon", "--check-live"]
          periodSeconds: 5
          timeoutSeconds: 2
          failureThreshold: 3
          terminationGracePeriodSeconds: 2
EOF
    if (( metrics_port )); then
        cat >> "$stage/kustomization.yaml" <<EOF
      - op: add
        path: /spec/template/spec/containers/0/env/-
        value: {name: MISOKUBE_SERVICE_METRICS_PORT, value: "$metrics_port"}
EOF
    fi
fi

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
    cat "$stage/platform-admission.yaml"
    printf '\n---\n'
    kubectl kustomize "$stage"
    for manifest in "$stage/vcluster-namespace.yaml" \
        "$stage/vcluster-services.yaml" "$stage/default-tenant.yaml"; do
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
