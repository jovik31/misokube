#!/usr/bin/env bash
# Run from the repository root or a clean git archive of the specified revision.
set -euo pipefail
umask 077

if [[ $# != 3 || ! $1 =~ ^(build|load)$ || ! $3 =~ ^[0-9a-f]{40}$ ]]; then
    echo 'Usage: release-images.sh build|load DIRECTORY COMMIT' >&2
    exit 2
fi
directory=$2
commit=$3
components=(cni daemon orchestrator tenant-api)

checksums() {
    local files=(source-commit) name
    for name in "${components[@]}"; do files+=("./$name.tar"); done
    sha256sum "${files[@]}"
}

if [[ $1 == load ]]; then
    cd -- "$directory"
    [[ $(cat source-commit) == "$commit" ]] || { echo 'Wrong image revision' >&2; exit 1; }
    # Require every component in the checksum list before loading any image.
    checksums | cmp - SHA256SUMS
    for name in "${components[@]}"; do
        docker image load --input "$name.tar"
        docker image inspect "localhost/misokube/$name:ci-$commit" --format '{{.Id}}'
    done
    exit 0
fi

mkdir -- "$directory"
builder="misokube-$(openssl rand -hex 6)"
# The docker-container driver supports exporting timestamp-normalized tarballs
# even on engines using the classic image store. Keep the caller's builder intact.
docker buildx create --name "$builder" --driver docker-container \
    --driver-opt image=moby/buildkit:v0.26.2@sha256:de10faf919fc71ba4eb1dd7bd6449566d012b0c9436b1c61bfee21d621b009aa
trap 'docker buildx rm "$builder"' EXIT
for name in "${components[@]}"; do
    args=(--build-arg "BINARY=$name" .)
    if [[ $name == tenant-api ]]; then
        args=(-f tenant-api/tenant-api/deploy/Dockerfile tenant-api/tenant-api)
    fi
    docker buildx build --builder "$builder" --platform linux/amd64 --provenance=false \
        --build-arg SOURCE_DATE_EPOCH=0 --tag "localhost/misokube/$name:ci-$commit" \
        --output "type=docker,rewrite-timestamp=true,dest=$directory/$name.tar" "${args[@]}"
done
cd -- "$directory"
printf '%s\n' "$commit" > source-commit
checksums > SHA256SUMS
