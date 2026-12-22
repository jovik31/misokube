#!/usr/bin/env bash
# Only run code you trust. Use a disposable Linux amd64 Docker host with BPF support.
set -euo pipefail

usage() { echo "Usage: $0 [--bench|--forwarding|--direct-policy]" >&2; exit 2; }
extra_caps=()
case "${1:-}" in
    "") mode="test" ;;
    --bench) mode=bench ;;
    --forwarding) mode=forwarding ;;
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
if [[ $mode == test || $mode == forwarding ]]; then
    module_caps=()
    if grep -q '^nf_conntrack ' /proc/modules; then
        module_caps=(--cap-add SYS_ADMIN)
    fi
    args=(-test.run '^TestIntegrationDirectForwarding$' -test.timeout 2m)
    if [[ $mode == forwarding ]]; then
        args+=(-test.bench '^BenchmarkDirectForwarding$' -test.benchtime 150ms -test.count 5 -test.cpu 1)
    else
        args+=(-test.v)
    fi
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
    bench)
        run_map_tests /tests/loader.test -test.run '^$' -test.bench '^BenchmarkPeerVTEPs$' \
            -test.benchtime 300ms -test.count 5 -test.cpu 1 -test.benchmem
        ;;
    test)
        for suite in /tests/loader.test /tests/ebpfmanager.test; do
            run_map_tests "$suite" -test.v -test.run '^TestIntegration' \
                -test.skip '^TestIntegrationDirectForwarding$' -test.timeout 2m
        done
        ;;
esac

if [[ $mode == direct ]]; then
    grep -q '^--- PASS: TestDirectPolicyConcurrentRenewal ' "$work/results"
elif [[ $mode == forwarding ]]; then
    if [[ $(grep -c '^BenchmarkDirectForwarding/.*ns/packet' "$work/results") -ne 30 ]]; then
        echo 'Expected five measurements of every direct forwarding benchmark.' >&2
        exit 1
    fi
elif [[ $mode == bench ]]; then
    if [[ $(grep -c '^BenchmarkPeerVTEPs/' "$work/results") -ne 60 ]]; then
        echo 'Expected five measurements of every peer map benchmark.' >&2
        exit 1
    fi
elif grep -q '^--- SKIP:' "$work/results" ||
     ! grep -q '^--- PASS: TestIntegrationDirectForwarding ' "$work/results" ||
     [[ $(grep -c '^--- PASS: TestIntegration' "$work/results") -lt 11 ]]; then
    echo 'Expected all loader and manager integration tests to execute.' >&2
    exit 1
fi
