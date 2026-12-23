#!/usr/bin/env bash
# No registry, Docker daemon or cluster is needed to exercise the handoff.
set -euo pipefail

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/out" "$work/images" "$work/chart"
revision=0123456789abcdef0123456789abcdef01234567
export PATH="$work:$PATH" RECORD="$work/requests"
cat > "$work/docker" <<'STUB'
#!/usr/bin/env bash
echo "$*" >> "$RECORD"
STUB
chmod +x "$work/docker"

reject() {
    if bash "$@" > "$work/log" 2>&1 || [[ -e "$RECORD" ]]; then
        echo "Expected rejection before Docker access: $*" >&2
        exit 1
    fi
}

(
    cd "$work/chart"
    echo "$revision" > source-commit
    echo test > misokube-test.tgz
    sha256sum source-commit misokube-test.tgz > SHA256SUMS
)
chart=(hack/ci/load-chart.sh "$work/chart" "$work/out")
bash "${chart[@]}" "$revision"
cmp "$work/chart/misokube-test.tgz" "$work/out/misokube-test.tgz"
reject "${chart[@]}" wrong
echo drift >> "$work/chart/misokube-test.tgz"
reject "${chart[@]}" "$revision"

(
    cd "$work/images"
    echo "$revision" > source-commit
    touch cni.tar daemon.tar orchestrator.tar tenant-api.tar
    sha256sum source-commit ./*.tar > SHA256SUMS
)
images=(hack/e2e/release-images.sh load "$work/images" "$revision")
bash "${images[@]}"
test "$(grep -c '^image load ' "$RECORD")" -eq 4
rm "$RECORD"
sed -i '/daemon.tar/d' "$work/images/SHA256SUMS"
reject "${images[@]}"
