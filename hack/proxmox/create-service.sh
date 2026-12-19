#!/usr/bin/env bash
# Create a self-contained HTTP demo in an existing tenant vCluster.
set -euo pipefail

usage() {
    cat <<'EOF'
Create and test an HTTP Service in a tenant vCluster.
Requires a tenant kubeconfig issued by the Tenant API. A Tenant manifest
such as config/examples/tenants/1.yaml only requests worker assignment.

Usage:
  create-service.sh --tenant NAME [--cleanup]
  create-service.sh --kubeconfig FILE [--context NAME] [--cleanup]
  create-service.sh --context NAME [--cleanup]

  --tenant NAME      Read $HOME/.kube/misokube/NAME.yaml from create-tenant.sh.
  --kubeconfig FILE  Use this tenant kubeconfig file and its current context.
  --context NAME     Select a tenant context in FILE or, without --kubeconfig,
                     in $KUBECONFIG or $HOME/.kube/config (kubectl defaults).
  --cleanup          Delete the demo Namespace after the checks, even on failure.
  -h, --help         Show this help.

Examples:
  ./hack/proxmox/create-service.sh --tenant blue --cleanup
  ./hack/proxmox/create-service.sh --kubeconfig /secure/blue.yaml
  ./hack/proxmox/create-service.sh --context blue-vcluster
EOF
}

bad_argument() {
    printf 'Error: %s\nRun create-service.sh --help for examples.\n' "$1" >&2
    exit 2
}

config=
tenant=
context=
cleanup=false
while (( $# )); do
    case $1 in
        -h|--help) usage; exit 0 ;;
        --tenant|--kubeconfig|--context)
            [[ -n ${2:-} && $2 != -* ]] || bad_argument "$1 requires a value."
            case $1 in
                --tenant)     [[ -z $tenant ]] || bad_argument "Duplicate --tenant."; tenant=$2 ;;
                --kubeconfig) [[ -z $config ]] || bad_argument "Duplicate --kubeconfig."; config=$2 ;;
                --context)    [[ -z $context ]] || bad_argument "Duplicate --context."; context=$2 ;;
            esac
            shift 2 ;;
        --cleanup) cleanup=true; shift ;;
        -*) bad_argument "Unknown option: $1" ;;
        *)
            # Keep the original file argument working for existing deployments.
            [[ -z $config && -n $1 ]] || bad_argument "Use --kubeconfig FILE for one tenant kubeconfig."
            echo "The positional path is deprecated. Use --kubeconfig FILE." >&2
            config=$1
            shift ;;
    esac
done

