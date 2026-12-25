#!/usr/bin/env bash
# Put the detector sidecar camhive-detect, its model and their licences into
# a release (ADR-0025, #225). GoReleaser runs it before building, with the
# release's version, in the monorepo and in the public tree:
#
#   tools/detect-release.sh [--snapshot] <version>
#   tools/detect-release.sh --check      only the choice below, nothing is built
#
#   build/extra/linux_<arch>/{executable,data}/  what tools/bundlemanifest adds
#                            to the bundle: archive, deb, rpm and update
#   build/source/            FFmpeg's source, attached to the release (LGPL 2.1)
#   build/release-header.md  what the release's notes say about it
#
# CAMHIVE_DETECTOR says whether the release carries the sidecar, and a release
# has no default: the owner chooses. "on": it goes in, and whatever is wrong
# with it stops the release. "off": nothing is fetched or built, and the notes
# say that there is no person detection. Only a snapshot, which is published
# nowhere, may leave it unset and then has the sidecar. Windows bundles have
# none yet.
#
# What is downloaded and what builds it does not see the environment of the
# release, where the token for the public repository is.
#
# Needs what tools/fetch-detect.sh needs: x86-64, Docker, curl, gpg, unzip.
# DETECT_CACHE as there.
set -euo pipefail

choice="${CAMHIVE_DETECTOR:-}"
if [ "${1:-}" = --snapshot ]; then shift; choice="${choice:-on}"; fi
[ $# -eq 1 ] || { echo "usage: $0 [--snapshot] <version> | --check" >&2; exit 2; }
version="$1"
case "$choice" in
  on | off) ;;
  *)
    echo "detector: CAMHIVE_DETECTOR is \"$choice\", and a release needs a choice (docs/operations/release.md):
  CAMHIVE_DETECTOR=on   the release carries the object detector, with FFmpeg's H.264 and H.265 decoders
  CAMHIVE_DETECTOR=off  the release has no person detection" >&2
    exit 2 ;;
esac
[ "$version" != --check ] || exit 0
cd "$(dirname "$0")/.."

rm -rf build/extra build/source build/release-header.md # of an earlier release
mkdir -p build

if [ "$choice" = off ]; then
  echo "This release has no person detection: it was built without the object detector \`camhive-detect\`. Motion events work as before." > build/release-header.md
  echo "detector: left out (CAMHIVE_DETECTOR=off)"
  exit 0
fi

cache="${DETECT_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/camhive/detect}"
clean=(env -i PATH="$PATH" HOME="$HOME")
for name in TMPDIR XDG_RUNTIME_DIR DOCKER_HOST DOCKER_CONTEXT DOCKER_CONFIG DOCKER_CERT_PATH DOCKER_TLS_VERIFY \
  http_proxy https_proxy no_proxy HTTP_PROXY HTTPS_PROXY NO_PROXY; do
  [ -z "${!name:-}" ] || clean+=("$name=${!name}")
done
"${clean[@]}" tools/fetch-detect.sh "$cache"
"${clean[@]}" DETECT_CACHE="$cache" DETECT_VERSION="$version" tools/build-detect.sh linux/amd64 linux/arm64

for arch in amd64 arm64; do
  from="build/detect/linux-$arch" to="build/extra/linux_$arch"
  # The version is a string of its own in the binary, so between two NULs.
  LC_ALL=C grep -aqP "\\x00\\Q$version\\E\\x00" "$from/camhive-detect" || { echo "detector: $from/camhive-detect is not of version $version" >&2; exit 1; }
  mkdir -p "$to/executable" "$to/data"
  cp "$from/camhive-detect" "$to/executable/"
  cp "$from"/nanodet_plus_m_320.ncnn.{param,bin} "$to/data/"
  (cd "$to/data" && sha256sum -c --quiet "$OLDPWD/detect/model.sha256")
  # A bundle has no directories, so the names say whose licence each is.
  cp "$from/licenses/ffmpeg.LGPL-2.1.txt" "$to/data/LICENSE.ffmpeg"
  cp "$from/licenses/libjpeg-turbo.md" "$to/data/LICENSE.libjpeg-turbo"
  cp "$from/licenses/libjpeg-turbo.ijg.txt" "$to/data/LICENSE.libjpeg-turbo.ijg"
  cp "$from/licenses/nanodet.Apache-2.0.txt" "$to/data/LICENSE.nanodet"
  cp "$from/licenses/ncnn.txt" "$to/data/LICENSE.ncnn"
done

read -r sum ffmpeg _ < <(grep -E '^[0-9a-f]{64} ffmpeg-[0-9.]+[.]tar[.]xz ' detect/pins.txt)
mkdir -p build/source
cp "$cache/dl/$ffmpeg" build/source/
echo "$sum  build/source/$ffmpeg" | sha256sum -c --quiet -

cat > build/release-header.md <<NOTES
The Linux archives and packages carry the object detector \`camhive-detect\`, for person detection. The Windows bundle has none yet. A hive that updates itself with a \`hive-updater\` of v0.1.12 or older gets the detector with its next deb, rpm or archive, not with the update.

\`camhive-detect\` contains FFmpeg's H.264 and H.265 decoders under the LGPL 2.1 or later. Their source is attached (\`$ffmpeg\`); our changes to it, the detector's own source and the build are in \`detect/\` of this repository, so that anyone can build it with another libavcodec: \`tools/fetch-detect.sh\`, then \`tools/build-detect.sh\`.
NOTES
echo "detector: linux_amd64 and linux_arm64, $version"
