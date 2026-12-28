#!/usr/bin/env bash
# Builds camhive-detect for the targets named as arguments, inside the
# container of detect/Dockerfile: /detect is this directory, /dl the fetched
# sources, /out build/detect. Started by tools/build-detect.sh.
# A target is one case of toolchain() in libs.sh.
set -euo pipefail

src=/tmp/src
jobs="${DETECT_JOBS:-4}"
. /detect/libs.sh

# input PATTERN is the one file of pins.txt whose name matches, checked: /dl
# may hold files of other versions, and may have changed since the fetch.
input() {
  local pin
  pin="$(awk -v p="^$1\$" '!/^#/ && $2 ~ p {print $1 "  /dl/" $2}' /detect/pins.txt)"
  [ "$(grep -c . <<< "$pin")" = 1 ] || { echo "not one file in pins.txt for $1: $pin" >&2; return 1; }
  sha256sum -c --quiet - <<< "$pin" || { echo "run tools/fetch-detect.sh" >&2; return 1; }
  echo "${pin#*  }"
}

# profiles FILE lists the H.264 profiles that have chroma fields in their SPS:
# the numbers in the sidecar's list, or in libavcodec's condition.
profiles() {
  case "$1" in
    *.cc) grep -oP 'profiles\[\] = \{\K[^}]*' "$1" | tr -d ' ' | tr , '\n' ;;
    *) grep -oP 'sps->profile_idc == +\K[0-9]+(?= *(\|\||\)))' "$1" ;;
  esac | sort -n | paste -sd' '
}

# lib NAME builds one library, unless the one there has the same inputs.
lib() {
  local dir="$work/$1"
  if [ "$(cat "$dir.done" 2>/dev/null)" = "$inputs" ]; then return; fi
  echo "$target: $1"
  rm -rf "$dir" "$dir.done"
  mkdir -p "$dir"
  log="$dir.log"
  cd "$dir"
  "build_$1" > "$log" 2>&1
  cd /
  log=""
  rm -rf "$dir"
  echo "$inputs" > "$dir.done"
}

# check stops when the binary does not keep ADR-0025's promises: glibc 2.31
# is enough, and no library but glibc's own is needed.
check() {
  local needed newest
  needed="$("${prefix}objdump" -p "$1" | awk '$1 == "NEEDED" && $2 !~ /^(libc|libm|libmvec|libpthread|libdl|librt|ld-linux-[a-z0-9-]+)\.so/ {print $2}')"
  [ -z "$needed" ] || { echo "$1 needs $needed" >&2; exit 1; }
  newest="$("${prefix}objdump" -T "$1" | grep -oP 'GLIBC_\K[0-9.]+' | sort -V | tail -1)"
  [ "$(printf '%s\n' "$newest" 2.31 | sort -V | tail -1)" = 2.31 ] || { echo "$1 needs glibc $newest" >&2; exit 1; }
  echo "$target: $(stat -c %s "$1") bytes, glibc $newest or newer"
}

log=""
exec 3>&2 # a failing step still has its output redirected when the trap runs
trap '[ -z "$log" ] || { tail -40 "$log" >&3; echo "$target failed; the whole log: build/detect${log#/out}" >&3; }' EXIT

# The recorded toolchain or none: another day's Debian packages make other
# binaries. After a wanted change of the Dockerfile record it anew:
#   docker run --rm "$(tools/build-detect.sh --image-name)" dpkg-query -W > detect/builder-packages.txt
dpkg-query -W | diff /detect/builder-packages.txt - >&2 || { echo "the builder image has other packages (>) than detect/builder-packages.txt (<)" >&2; exit 1; }

mkdir -p "$src/ncnn"
ffmpeg="$(input 'ffmpeg-[0-9.]+[.]tar[.]xz')"
jpeg="$(input 'libjpeg-turbo-[0-9.]+[.]tar[.]gz')"
ncnn="$(input 'ncnn-[0-9]+-full-source[.]zip')"
nanodet_licence="$(input 'nanodet[.]LICENSE')"
tar xf "$ffmpeg" -C "$src"
tar xf "$jpeg" -C "$src"
unzip -q "$ncnn" -d "$src/ncnn"
# Without fuzz: a new FFmpeg that changes the code around them stops here.
for p in /detect/patches/ffmpeg-*.patch; do patch -s -F0 -d "$src"/ffmpeg-* -p1 < "$p"; done
ours="$(profiles /detect/src/bitstream.cc)" theirs="$(profiles "$(echo "$src"/ffmpeg-*/libavcodec/h264_ps.c)")"
[ -n "$ours" ] && [ "$ours" = "$theirs" ] || { echo "H.264 profiles with chroma fields: $ours in bitstream.cc, $theirs in FFmpeg" >&2; exit 1; }

for target in "$@"; do
  work="/out/work/${target//\//-}"
  mkdir -p "$work"
  toolchain "$target"
  inputs="$(cat /detect/pins.txt /detect/libs.sh /detect/Dockerfile /detect/patches/* | sha256sum | cut -d' ' -f1)"
  lib ffmpeg
  lib jpeg
  lib ncnn

  echo "$target: camhive-detect"
  log="$work/sidecar.log"
  cmake -S /detect -B "$work/sidecar" -DCMAKE_TOOLCHAIN_FILE="$work/toolchain.cmake" -DCMAKE_BUILD_TYPE=Release \
    -DCMAKE_CXX_FLAGS="$cflags" -DCMAKE_CXX_FLAGS_RELEASE=-DNDEBUG \
    -DLIBS="$work/lib" -DDETECT_VERSION="$DETECT_VERSION" -DDETECT_ASAN=$asan > "$log" 2>&1
  make -C "$work/sidecar" -j"$jobs" >> "$log" 2>&1
  log=""

  out="/out/${target//\//-}"
  mkdir -p "$out/licenses"
  install "$work/sidecar/camhive-detect" "$out/camhive-detect"
  install -D "$work/sidecar/unit_test" "$out/test/unit_test"
  dpkg-query -W > "$out/builder-packages.txt" # to compare two builds
  if [ "$asan" = OFF ]; then
    install -D "$work/sidecar/confine_test" "$out/test/confine_test"
    "${prefix}strip" "$out/camhive-detect"
    check "$out/camhive-detect"
  fi
  install -m 644 "$src"/ffmpeg-*/COPYING.LGPLv2.1 "$out/licenses/ffmpeg.LGPL-2.1.txt"
  install -m 644 "$src"/libjpeg-turbo-*/LICENSE.md "$out/licenses/libjpeg-turbo.md"
  install -m 644 "$src"/libjpeg-turbo-*/README.ijg "$out/licenses/libjpeg-turbo.ijg.txt"
  install -m 644 "$src/ncnn/LICENSE.txt" "$out/licenses/ncnn.txt"
  install -m 644 "$nanodet_licence" "$out/licenses/nanodet.Apache-2.0.txt"
done
