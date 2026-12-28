#!/usr/bin/env bash
# Download the pinned MediaMTX release into $1 (default: ./bin) and verify it
# against the sha256 pinned here. Targets this machine unless TARGET_OS (linux|windows|darwin)
# and TARGET_ARCH (amd64|arm64) say otherwise; release builds use that to bundle
# the engine for every hive target (#62). Used by `task tools:mediamtx`, CI and
# tools/fetch-mediamtx-release.sh.
set -euo pipefail
shopt -s inherit_errexit # else a command that fails inside $(...) is passed over there

# A new version needs new checksums: checksums.sha256 of its GitHub release.
# They are kept here, so that a release changed later is noticed (#166).
MEDIAMTX_VERSION=1.21.3
pins="
8a8416ee2ff5d17d9366498b6d88b76ab6d3afcda50b6d7321ccddb349bdbaf2 darwin_amd64
bc1a0762fd18ffb413bcd81dcb9a072ac159fbd1f27e79ac6f14598aaac5ed3f darwin_arm64
0a2ea7eba96023631efa1bea7804823a9145b043b6646a8a05798d4ac24ed635 linux_amd64
27f038237cb5f77a724f6afc58eca2798f2bc4edf9989895631a80eeb41a4fe2 linux_arm64
b2f5246b07cb72961df03b8d5e8cad43dc657bcf3f49a87bb031bdf22721af74 windows_amd64
"
DEST="${1:-bin}"

case "${TARGET_OS:-$(uname -s)}" in
  linux|Linux*)  os=linux ;;
  darwin|Darwin*) os=darwin ;;
  windows|MINGW*|MSYS*|CYGWIN*|Windows_NT) os=windows ;;
  *) echo "unsupported OS: ${TARGET_OS:-$(uname -s)}" >&2; exit 1 ;;
esac
case "${TARGET_ARCH:-$(uname -m)}" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported arch: ${TARGET_ARCH:-$(uname -m)}" >&2; exit 1 ;;
esac

ext=tar.gz; bin=mediamtx
if [ "$os" = windows ]; then ext=zip; bin=mediamtx.exe; fi
sum="$(awk -v t="${os}_${arch}" '$2 == t {print $1}' <<< "$pins")"
[ -n "$sum" ] || { echo "MediaMTX v${MEDIAMTX_VERSION} has no pinned build for ${os}/${arch}" >&2; exit 1; }
name="mediamtx_v${MEDIAMTX_VERSION}_${os}_${arch}.${ext}"
base="https://github.com/bluenviron/mediamtx/releases/download/v${MEDIAMTX_VERSION}"

mkdir -p "$DEST"
if [ -x "$DEST/$bin" ] && "$DEST/$bin" --version 2>/dev/null | grep -q "v${MEDIAMTX_VERSION}"; then # only runs for this machine's target
  echo "mediamtx v${MEDIAMTX_VERSION} already in $DEST"; exit 0
fi

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 -o "$tmp/$name" "$base/$name"
echo "$sum  $tmp/$name" | sha256sum -c -

# The MIT licence travels with the binary (LICENSE.mediamtx).
if [ "$ext" = zip ]; then unzip -q -o "$tmp/$name" "$bin" LICENSE -d "$tmp/x"; else mkdir -p "$tmp/x" && tar xzf "$tmp/$name" -C "$tmp/x" "$bin" LICENSE; fi
mv "$tmp/x/$bin" "$DEST/$bin"
mv "$tmp/x/LICENSE" "$DEST/LICENSE.mediamtx"
chmod +x "$DEST/$bin"
echo "installed $DEST/$bin (MediaMTX v${MEDIAMTX_VERSION} ${os}/${arch})"
