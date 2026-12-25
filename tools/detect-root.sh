#!/usr/bin/env bash
# Run what only root can prove about the object detector's box (ADR-0025,
# decision 7), as root in Debian containers without a network: once outside a
# service, under RLIMIT_AS, and once in a control group of its own with
# memory.max. The first one also proves what `sudo detectscore` leaves alone
# (docs/dev/person-threshold.md). The containers make the user and write in /var/lib, /etc/camhive
# and their own control group; nothing of this machine is touched. Needs
# Docker 28 or later with cgroup v2, the image debian:12 and
# CAMHIVE_DETECT_DIR, the built sidecar (task detect:build).
set -euo pipefail

cd "$(dirname "$0")/.."
: "${CAMHIVE_DETECT_DIR:?the directory of the built sidecar}"
bin="$(mktemp -d)"; trap 'rm -rf "$bin"' EXIT
chmod 755 "$bin"
CGO_ENABLED=0 go test -c -o "$bin/detect.test" ./internal/detect
CGO_ENABLED=0 go test -c -o "$bin/confine.test" ./internal/detect/confine
CGO_ENABLED=0 go test -c -o "$bin/detectscore.test" ./tools/detectscore

# SYS_RESOURCE as the service has it: root sets another user's limits with it.
box=(docker run --rm --init --network none --memory=2g --memory-swap=2g --cpus=4 --cap-add SYS_RESOURCE
  -v "$bin:/t:ro" -v "$PWD/tools/detect-box.sh:/detect-box.sh:ro" -v "$(cd "$CAMHIVE_DETECT_DIR" && pwd):/sidecar:ro"
  -e CAMHIVE_DETECT_DIR=/sidecar -e CAMHIVE_ROOT_CONTAINER=1)

echo "== outside a service"
"${box[@]}" debian:12 sh -ec '
  /t/confine.test -test.v -test.skip TestCreateUser # it reads the repository; the others make the user for real
  /t/detect.test -test.v -test.run "AsRoot|DiesWithTheHive|IsLimitedWithout"
  /t/detectscore.test -test.v -test.run AsRoot'

echo "== in the control group of a service"
# seccomp: Docker answers clone3, which starts a process in a control group,
# with ENOSYS otherwise.
"${box[@]}" --security-opt writable-cgroups=true --security-opt seccomp=unconfined -e CAMHIVE_DELEGATED=1 -e CAMHIVE_BOX_SCRIPT=/detect-box.sh debian:12 sh -ec '
  cd /sys/fs/cgroup
  mkdir init camhive-hive.service
  for pid in $(cat cgroup.procs); do echo "$pid" > init/cgroup.procs || true; done
  echo +memory > cgroup.subtree_control
  sh -c "echo \$\$ > camhive-hive.service/cgroup.procs; exec /t/confine.test -test.v -test.run ForReal"'
