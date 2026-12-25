#!/usr/bin/env bash
# Fetch everything the detector sidecar camhive-detect is built from
# (ADR-0025, decision 7) into $1 (default: ~/.cache/camhive/detect):
#
#   dl/     FFmpeg, ncnn and libjpeg-turbo sources, NanoDet-Plus-m, pnnx
#   model/  the model converted for ncnn (.param, .bin), the files that ship
#
# and build the builder image from detect/Dockerfile. After it,
# tools/build-detect.sh needs no network. Every download is pinned by sha256
# in detect/pins.txt and checked before it is used, FFmpeg's also against its
# signature; the converted model must match detect/model.sha256. Needs curl,
# sha256sum, gpg, unzip and docker, on x86-64. Used by `task detect:fetch`.
set -euo pipefail

here="$(cd "$(dirname "$0")/.." && pwd)"
DEST="${1:-${XDG_CACHE_HOME:-$HOME/.cache}/camhive/detect}"
FFMPEG_SIGNER=FCF986EA15E6E293A5644F10B4322F04D67658D8 # fingerprint, ffmpeg.org/download.html

[ "$(uname -m)" = x86_64 ] || { echo "the sidecar is built on x86-64, not on $(uname -m)" >&2; exit 1; }
mkdir -p "$DEST/dl" "$DEST/model"
DEST="$(cd "$DEST" && pwd)"
dl="$DEST/dl"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

pinned() { awk -v p="^$1\$" '!/^#/ && $2 ~ p {print $2}' "$here/detect/pins.txt"; } # the file name a pattern stands for

echo "sources"
while read -r sum name url; do
  case "$name" in pnnx-*-aarch64.zip) continue ;; esac # for the bench on a Pi
  if ! echo "$sum  $dl/$name" | sha256sum -c --status - 2>/dev/null; then
    curl -fsSL --proto =https --proto-redir =https --retry 5 --retry-all-errors --retry-delay 5 -o "$tmp/$name" "$url"
    echo "$sum  $tmp/$name" | sha256sum -c --quiet -
    mv "$tmp/$name" "$dl/$name"
  fi
done < <(grep -v '^#' "$here/detect/pins.txt")

ffmpeg="$(pinned 'ffmpeg-[0-9.]+[.]tar[.]xz')"
mkdir -m 700 "$tmp/gpg"
gpg --homedir "$tmp/gpg" --batch --quiet --import "$dl/ffmpeg-devel.asc"
gpg --homedir "$tmp/gpg" --batch --status-fd 3 --verify "$dl/$ffmpeg.asc" "$dl/$ffmpeg" 3>"$tmp/status" 2>"$tmp/gpg.log" || { cat "$tmp/gpg.log" >&2; exit 1; }
grep -q "^\[GNUPG:\] VALIDSIG $FFMPEG_SIGNER " "$tmp/status" || { echo "$ffmpeg is not signed by $FFMPEG_SIGNER" >&2; exit 1; }

echo "builder image"
image="$("$here/tools/build-detect.sh" --image-name)"
docker image inspect "$image" >/dev/null 2>&1 || docker build -q -t "$image" - < "$here/detect/Dockerfile"

echo "model"
if ! (cd "$DEST/model" && sha256sum -c --quiet --status "$here/detect/model.sha256" 2>/dev/null); then
  mkdir "$tmp/work" && cp "$dl/nanodet-plus-m_320.onnx" "$tmp/work/m.onnx"
  unzip -q "$dl/$(pinned 'pnnx-[0-9]+-linux[.]zip')" -d "$tmp/pnnx"
  pnnx="$(find "$tmp/pnnx" -type f -name pnnx)"; chmod +x "$pnnx"
  # A downloaded program: it runs where it sees its input and nothing else.
  docker run --rm --network none --memory=4g --memory-swap=4g --cpus=4 --user "$(id -u):$(id -g)" --cap-drop ALL --security-opt no-new-privileges \
    -v "$pnnx:/pnnx:ro" -v "$tmp/work:/work" -w /work \
    "$image" /pnnx m.onnx "inputshape=[1,3,320,320]" fp16=0 >"$tmp/work/pnnx.log" 2>&1 || { cat "$tmp/work/pnnx.log" >&2; exit 1; }
  mv "$tmp/work/m.ncnn.param" "$DEST/model/nanodet_plus_m_320.ncnn.param"
  mv "$tmp/work/m.ncnn.bin" "$DEST/model/nanodet_plus_m_320.ncnn.bin"
  (cd "$DEST/model" && sha256sum -c --quiet "$here/detect/model.sha256") || {
    rm -f "$DEST/model"/*; echo "pnnx wrote other bytes than detect/model.sha256 records" >&2; exit 1; }
fi
echo "ready in $DEST"
