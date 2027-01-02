#!/usr/bin/env bash
# Emit only fixed job outputs. Never pass filenames from a PR to GitHub expressions.
set -euo pipefail

core='{"name":"Core","module":"."}'
api='{"name":"Tenant API","module":"tenant-api/tenant-api"}'
both="[$core,$api]"
modules=$both

case "$1" in
    workflow_dispatch) suite=full ;;
    push|merge_group) suite=smoke ;;
    pull_request)
        # Compare the merge commit with its base. Include both sides of renames.
        paths=$(mktemp)
        trap 'rm -f -- "$paths"' EXIT
        git diff --no-renames --name-only -z "${2:?Missing PR base}" "${3:?Missing PR merge revision}" -- > "$paths"

        # Only known test sources may skip live deployment. Unknown paths
        # exercise both modules and the smoke suite.
        suite=integration
        owner=
        while IFS= read -r -d '' path; do
            case "$path" in
                docs/*|*.md) continue ;;
                cmd/*|internal/*|pkg/*|go.mod|go.sum) module=core ;;
                tenant-api/tenant-api/*) module=api ;;
                *) module=both ;;
            esac
            if [[ -z $owner ]]; then owner=$module; fi
            if [[ $owner != "$module" ]]; then owner=both; fi

            case "$path" in
                *_test.go|hack/install/test_*.py|hack/e2e/test_*.py) ;;
                # The smoke cluster uses kube-proxy. Changes to the native
                # hooks or their policy compiler need the proxy-free jobs.
                pkg/ebpf/bpf/*.c|pkg/ebpf/bpf/*.h|pkg/ebpf/loader/service_*.go|pkg/ebpf/loader/*native_x86_bpfel.*|\
                internal/servicepolicy/*.go|internal/servicemetrics/*.go|cmd/daemon/*.go|internal/cniserver/*.go|pkg/wire/*.go|\
                internal/nodewatcher/*.go|internal/podwatcher/*.go|\
                .github/workflows/ci.yml|.github/workflows/e2e.yml|.github/workflows/release-rehearsal.yml|\
                .github/workflows/publish.yml|.github/workflows/verify-release.yml|.github/actions/cluster-tools/*|\
                hack/ci/select-suite.sh|hack/ci/load-chart.sh|hack/e2e/kind-release*.sh|hack/e2e/kind-worker-lifecycle.py|\
                hack/e2e/kind-nodeport.py|hack/e2e/kind-proxy-config.py|hack/e2e/kind-nftables.py|\
                hack/e2e/kind-ebpf.py|hack/e2e/kind-runtime.py|hack/e2e/kind-agent-recovery.py|internal/webhook/registration.go|\
                hack/e2e/kind_egress.py|hack/e2e/service_status.py|hack/e2e/kind-tenant-quota.py|\
                hack/e2e/kind-agent-resilience.py|hack/e2e/kind_echo.py|hack/e2e/kind-scale-*.py|\
                hack/install/preflight.sh|internal/bootstrap/checks.go|charts/misokube/templates/bootstrap.yaml|\
                hack/install/production.sh|charts/misokube/templates/platform.yaml|\
                hack/e2e/kind-vcluster-restore.sh|hack/e2e/vcluster-*.py|hack/e2e/service-policy.py|\
                hack/e2e/release-images.sh|config/cluster/kind_cluster_release.yaml)
                    suite=full; owner=both; break ;;
                *) suite=smoke ;;
            esac
        done < "$paths"
        case "$owner" in
            core) modules="[$core]" ;;
            api) modules="[$api]" ;;
            '') suite=smoke ;;
        esac
        ;;
    *) echo "Unsupported CI event" >&2; exit 2 ;;
esac
printf 'suite=%s\nmodules=%s\n' "$suite" "$modules"
