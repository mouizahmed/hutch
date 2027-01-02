#!/usr/bin/env bash
# usage: scripts/release-image.sh ghcr.io/mouizahmed/hutch-default:v0.1.0
# Builds the default image without Chrome, pushes it, and prints its digest.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'docker buildx rm -f hutch-image >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
cp internal/image/default.Dockerfile "$tmp/Dockerfile"
cp internal/agents/tools.sh "$tmp/"
# The BuildKit that machines have; Docker's own builder can't push zstd layers.
buildkit=$(sed -n 's/^const buildkitVersion = "\(.*\)"$/\1/p' cmd/hutch/install.go)
docker buildx create --name hutch-image --driver docker-container --driver-opt "image=moby/buildkit:$buildkit" >&2
docker buildx build --builder hutch-image --platform linux/amd64 --build-arg SKIP_CHROME=1 --provenance=false \
  --label org.opencontainers.image.source=https://github.com/mouizahmed/hutch \
  --label "org.opencontainers.image.description=Hutch's default box image. What it holds, and under which licences: https://docs.usehutch.dev/reference/recipe#the-default-image" \
  --output "type=image,name=$1,push=true,oci-mediatypes=true,compression=zstd,force-compression=true" \
  --metadata-file "$tmp/metadata.json" "$tmp" >&2
jq -er '."containerimage.digest"' "$tmp/metadata.json"
