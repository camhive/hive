#!/usr/bin/env bash
# Builds a published release of the hive again, from the public source, and
# compares the result with the checksums published with it:
#
#   tools/verify-release.sh [--source <repository>] [--checksums <file>] <tag>
#
# Read BUILD.md first: it lists what this needs, what a match proves, and that
# the build runs the tag's own scripts with your rights.
#
# --source is the repository the tag is cloned from (https://github.com/camhive/hive),
# --checksums a checksums.txt that lies here already instead of the release's.
# It says for every artefact whether it matches. Exit code
#   0  all match
#   1  something differs or is missing on one side
#   2  nothing was compared
#   3  all match, but the tag's commit is not in the repository's main as it is
#      now, or the repository cannot tell: not 0, because nobody reads the
#      source of a commit that is on no branch, and not 1, because the files
#      are what it gives
#
# Everything happens in build/verify/<tag> of this checkout, which stays, so
# that what differs can be looked at: published/ and source/.
set -euo pipefail
shopt -s inherit_errexit # else a command that fails inside $(...) is passed over there

usage() { echo "usage: $0 [--source <repository>] [--checksums <file>] <tag>" >&2; exit 2; }
gave_up() { echo "verify: $1" >&2; exit 2; }
compared=0 # until then every way out is a 2, whatever failed
trap '[ "$compared" = 1 ] || exit 2' EXIT

source=https://github.com/camhive/hive checksums=""
while [ $# -gt 1 ]; do
  case "$1" in
    --source) source="$2" ;;
    --checksums) [ -f "$2" ] || gave_up "no file $2"; checksums="$(realpath "$2")" ;;
    *) usage ;;
  esac
  shift 2
done
[ $# -eq 1 ] && [[ "$1" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || usage
tag="$1"
[ ! -d "$source" ] || source="$(realpath "$source")"

here="$(cd "$(dirname "$0")" && pwd)"
work="$(dirname "$here")/build/verify/$tag"
rm -rf "$work"
mkdir -p "$work/published"
published="$work/published/checksums.txt"
if [ -n "$checksums" ]; then
  cp "$checksums" "$published"
else
  curl -fsSL --proto =https --proto-redir =https --retry 3 -o "$published" \
    "https://github.com/camhive/hive/releases/download/$tag/checksums.txt" || gave_up "no checksums.txt of $tag"
fi

# list FILE WHOSE: every line is a SHA-256, two spaces and a file name, and no
# name is there twice, or it is not said which of the two was compared.
list() {
  if ! [ -s "$1" ] || grep -qvE '^[0-9a-f]{64}  [^ /]+$' "$1"; then gave_up "$2 is not a list of checksums"; fi
  local twice
  twice="$(awk '{print $2}' "$1" | LC_ALL=C sort | uniq -d)"
  [ -z "$twice" ] || gave_up "$2 names a file twice: $twice"
}
list "$published" "the published checksums.txt"

git clone -q "$source" "$work/source" || gave_up "cannot clone $source"
git -C "$work/source" -c advice.detachedHead=false checkout -q --detach "refs/tags/$tag" || gave_up "$source has no tag $tag"
[ -x "$work/source/tools/goreleaser.sh" ] ||
  gave_up "$tag is older than the first release that can be rebuilt byte for byte (BUILD.md)"
commit="$(git -C "$work/source" rev-parse HEAD)"

stray="" main=refs/remotes/origin/main
if ! git -C "$work/source" show-ref -q --verify "$main"; then
  stray="$source has no branch main, so it cannot tell whether commit $commit of $tag is in it."
elif ! git -C "$work/source" merge-base --is-ancestor "$commit" "$main"; then
  if [ "$(git -C "$work/source" rev-parse --is-shallow-repository)" = true ]; then
    stray="$source is a shallow clone, so it cannot tell whether commit $commit of $tag is in the history of main."
  else
    stray="commit $commit of $tag is NOT in the history of main of $source."
  fi
fi
if [ -n "$stray" ]; then
  stray="verify: WARNING: $stray
verify: WARNING: a release is made from main. A source beside it may be one that nobody has read."
  echo "$stray" >&2
fi

# A release has the object detector or not, and says so by FFmpeg's source.
detector=off
if grep -qE '  ffmpeg-[0-9.]+\.tar\.xz$' "$published"; then detector=on; fi
echo "verify: building $tag, commit $commit, detector $detector"
cd "$work/source" || gave_up "the source is gone" # not on in the tree of the caller
# GoReleaser wants no token to build, and refuses several.
unset GITHUB_TOKEN GH_TOKEN GITLAB_TOKEN GITEA_TOKEN
CAMHIVE_DETECTOR="$detector" GORELEASER_CURRENT_TAG="$tag" tools/goreleaser.sh release --clean --skip=publish || gave_up "the build failed"

"$here/release-files.sh" "$work/source" | sed 's#  .*/#  #' > "$work/built.txt"
[ -s "$work/built.txt" ] || gave_up "the build left no archive and no package"
list "$work/built.txt" "what was built"

awk '
  FNR == NR { published[$2] = $1; next }
  { built[$2] = $1 }
  END {
    for (f in published) {
      if (!(f in built)) print f, "MISSING    published, but not built from this source"
      else if (built[f] != published[f]) print f, "DIFFERENT  published " published[f] ", built " built[f]
      else print f, "match      " built[f]
    }
    for (f in built) if (!(f in published)) print f, "EXTRA      built, but not published"
  }' "$published" "$work/built.txt" | LC_ALL=C sort > "$work/result.txt"

echo
while read -r file verdict; do printf '%-44s %s\n' "$file" "$verdict"; done < "$work/result.txt"
all="$(wc -l < "$work/result.txt")" same="$(grep -c '^[^ ]* match ' "$work/result.txt" || true)"
echo
echo "verify: $same of $all artefacts of $tag match the source of commit $commit"
[ -z "$stray" ] || echo "$stray" >&2
compared=1
[ "$same" = "$all" ] || exit 1
[ -z "$stray" ] || exit 3