if [[ -n $tenant ]]; then
    [[ -z $config && -z $context ]] || bad_argument "Use --tenant alone or select a kubeconfig and context."
    [[ $tenant =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ && ${#tenant} -le 53 ]] ||
        bad_argument "Expected a tenant name such as blue."
    config=$HOME/.kube/misokube/$tenant.yaml
fi
if [[ -z $config && -z $context ]]; then
    echo "A tenant vCluster kubeconfig is required. Choose a target explicitly." >&2
    usage >&2
    exit 2
fi

kube=(kubectl)
if [[ -n $config ]]; then
    if [[ ! -f $config || ! -r $config || ! -s $config ]]; then
        printf 'Missing, empty or unreadable tenant kubeconfig: %s\n' "$config" >&2
        if [[ -n $tenant ]]; then
            bad_argument "Run as the user who provisioned $tenant, or use --kubeconfig FILE with the saved path."
        fi
        [[ $config != /* ]] || echo "A leading / selects a path from the filesystem root." >&2
        bad_argument "Use the kubeconfig returned by the Tenant API. Files in config/examples/tenants/ are Tenant manifests."
    fi
    if grep -Eq '^kind:[[:space:]]*Tenant([[:space:]]|$)' -- "$config"; then
        bad_argument "$config is a Tenant manifest. Use --kubeconfig with the vCluster credentials returned by the Tenant API."
    fi
    kube+=(--kubeconfig "$config")
fi
directory=$(cd -- "$(dirname -- "$0")" && pwd)
[[ -r $directory/service.yaml ]] || bad_argument "Place service.yaml next to create-service.sh."
for binary in kubectl openssl; do
    command -v "$binary" >/dev/null || bad_argument "Missing command: $binary"
done
image=${MISOKUBE_PROBE_IMAGE:-busybox:1.37.0}
[[ $image =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$ ]] || { echo "Invalid image reference" >&2; exit 2; }

# Pin the chosen context for discovery, writes and the cleanup command.
if [[ -n $context ]]; then
    "${kube[@]}" config get-contexts "$context" -o name >/dev/null ||
        bad_argument "Cannot select context '$context'. Check kubectl config get-contexts for this kubeconfig."
else
    context=$("${kube[@]}" config current-context) ||
        bad_argument "Cannot read the current context in $config. Supply a tenant kubeconfig and use --context NAME if needed."
fi
[[ -n $context ]] || bad_argument "Select a tenant context with --context NAME."
kube+=(--context "$context")
namespace="mk-demo-$(openssl rand -hex 5)"
tenant_kubectl() { "${kube[@]}" --request-timeout=150s "$@"; }
demo_kubectl() { tenant_kubectl -n "$namespace" "$@"; }

finish() {
    local status=$?
    if (( status != 0 )); then
        demo_kubectl get pods,services,endpointslices -o wide >&2 || true
        demo_kubectl get events --sort-by=.metadata.creationTimestamp >&2 || true
    fi
    if [[ $cleanup == true ]]; then
        if [[ $(tenant_kubectl get namespace "$namespace" -o jsonpath='{.metadata.uid}') != "$uid" ]]; then
            echo "Cannot confirm ownership of $namespace. Skipping deletion." >&2
            exit 1
        fi
        tenant_kubectl delete namespace "$namespace" --timeout=120s || exit 1
    else
        local command
        printf -v command '%q ' "${kube[@]}"
        printf 'Inspect: %s-n %q get pods,svc,endpointslices -o wide\n' "$command" "$namespace"
        printf 'Cleanup: %sdelete namespace %q\n' "$command" "$namespace"
    fi
    exit "$status"
}

echo "Tenant context: $context    Demo namespace: $namespace"
if ! resources=$("${kube[@]}" --request-timeout=15s api-resources --api-group=misokube.com -o name); then
    echo "API discovery failed for '$context'. Check the vCluster HTTPS NodePort, certificate and access." >&2
    exit 1
fi
if grep -qx 'tenants\.misokube\.com' <<< "$resources"; then
    bad_argument "Context '$context' exposes the host Tenant CRD. Select the tenant vCluster with --tenant, --kubeconfig or --context."
fi
uid=$(tenant_kubectl create namespace "$namespace" -o jsonpath='{.metadata.uid}')
[[ -n $uid ]] || { echo "Namespace creation returned no UID" >&2; exit 1; }
trap finish EXIT
sed "s|busybox:1[.]37[.]0|$image|g" "$directory/service.yaml" | demo_kubectl create -f -
demo_kubectl rollout status deployment/web --timeout=120s
demo_kubectl wait --for=condition=Ready pod/client --timeout=120s
demo_kubectl get pods,services -o wide
pod_ip=$(demo_kubectl get pods -l app=mk-web -o jsonpath='{.items[0].status.podIP}')
vip=$(demo_kubectl get service web -o jsonpath='{.spec.clusterIP}')
for ip in "$pod_ip" "$vip"; do
    [[ $ip =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || { echo "Expected an IPv4 address, got $ip" >&2; exit 1; }
done

probe() {
    local name=$1 url=$2 reply attempt
    for ((attempt=1; attempt<=12; attempt++)); do
        if reply=$(demo_kubectl exec client -- wget -Y off -T 3 -qO- "$url") && [[ $reply == misokube-ok ]]; then
            printf 'PASS  %-12s %s -> %s\n' "$name" "$url" "$reply"
            return 0
        fi
        sleep 2
    done
    printf 'FAIL  %s %s (expected misokube-ok) %s\n' "$name" "$url" "$reply" >&2
    return 1
}

probe 'Pod IP' "http://$pod_ip:8080/"
probe 'ClusterIP' "http://$vip:80/"
probe 'Service DNS' 'http://web:80/'
