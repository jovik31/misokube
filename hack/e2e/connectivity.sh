#!/usr/bin/env bash

set -Eeuo pipefail

KIND_CONTEXT="${KIND_CONTEXT:-kind-misokube-cluster}"
EXTERNAL_IP="${MISOKUBE_E2E_EXTERNAL_IP:-1.1.1.1}"
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"

TENANT_A="tenant-a"
TENANT_B="tenant-b"

TEST_GROUP_LABEL="misokube.com/test-group"

log() {
    printf '\n==> %s\n' "$*"
}

pass() {
    printf 'PASS: %s\n' "$*"
}

fail() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

k() {
    kubectl --context "$KIND_CONTEXT" "$@"
}

diagnostics() {
    printf '\n=== E2E diagnostics ===\n' >&2

    k get tenants -o wide >&2 || true

    k get nodes \
        -L misokube.com/tenant.tenant-a \
        -L misokube.com/tenant.tenant-b \
        -L misokube.com/vtep-ready \
        >&2 || true

    k get pods -A -l "$TEST_GROUP_LABEL" -o wide >&2 || true

    k -n kube-system get svc kube-dns -o wide >&2 || true
}

on_exit() {
    status=$?

    trap - EXIT
    set +e

    if [[ $status -ne 0 ]]; then
        diagnostics
    fi

    exit "$status"
}

trap on_exit EXIT

pod_node() {
    k -n "$(pod_namespace "$1")" get pod "$1" \
        -o jsonpath='{.spec.nodeName}'
}

pod_ip() {
    k -n "$(pod_namespace "$1")" get pod "$1" \
        -o jsonpath='{.status.podIP}'
}

pod_namespace() {
    case "$1" in
        tenant-a-*) printf '%s' misokube-tenant-a ;;
        tenant-b-*) printf '%s' misokube-tenant-b ;;
        *) fail "cannot determine Namespace for test Pod $1" ;;
    esac
}

pods_for_tenant() {
    k -n "misokube-$1" get pods \
        -l "${TEST_GROUP_LABEL}=$1" \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' |
        sort
}

unique_node_count() {
    local pod

    for pod in "$@"; do
        pod_node "$pod"
        printf '\n'
    done |
        sort -u |
        wc -l
}

