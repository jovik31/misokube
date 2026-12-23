#!/usr/bin/env bash
# Only run code you trust. Use a disposable Linux amd64 Docker host with BPF support.
set -euo pipefail

usage() { echo "Usage: $0 [--direct-policy]" >&2; exit 2; }
extra_caps=()
case "${1:-}" in
    "") mode="test" ;;
    --direct-policy)
        # Map-in-map userspace lookups reopen a BPF map by its ID.
        mode=direct
        extra_caps=(--cap-add SYS_ADMIN)
        ;;
    *) usage ;;
esac
if (( $# > 1 )); then usage; fi

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir -m 0755 "$work/tests"
CGO_ENABLED=0 go test -mod=readonly -tags misokube_test_bpffs -c -o "$work/tests/" ./pkg/ebpf/loader ./internal/ebpfmanager
chmod 0555 "$work/tests/"*.test

image=alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
container=(docker run --rm --network none --read-only --cap-drop ALL
    --cap-add NET_ADMIN --cap-add BPF --cap-add PERFMON --security-opt no-new-privileges
    --mount "type=bind,source=$work/tests,target=/tests,readonly"
    -e MISOKUBE_EBPF_INTEGRATION=1)

# Only the Service-aware program resolves conntrack kfuncs. On modular
# kernels the loader must enumerate BTF IDs, which can require SYS_ADMIN.
# Keep that capability out of the other integration tests.
if [[ $mode == test ]]; then
    module_caps=()
    if grep -q '^nf_conntrack ' /proc/modules; then
        module_caps=(--cap-add SYS_ADMIN)
    fi
    args=(-test.run '^TestIntegration(DirectForwarding|ReceiverDelivery)$' -test.timeout 2m -test.v)
    "${container[@]}" "${module_caps[@]}" "$image" /tests/loader.test "${args[@]}" | tee "$work/results"
fi

# Give map tests an anonymous bpffs. Never bind the host's pinned maps or
# Docker socket. Removing the container also removes the volume.
run_map_tests() {
    "${container[@]}" "${extra_caps[@]}" \
        --mount type=volume,dst=/run/test-bpffs,volume-opt=type=bpf,volume-opt=device=bpf,volume-nocopy \
        "$image" "$@" | tee -a "$work/results"
}
case "$mode" in
    direct)
        run_map_tests /tests/loader.test -test.v -test.run '^TestDirectPolicyConcurrentRenewal$' -test.timeout 45s
        ;;
    test)
        for suite in /tests/loader.test /tests/ebpfmanager.test; do
            run_map_tests "$suite" -test.v -test.run '^TestIntegration' \
                -test.skip '^TestIntegration(DirectForwarding|ReceiverDelivery)$' -test.timeout 2m
        done
        ;;
esac

if [[ $mode == direct ]]; then
    grep -q '^--- PASS: TestDirectPolicyConcurrentRenewal ' "$work/results"
elif grep -q '^--- SKIP:' "$work/results" ||
     ! grep -q '^--- PASS: TestIntegrationDirectForwarding ' "$work/results" ||
     ! grep -q '^--- PASS: TestIntegrationReceiverDelivery ' "$work/results" ||
     [[ $(grep -c '^--- PASS: TestIntegration' "$work/results") -lt 12 ]]; then
    echo 'Expected all loader and manager integration tests to execute.' >&2
    exit 1
fi
