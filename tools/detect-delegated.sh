#!/usr/bin/env bash
# Run the tests that need a real control group of their own (ADR-0025,
# decision 7), without root: as a service of the user's systemd with
# Delegate=yes, the way the hive's service runs. Needs cgroup v2; with
# CAMHIVE_DETECT_DIR the built sidecar runs there too.
set -euo pipefail

cd "$(dirname "$0")/.."
bin="$(mktemp -d)"; trap 'rm -rf "$bin"' EXIT
for pkg in internal/detect internal/detect/confine; do
  test="$bin/${pkg##*/}.test"
  go test -c -o "$test" "./$pkg"
  # MemoryMax: a test that takes more than it should must not take the machine.
  systemd-run --user --wait --pipe --collect --quiet --unit "camhive-test-$$-${pkg##*/}" \
    -p Delegate=yes -p MemoryMax=2G -p WorkingDirectory="$PWD/$pkg" \
    -E CAMHIVE_DELEGATED=1 -E CAMHIVE_DETECT_DIR="${CAMHIVE_DETECT_DIR:-}" \
    "$test" -test.v -test.count=1 -test.run 'AtItsCap|ForReal'
done
