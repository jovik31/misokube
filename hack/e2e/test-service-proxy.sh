#!/usr/bin/env bash
# Run only on a disposable Linux Docker host with the kind networking image.
set -euo pipefail

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
CGO_ENABLED=0 go test -mod=readonly -tags misokube_test_bpffs -c -o "$work/servicepolicy.test" ./internal/servicepolicy
# SYS_ADMIN allows creation of disposable Pod network namespaces. The test
# has no host network, host bpffs, credentials or Docker socket.
docker run --rm --network none --read-only --tmpfs /tmp --sysctl net.ipv4.ip_forward=1 \
    --cap-drop ALL --cap-add NET_ADMIN --cap-add NET_RAW --cap-add BPF --cap-add PERFMON --cap-add SYS_ADMIN \
    --security-opt no-new-privileges -e MISOKUBE_EBPF_INTEGRATION=1 \
    --mount "type=bind,source=$work/servicepolicy.test,target=/servicepolicy.test,readonly" \
    --mount "type=volume,dst=/run/test-bpffs,volume-opt=type=bpf,volume-opt=device=bpf,volume-nocopy" \
    --entrypoint /servicepolicy.test "${KIND_NODE_IMG:-kind-node-nettool:v1.36.4}" \
    -test.v -test.run '^TestIntegrationPodProxy$' -test.timeout 30s | tee "$work/results"
grep -q '^--- PASS: TestIntegrationPodProxy ' "$work/results"
