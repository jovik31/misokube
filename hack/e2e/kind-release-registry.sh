#!/usr/bin/env bash
set -euo pipefail

cluster=${1:-}
port=${2:-5005}
node=${3:-}
if ! [[ "$cluster" =~ ^[a-z0-9][a-z0-9-]*$ && "$port" =~ ^[1-9][0-9]{0,4}$ && "$port" -le 65535 && $# -le 3 ]]; then
    printf '%s\n' 'Usage: kind-release-registry.sh CLUSTER [PORT [NODE]]' >&2
    exit 2
fi

if [[ -n "$node" ]]; then
    label=$(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.cluster"}}' "$node")
    [[ "$label" == "$cluster" ]] || { printf '%s does not belong to %s\n' "$node" "$cluster" >&2; exit 1; }
    nodes=$node
else
    nodes=$(kind get nodes --name "$cluster")
fi
[[ -n "$nodes" ]] || { printf 'kind cluster %s has no nodes\n' "$cluster" >&2; exit 1; }
registry=misokube-release-registry
address=localhost:"$port"
if docker inspect "$registry" >/dev/null 2>&1; then
    mapping=$(docker inspect -f '{{range index .HostConfig.PortBindings "5000/tcp"}}{{.HostIp}}:{{.HostPort}}{{end}}' "$registry")
    if [[ "$mapping" != "127.0.0.1:$port" ]]; then
        printf '%s is configured for a different host address or port\n' "$registry" >&2
        exit 1
    fi
    if [[ $(docker inspect -f '{{.State.Running}}' "$registry") != true ]]; then
        docker start "$registry" >/dev/null
    fi
else
    docker run -d --name "$registry" --restart unless-stopped \
        --publish "127.0.0.1:$port:5000" \
        --volume misokube-release-registry-data:/var/lib/registry \
        registry:3@sha256:29172d09b5bc18e830ee72cb587f969766f6305b479daacab52575e1bbc27469 >/dev/null
fi
if [[ $(docker inspect -f '{{json .NetworkSettings.Networks.kind}}' "$registry") == null ]]; then
    docker network connect kind "$registry"
fi

node_path="/etc/containerd/certs.d/$address"
host_config=$(printf '[host."http://%s:5000"]\n  capabilities = ["pull", "resolve"]' "$registry")
while IFS= read -r node; do
    if docker exec "$node" test -f "$node_path/hosts.toml"; then
        existing=$(docker exec "$node" cat "$node_path/hosts.toml")
        if [[ "$existing" != "$host_config" ]]; then
            printf '%s already has a different registry mapping for %s\n' "$node" "$address" >&2
            exit 1
        fi
    else
        docker exec "$node" mkdir -p "$node_path"
        printf '%s\n' "$host_config" |
            docker exec -i "$node" sh -c 'cat > "$1/hosts.toml"' sh "$node_path"
    fi
done <<< "$nodes"

kubectl --context "kind-$cluster" apply -f - <<EOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: local-registry-hosting
  namespace: kube-public
data:
  localRegistryHosting.v1: |
    host: "$address"
    help: "https://kind.sigs.k8s.io/docs/user/local-registry/"
EOF
printf 'Registry available to %s at %s\n' "$cluster" "$address"
