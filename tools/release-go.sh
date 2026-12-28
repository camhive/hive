#!/usr/bin/env bash
# Runs the Go that compiles releases, with the arguments of the go command:
#
#   tools/release-go.sh version
#
# It is go.dev's build of the version that .goreleaser.yaml names
# (GOTOOLCHAIN), taken from Go's module cache and never from this machine:
# left to itself the go command would take an installed Go of the same name,
# which a distribution may have changed, and that makes other binaries
# (#166, BUILD.md of the public repository). For a new version change it there
# and the checksum here; the script prints the one it found.
#
# Needs any Go from 1.21 on x86-64 Linux, to fetch the other.
set -euo pipefail
shopt -s inherit_errexit # else a command that fails inside $(...) is passed over there

GO_SUM=h1:sPYjVmg/vHAi/rEghTfQ5CSKqd8QbAv6L5gH4KGPkms= # as in sum.golang.org, of the linux-amd64 toolchain

config="$(cd "$(dirname "$0")/.." && pwd)/.goreleaser.yaml"
[ "$(uname -sm)" = "Linux x86_64" ] || { echo "release-go: releases are built on x86-64 Linux, this is $(uname -sm)" >&2; exit 1; }
version="$(sed -n 's/^ *- GOTOOLCHAIN=//p' "$config")"
[[ "$version" =~ ^go1\.[0-9]+\.[0-9]+$ ]] || { echo "release-go: GOTOOLCHAIN in $config is \"$version\", not one exact version" >&2; exit 1; }

# Nothing from `go env -w` or the caller changes what is compiled or lets a
# module in unchecked. GOPROXY stays the caller's: where a module comes from
# does not matter when its checksum has to match.
unset GOROOT
export GOENV=off GOFLAGS= GOWORK=off GOSUMDB=sum.golang.org GONOSUMDB= GONOSUMCHECK= GOPRIVATE= GOINSECURE= GOEXPERIMENT=

module="golang.org/toolchain@v0.0.1-$version.linux-amd64"
answer="$(cd / && GOTOOLCHAIN=local go mod download -json "$module")" || { echo "release-go: cannot fetch $module: $answer" >&2; exit 1; }
field() { sed -n 's/^[[:space:]]*"'"$1"'": "\(.*\)",\{0,1\}$/\1/p' <<< "$answer"; }
[ "$(field Sum)" = "$GO_SUM" ] || { echo "release-go: $module has the checksum $(field Sum), not $GO_SUM" >&2; exit 1; }
root="$(field Dir)"
# The module cache has no executables; the go command does the same on first use.
find "$root/bin" "$root/pkg/tool" -type f ! -perm -u+x -exec chmod a+x {} +

export PATH="$root/bin:$PATH" GOTOOLCHAIN="$version"
[ "$(go env GOROOT)" -ef "$root" ] || { echo "release-go: $(go env GOROOT) runs instead of $root" >&2; exit 1; }
exec go "$@"
