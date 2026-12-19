#!/usr/bin/env bash
# Only run code you trust. Use a disposable Linux amd64 Docker host with BPF support.
set -euo pipefail

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir -m 0755 "$work/tests"
CGO_ENABLED=0 go test -mod=readonly -tags misokube_test_bpffs -c -o "$work/tests/" ./pkg/ebpf/loader ./internal/ebpfmanager
chmod 0555 "$work/tests/"*.test

# Give each run its own network namespace and anonymous bpffs. Never bind the host's
# pinned maps or Docker socket. Removing the container also removes the volume.
docker run --rm --network none --read-only --cap-drop ALL \
    --cap-add NET_ADMIN --cap-add BPF --cap-add PERFMON --security-opt no-new-privileges \
    --mount "type=bind,source=$work/tests,target=/tests,readonly" \
    --mount type=volume,dst=/run/test-bpffs,volume-opt=type=bpf,volume-opt=device=bpf,volume-nocopy \
    -e MISOKUBE_EBPF_INTEGRATION=1 \
    alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc \
    sh -ec '
        for suite in /tests/loader.test /tests/ebpfmanager.test; do
            "$suite" -test.v -test.run "^TestIntegration" -test.timeout 2m
        done
    ' | tee "$work/results"

if grep -q '^--- SKIP:' "$work/results" || [[ $(grep -c '^--- PASS: TestIntegration' "$work/results") -lt 5 ]]; then
    echo 'Expected all loader and manager integration tests to execute.' >&2
    exit 1
fi
