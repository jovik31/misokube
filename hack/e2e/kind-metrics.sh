#!/usr/bin/env bash
# The Tenant controller requires node metrics to choose workers. Use the same
# lab-only bootstrap for both native fixtures and the release rehearsal.
set -euo pipefail

context=$1
[[ "$context" == kind-?* ]] || { echo "Use a disposable kind context" >&2; exit 1; }
k() { kubectl --context "$context" "$@"; }

if [[ -z $(k -n kube-system get deployment metrics-server --ignore-not-found -o name) ]]; then
    k apply -f https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.8.0/components.yaml
    # kind uses self-signed kubelet certificates. Keep these options in the lab.
    k -n kube-system patch deployment metrics-server --type=json -p '[
      {"op":"add","path":"/spec/template/spec/hostNetwork","value":true},
      {"op":"replace","path":"/spec/template/spec/containers/0/args","value":[
        "--cert-dir=/tmp","--secure-port=4443","--kubelet-preferred-address-types=InternalIP,ExternalIP,Hostname",
        "--kubelet-use-node-status-port","--metric-resolution=15s","--kubelet-insecure-tls"
      ]},
      {"op":"replace","path":"/spec/template/spec/containers/0/ports/0/containerPort","value":4443}
    ]'
fi
k -n kube-system rollout status deployment/metrics-server --timeout=180s
k wait --for=condition=Available apiservice/v1beta1.metrics.k8s.io --timeout=90s