find_same_node_pair() {
    local pods=("$@")
    local i
    local j
    local left_node
    local right_node

    for ((i = 0; i < ${#pods[@]}; i++)); do
        left_node="$(pod_node "${pods[$i]}")"

        for ((j = i + 1; j < ${#pods[@]}; j++)); do
            right_node="$(pod_node "${pods[$j]}")"

            if [[ "$left_node" == "$right_node" ]]; then
                printf '%s %s\n' \
                    "${pods[$i]}" \
                    "${pods[$j]}"

                return 0
            fi
        done
    done

    return 1
}

find_cross_node_pair() {
    local pods=("$@")
    local i
    local j
    local left_node
    local right_node

    for ((i = 0; i < ${#pods[@]}; i++)); do
        left_node="$(pod_node "${pods[$i]}")"

        for ((j = i + 1; j < ${#pods[@]}; j++)); do
            right_node="$(pod_node "${pods[$j]}")"

            if [[ "$left_node" != "$right_node" ]]; then
                printf '%s %s\n' \
                    "${pods[$i]}" \
                    "${pods[$j]}"

                return 0
            fi
        done
    done

    return 1
}

expect_ping_allow() {
    local label="$1"
    local source_pod="$2"
    local destination_pod="$3"
    local destination_ip
    local output

    destination_ip="$(pod_ip "$destination_pod")"

    if output="$(
        k -n "$(pod_namespace "$source_pod")" exec "$source_pod" -- \
            ping -c 2 -W 1 "$destination_ip" \
            2>&1
    )"; then
        pass "$label"
        return 0
    fi

    printf '%s\n' "$output" >&2

    fail "$label"
}

expect_ping_deny() {
    local label="$1"
    local source_pod="$2"
    local destination_pod="$3"
    local destination_ip
    local output

    destination_ip="$(pod_ip "$destination_pod")"

    if output="$(
        k -n "$(pod_namespace "$source_pod")" exec "$source_pod" -- \
            ping -c 2 -W 1 "$destination_ip" \
            2>&1
    )"; then
        printf '%s\n' "$output" >&2

        fail "$label: traffic was allowed"
    fi

    if ! [[ "$output" =~ 2\ packets\ transmitted,\ 0\ (packets\ )?received ]]; then
        printf '%s\n' "$output" >&2
        fail "$label: ping did not report two unanswered probes"
    fi

    pass "$label"
}

expect_exec_allow() {
    local label="$1"
    local pod="$2"
    local output

    shift 2

    if output="$(
        k -n "$(pod_namespace "$pod")" exec "$pod" -- "$@" \
            2>&1
    )"; then
        pass "$label"
        return 0
    fi

    printf '%s\n' "$output" >&2

    fail "$label"
}

expect_dns_timeout() {
    local label="$1"
    local pod="$2"
    local server="$3"
    local output

    if output="$(
        k -n "$(pod_namespace "$pod")" exec "$pod" -- nslookup -timeout=3 -retry=1 kubernetes.default.svc.cluster.local "$server" \
            2>&1
    )"; then
        printf '%s\n' "$output" >&2

        fail "$label: traffic was allowed"
    fi

    if [[ "$output" != *"connection timed out; no servers could be reached"* ||
          "$output" == *"nslookup:"* ]]; then
        printf '%s\n' "$output" >&2
        fail "$label: nslookup did not report a DNS timeout"
    fi

    pass "$label"
}

log "Discover test Pods"

mapfile -t A_PODS < <(
    pods_for_tenant "$TENANT_A"
)

mapfile -t B_PODS < <(
    pods_for_tenant "$TENANT_B"
)

[[ ${#A_PODS[@]} -eq 3 ]] ||
    fail \
        "expected 3 $TENANT_A Pods, got ${#A_PODS[@]}"

[[ ${#B_PODS[@]} -eq 3 ]] ||
    fail \
        "expected 3 $TENANT_B Pods, got ${#B_PODS[@]}"

k get pods -A \
    -l "$TEST_GROUP_LABEL" \
    -o custom-columns='NAMESPACE:.metadata.namespace,POD:.metadata.name,GROUP:.metadata.labels.misokube\.com/test-group,NODE:.spec.nodeName,IP:.status.podIP'

A_NODE_COUNT="$(
    unique_node_count "${A_PODS[@]}"
)"

B_NODE_COUNT="$(
    unique_node_count "${B_PODS[@]}"
)"

[[ "$A_NODE_COUNT" -eq 2 ]] ||
    fail \
        "$TENANT_A Pods must span 2 nodes, got $A_NODE_COUNT"

[[ "$B_NODE_COUNT" -eq 2 ]] ||
    fail \
        "$TENANT_B Pods must span 2 nodes, got $B_NODE_COUNT"

if ! read -r \
    A_SAME_1 \
    A_SAME_2 \
    < <(
        find_same_node_pair \
            "${A_PODS[@]}"
    ); then

    fail \
        "$TENANT_A does not have a same-node Pod pair"
fi

if ! read -r \
    B_SAME_1 \
    B_SAME_2 \
    < <(
        find_same_node_pair \
            "${B_PODS[@]}"
    ); then

    fail \
        "$TENANT_B does not have a same-node Pod pair"
fi

if ! read -r \
    A_CROSS_1 \
    A_CROSS_2 \
    < <(
        find_cross_node_pair \
            "${A_PODS[@]}"
    ); then

    fail \
        "$TENANT_A does not have a cross-node Pod pair"
fi

if ! read -r \
    B_CROSS_1 \
    B_CROSS_2 \
    < <(
        find_cross_node_pair \
            "${B_PODS[@]}"
    ); then

    fail \
        "$TENANT_B does not have a cross-node Pod pair"
fi

CROSS_TENANT_SAME_A=""
CROSS_TENANT_SAME_B=""

CROSS_TENANT_CROSS_A=""
CROSS_TENANT_CROSS_B=""

for a_pod in "${A_PODS[@]}"; do
    a_node="$(pod_node "$a_pod")"

    for b_pod in "${B_PODS[@]}"; do
        b_node="$(pod_node "$b_pod")"

        if [[
            -z "$CROSS_TENANT_SAME_A" &&
            "$a_node" == "$b_node"
        ]]; then

            CROSS_TENANT_SAME_A="$a_pod"
            CROSS_TENANT_SAME_B="$b_pod"
        fi

        if [[
            -z "$CROSS_TENANT_CROSS_A" &&
            "$a_node" != "$b_node"
        ]]; then

            CROSS_TENANT_CROSS_A="$a_pod"
            CROSS_TENANT_CROSS_B="$b_pod"
        fi
    done
done

[[ -n "$CROSS_TENANT_SAME_A" ]] ||
    fail \
        "no same-node cross-tenant Pod pair exists"

[[ -n "$CROSS_TENANT_CROSS_A" ]] ||
    fail \
        "no cross-node cross-tenant Pod pair exists"

log "Direct Pod connectivity"

expect_ping_allow \
    "$TENANT_A same node" \
    "$A_SAME_1" \
    "$A_SAME_2"

expect_ping_allow \
    "$TENANT_B same node" \
    "$B_SAME_1" \
    "$B_SAME_2"

expect_ping_allow \
    "$TENANT_A cross node" \
    "$A_CROSS_1" \
    "$A_CROSS_2"

expect_ping_allow \
    "$TENANT_B cross node" \
    "$B_CROSS_1" \
    "$B_CROSS_2"

expect_ping_deny \
    "cross tenant same node: $TENANT_A -> $TENANT_B" \
    "$CROSS_TENANT_SAME_A" \
    "$CROSS_TENANT_SAME_B"

expect_ping_deny \
    "cross tenant same node: $TENANT_B -> $TENANT_A" \
    "$CROSS_TENANT_SAME_B" \
    "$CROSS_TENANT_SAME_A"

expect_ping_deny \
    "cross tenant cross node: $TENANT_A -> $TENANT_B" \
    "$CROSS_TENANT_CROSS_A" \
    "$CROSS_TENANT_CROSS_B"

expect_ping_deny \
    "cross tenant cross node: $TENANT_B -> $TENANT_A" \
    "$CROSS_TENANT_CROSS_B" \
    "$CROSS_TENANT_CROSS_A"

log "DNS and Kubernetes Service path"

expect_exec_allow \
    "$TENANT_A -> kube-dns Service" \
    "${A_PODS[0]}" \
    nslookup \
    kubernetes.default.svc.cluster.local

expect_exec_allow \
    "$TENANT_B -> kube-dns Service" \
    "${B_PODS[0]}" \
    nslookup \
    kubernetes.default.svc.cluster.local

DNS_POD_IP="$(
    k -n kube-system get endpointslices \
        -l kubernetes.io/service-name=kube-dns \
        -o 'jsonpath={.items[*].endpoints[?(@.conditions.ready==true)].addresses[0]}' |
        awk '{print $1}'
)"

[[ -n "$DNS_POD_IP" ]] ||
    fail \
        "CoreDNS Pod IP is empty"

expect_dns_timeout \
    "$TENANT_A -> CoreDNS Pod IP" \
    "${A_PODS[0]}" \
    "$DNS_POD_IP"

expect_dns_timeout \
    "$TENANT_B -> CoreDNS Pod IP" \
    "${B_PODS[0]}" \
    "$DNS_POD_IP"

log "Tenant-backed Service isolation"
python3 "$SCRIPT_DIR/service-policy.py" --context "$KIND_CONTEXT"

log "External network access"

expect_exec_allow \
    "$TENANT_A -> external IP $EXTERNAL_IP" \
    "${A_PODS[0]}" \
    ping \
    -c 2 \
    -W 2 \
    "$EXTERNAL_IP"

expect_exec_allow \
    "$TENANT_B -> external IP $EXTERNAL_IP" \
    "${B_PODS[0]}" \
    ping \
    -c 2 \
    -W 2 \
    "$EXTERNAL_IP"

expect_exec_allow \
    "$TENANT_A -> Internet HTTP" \
    "${A_PODS[0]}" \
    wget \
    -qO- \
    -T 5 \
    http://example.com

expect_exec_allow \
    "$TENANT_B -> Internet HTTP" \
    "${B_PODS[0]}" \
    wget \
    -qO- \
    -T 5 \
    http://example.com

log "All MIsoKube E2E connectivity tests passed"
