#!/usr/bin/env bash
# Only run code you trust. Use a disposable Linux amd64 Docker host with BPF support.
set -euo pipefail

packages=(./pkg/ebpf/loader)
if (( $# == 0 )); then
    packages+=(./internal/ebpfmanager)
elif (( $# != 1 )) || [[ $1 != --direct-policy ]]; then
    echo "Usage: $0 [--direct-policy]" >&2
    exit 2
fi

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir -m 0755 "$work/tests"
CGO_ENABLED=0 go test -mod=readonly -tags misokube_test_bpffs -c -o "$work/tests/" "${packages[@]}"
chmod 0555 "$work/tests/"*.test

image=alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
container=(docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges
    --mount "type=bind,source=$work/tests,target=/tests,readonly")
kernel=("${container[@]}" --cap-add NET_ADMIN --cap-add BPF --cap-add PERFMON -e MISOKUBE_EBPF_INTEGRATION=1)
# Use an anonymous bpffs, never the host's pinned maps or Docker socket.
bpffs=(--mount "type=volume,dst=/run/test-bpffs,volume-opt=type=bpf,volume-opt=device=bpf,volume-nocopy")

if [[ ${1:-} == --direct-policy ]]; then
    # Map-in-map userspace lookups reopen a BPF map by its ID.
    echo TestDirectPolicyConcurrentRenewal > "$work/expected"
    "${kernel[@]}" --cap-add SYS_ADMIN "${bpffs[@]}" "$image" /tests/loader.test \
        -test.v -test.run '^TestDirectPolicyConcurrentRenewal$' -test.timeout 45s | tee "$work/results"
else
    # Discover the compiled tests without privileges. Require every top-level
    # test exactly once, even as the loader and manager suites grow.
    "${container[@]}" -i "$image" sh -e <<'LIST' | sort > "$work/expected"
        for suite in /tests/*.test; do
            names=$("$suite" -test.list "^TestIntegration")
            test -n "$names"
            echo "$names"
        done
LIST

    # Only the Service-aware programs resolve conntrack kfuncs. Enumerating
    # module BTF IDs on modular kernels can require SYS_ADMIN.
    service_tests='^TestIntegration(DirectForwarding|ReceiverDelivery)$'
    module_caps=()
    if grep -q '^nf_conntrack ' /proc/modules; then
        module_caps=(--cap-add SYS_ADMIN)
    fi
    "${kernel[@]}" "${module_caps[@]}" "$image" /tests/loader.test \
        -test.v -test.run "$service_tests" -test.timeout 2m | tee "$work/results"
    # Reopening an existing TC program by its kernel ID needs SYS_ADMIN.
    # Keep route and hook ownership tests in their own network namespace.
    "${kernel[@]}" --cap-add SYS_ADMIN "$image" /tests/loader.test \
        -test.v -test.run '^TestIntegrationServiceHookRecovery$' -test.timeout 30s | tee -a "$work/results"
    service_tests='^TestIntegration(DirectForwarding|ReceiverDelivery|ServiceHookRecovery)$'
    for suite in /tests/loader.test /tests/ebpfmanager.test; do
        "${kernel[@]}" "${bpffs[@]}" "$image" "$suite" \
            -test.v -test.run '^TestIntegration' -test.skip "$service_tests" -test.timeout 2m | tee -a "$work/results"
    done
    for test in DirectForwarding/{pod,vxlan} ReceiverDelivery/{udp4,tcp4}; do
        grep -qF -- "--- PASS: TestIntegration$test " "$work/results" || {
            echo "Missing integration subtest: $test" >&2
            exit 1
        }
    done
fi

if grep -qE '^[[:space:]]*--- SKIP:' "$work/results"; then
    echo 'Skipped kernel tests are not allowed.' >&2
    exit 1
fi
awk '/^--- PASS: / {print $3}' "$work/results" | sort > "$work/passed"
diff -u "$work/expected" "$work/passed"
