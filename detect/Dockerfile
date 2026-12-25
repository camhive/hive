# The builder of camhive-detect (ADR-0025, decision 2): Debian 11, so the
# binaries need glibc 2.31 and nothing newer, with Debian's own cross
# toolchain for arm64. tools/fetch-detect.sh builds this image; the build
# itself then runs in it without a network (tools/build-detect.sh).
#
# Base image by digest, packages from one day's snapshot of the Debian
# archive. The snapshot is read over plain HTTP because the base image has no
# CA certificates; apt checks every package against Debian's signature.
#
# Check-Valid-Until is off because the Release files of a past day have
# expired by design. What that gives up is apt's protection against being
# served an old archive: somebody on the path could hand out another day's
# packages, still signed by Debian, with bugs fixed since. The build records
# the versions it got in builder-packages.txt, next to the binary.
FROM debian:11-slim@sha256:70509c95d1857a3704c0a5d92ee2e0adac95f612a9386889d70760bfd7c1ebba
RUN set -eu; \
    day=20260824T000000Z; \
    { echo "deb http://snapshot.debian.org/archive/debian/$day bullseye main"; \
      echo "deb http://snapshot.debian.org/archive/debian-security/$day bullseye-security main"; \
    } > /etc/apt/sources.list; \
    apt-get -o Acquire::Check-Valid-Until=false -o Acquire::Retries=5 update -q; \
    DEBIAN_FRONTEND=noninteractive apt-get install -q -y --no-install-recommends \
      cmake make nasm patch unzip xz-utils file gcc g++ libc6-dev \
      gcc-aarch64-linux-gnu g++-aarch64-linux-gnu libc6-dev-arm64-cross; \
    rm -rf /var/lib/apt/lists/*
