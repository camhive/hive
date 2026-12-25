#!/usr/bin/env bash
# Build the detector sidecar camhive-detect (ADR-0025, decision 2) from what
# tools/fetch-detect.sh fetched, in the Debian 11 container, offline:
#
#   tools/build-detect.sh [linux/amd64 | linux/arm64 | linux/amd64-asan]...
#
# Without a target: linux/amd64 and linux/arm64. Each target gives
# build/detect/<os>-<arch>/ with camhive-detect, the model next to it and the
# licences. linux/amd64-asan is the test build with AddressSanitizer; it is
# not confined and never ships. The libraries are kept in
# build/detect/work/<target> and built again only when their inputs change.
#
# DETECT_CACHE   where fetch-detect.sh put its files (~/.cache/camhive/detect)
# DETECT_VERSION the version the binary reports (default: dev)
set -euo pipefail

cd "$(dirname "$0")/.."
image="camhive-detect-builder:$(sha256sum < detect/Dockerfile | cut -c1-12)"
if [ "${1:-}" = --image-name ]; then echo "$image"; exit 0; fi

cache="${DETECT_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/camhive/detect}"
[ $# -gt 0 ] || set -- linux/amd64 linux/arm64
docker image inspect "$image" >/dev/null 2>&1 || { echo "no builder image: run tools/fetch-detect.sh first" >&2; exit 1; }
(cd "$cache/model" && sha256sum -c --quiet "$OLDPWD/detect/model.sha256") || { echo "no model in $cache: run tools/fetch-detect.sh first" >&2; exit 1; }

mkdir -p build/detect
docker run --rm --network none --memory=6g --memory-swap=6g --cpus=4 --user "$(id -u):$(id -g)" --cap-drop ALL --security-opt no-new-privileges \
  -e HOME=/tmp -e DETECT_VERSION="${DETECT_VERSION:-dev}" \
  -v "$PWD/detect:/detect:ro" -v "$cache/dl:/dl:ro" -v "$PWD/build/detect:/out" \
  "$image" /detect/build.sh "$@"
for target in "$@"; do
  cp "$cache"/model/nanodet_plus_m_320.ncnn.{param,bin} "build/detect/${target//\//-}/"
done
