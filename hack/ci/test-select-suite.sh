#!/usr/bin/env bash
# Exercise the actual Git comparison, including renames and deletions.
set -euo pipefail

select_suite=$PWD/hack/ci/select-suite.sh
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
git init -q
git config user.name "CI"
git config user.email "ci@example.invalid"
git config commit.gpgsign false
git config core.hooksPath /dev/null
mkdir -p internal hack/e2e tenant-api/tenant-api
touch internal/core.go hack/e2e/kind-worker-lifecycle.py
git add .
git commit -qm base
base=$(git rev-parse HEAD)

expect() {
    local event=$1 suite=$2 modules=$3 result
    git add -A
    result=$(bash "$select_suite" "$event" "$base" "$(git write-tree)")
    if [[ $result != "suite=$suite"$'\n'"modules=$modules" ]]; then
        echo "Expected $suite $modules for $event, got $result" >&2
        exit 1
    fi
}

core='{"name":"Core","module":"."}'
api='{"name":"Tenant API","module":"tenant-api/tenant-api"}'
both="[$core,$api]"
expect workflow_dispatch full "$both"
expect push smoke "$both"
expect merge_group smoke "$both"
for path in hack/e2e/kind-nodeport.py hack/e2e/kind-proxy-config.py hack/e2e/kind-nftables.py \
            hack/e2e/kind-ebpf.py hack/e2e/kind-runtime.py hack/e2e/kind-agent-recovery.py \
            hack/e2e/kind_egress.py hack/e2e/service_status.py pkg/ebpf/loader/service_status.go pkg/ebpf/loader/service_nat.go \
            pkg/ebpf/bpf/service_nat.h pkg/ebpf/bpf/tc_router.c pkg/ebpf/loader/tcnative_x86_bpfel.o \
            internal/servicepolicy/podproxy.go internal/servicepolicy/hostproxy.go \
            internal/servicemetrics/collector.go hack/install/production.sh charts/misokube/templates/platform.yaml \
            internal/cniserver/request.go pkg/wire/header.go internal/{nodewatcher,podwatcher}/watcher.go \
            hack/e2e/kind-agent-resilience.py hack/e2e/kind_echo.py \
            hack/e2e/kind-scale-{metrics,report}.py hack/e2e/kind-release-provision.sh hack/e2e/vcluster-scale.py \
            hack/e2e/kind-tenant-quota.py internal/servicepolicy/{dns,egress,policy}.go cmd/daemon/run.go; do
    mkdir -p "$(dirname "$path")"
    touch "$path"
    expect pull_request full "$both"
    git rm -q -f "$path"
done
touch hack/e2e/test_service_status.py
expect pull_request integration "$both"
git rm -q -f hack/e2e/test_service_status.py
mkdir -p pkg/ebpf/loader
touch pkg/ebpf/loader/service_nat_test.go
expect pull_request integration "[$core]"
git rm -q -f pkg/ebpf/loader/service_nat_test.go
touch internal/core_test.go README.md
expect pull_request integration "[$core]"
git mv internal/core_test.go tenant-api/tenant-api/api_test.go
expect pull_request integration "[$api]"
touch tenant-api/tenant-api/api.go
expect pull_request smoke "[$api]"
git mv internal/core.go internal/renamed_test.go
expect pull_request smoke "$both"
git rm -q hack/e2e/kind-worker-lifecycle.py
expect pull_request full "$both"
if bash "$select_suite" pull_request invalid-base HEAD 2>/dev/null; then
    echo 'A missing base must fail the check' >&2
    exit 1
fi
