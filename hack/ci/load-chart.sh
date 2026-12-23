#!/usr/bin/env bash
# Verify both the expected file set and its contents before creating a cluster.
set -euo pipefail

src=${1:?chart directory}
dst=${2:?evidence directory}
revision=${3:?source commit}
charts=("$src"/misokube-*.tgz)
if [[ ${#charts[@]} != 1 || ! -s ${charts[0]} || $(cat "$src/source-commit") != "$revision" ]]; then
    echo "Expected one tested chart for $revision" >&2
    exit 1
fi
(cd "$src" && sha256sum source-commit misokube-*.tgz) | cmp - "$src/SHA256SUMS"
cp -- "${charts[0]}" "$dst/"
