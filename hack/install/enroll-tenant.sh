#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 3 || -z "$1" ]]; then
    printf '%s\n' 'Usage: enroll-tenant.sh CONTEXT TENANT_API_NAMESPACE TENANT' >&2
    exit 2
fi

context=$1
api_namespace=$2
tenant=$3
label='^[a-z0-9]([-a-z0-9]*[a-z0-9])?$'
if ! [[ "$api_namespace" =~ $label && ${#api_namespace} -le 63 &&
        "$tenant" =~ $label && ${#tenant} -le 53 && "$tenant" != default &&
        "$tenant" != system && "$tenant" != kube-* && "misokube-$tenant" != "$api_namespace" ]]; then
    printf '%s\n' 'Use a valid API namespace and a non-reserved tenant name of up to 53 characters' >&2
    exit 2
fi

namespace=misokube-"$tenant"
kubectl --context "$context" -n "$api_namespace" get serviceaccount tenant-api -o name >/dev/null
kubectl --context "$context" get clusterrole misokube-tenant-api-provisioner -o name >/dev/null
current=$(kubectl --context "$context" get namespace "$namespace" --ignore-not-found \
    -o 'jsonpath={.metadata.resourceVersion}{"|"}{.metadata.labels.misokube\.com/managed}{"|"}{.metadata.labels.misokube\.com/tenant}{"|"}{.metadata.annotations.misokube\.com/vcluster}{"|"}{.metadata.labels.pod-security\.kubernetes\.io/enforce}{"|"}{.metadata.deletionTimestamp}')

level=baseline
if [[ -n "$current" ]]; then
    IFS='|' read -r resource_version managed bound release policy deletion <<< "$current"
    if [[ "$bound" != "$tenant" || -n "$deletion" || "$release" != "$tenant" || ( -n "$managed" && "$managed" != true ) ]]; then
        printf '%s is terminating or lacks a matching immutable tenant and vCluster registration\n' "$namespace" >&2
        exit 1
    fi
    if [[ "$policy" == restricted ]]; then
        level=restricted
    fi
    if [[ "$managed" != true || "$policy" != "$level" ]]; then
        kubectl --context "$context" patch namespace "$namespace" --type=merge \
            -p "{\"metadata\":{\"resourceVersion\":\"$resource_version\",\"labels\":{\"misokube.com/managed\":\"true\",\"pod-security.kubernetes.io/enforce\":\"$level\"}}}"
    fi
else
    kubectl --context "$context" create -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: $namespace
  labels:
    misokube.com/managed: "true"
    misokube.com/tenant: $tenant
    pod-security.kubernetes.io/enforce: baseline
  annotations:
    misokube.com/vcluster: $tenant
EOF
fi

kubectl --context "$context" apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: misokube-tenant-api-provisioner
  namespace: $namespace
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: misokube-tenant-api-provisioner
subjects:
  - kind: ServiceAccount
    name: tenant-api
    namespace: $api_namespace
EOF
