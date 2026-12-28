#!/usr/bin/env bash
# Runs GoReleaser for a release: the version pinned here, built from source by
# the Go that compiles the binaries (tools/release-go.sh). Which GoReleaser
# writes the archives and packages shows in their bytes, so a rebuild with
# another one does not match (#166, BUILD.md of the public repository). The
# arguments are GoReleaser's:
#
#   tools/goreleaser.sh release --snapshot --clean
#
# For a new version change both lines and compare two builds
# (docs/operations/release.md, Reproducible builds). GoReleaser's own
# dependencies are those of its go.mod, checked against sum.golang.org.
set -euo pipefail
shopt -s inherit_errexit # else a command that fails inside $(...) is passed over there

GORELEASER=github.com/goreleaser/goreleaser/v2@v2.14.0
GORELEASER_SUM=h1:mruINcfD6UrNexpDUgNPsH9BPf7LTx7E8u1VgsaEKOU=

go="$(cd "$(dirname "$0")" && pwd)/release-go.sh"
answer="$(cd / && "$go" mod download -json "$GORELEASER")" || { echo "goreleaser: cannot fetch $GORELEASER: $answer" >&2; exit 1; }
grep -qF "\"Sum\": \"$GORELEASER_SUM\"" <<< "$answer" || { echo "goreleaser: $GORELEASER does not have the checksum $GORELEASER_SUM: $answer" >&2; exit 1; }

# One build at a time: an archive has hive and hive-updater in the order in
# which their builds ended.
[ "${1:-}" != release ] || set -- release --parallelism=1 "${@:2}"
exec "$go" run "$GORELEASER" "$@"
