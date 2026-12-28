#!/usr/bin/env bash
# Lists what a release consists of that was built in <tree>, as sha256sum
# does: the archives and packages of dist/ and the sources to publish with
# them (build/source). The bytes are hashed here; no list of the build counts.
#
#   tools/release-files.sh <tree>
set -euo pipefail
cd "$1"
shopt -s nullglob
for f in dist/*.tar.gz dist/*.zip dist/*.deb dist/*.rpm build/source/*; do
  if [ -f "$f" ] && [ ! -L "$f" ]; then sha256sum "$f"; fi
done
