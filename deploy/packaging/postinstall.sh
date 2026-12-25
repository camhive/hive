#!/bin/sh
# After installing or upgrading the package: run the service on
# hive-updater (ADR-0018) and (re)start it so the new bundle is seeded and
# a changed delegate.conf applies (#204).
# An existing service keeps its CAMHIVE_DATA_DIR: losing it would start
# the hive on an empty data directory, unclaimed.
set -e
HIVE=${HIVE:-/usr/bin/hive}
PASSWD=${PASSWD:-/etc/passwd}
UNIT=camhive-hive
# The user the object detector runs as (ADR-0025, decision 7), before the
# hive starts and looks for it; `hive install` makes the same one. Without it
# the hive has no detection and records as ever. An existing one stays as it
# is: the hive refuses one that may more than this. Looked for where the hive
# looks, not with getent: one from a directory service does not count.
grep -q '^camhive-detect:' "$PASSWD" ||
  useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin camhive-detect ||
  echo "camhive-hive: no user camhive-detect in /etc/passwd, so no person detection" >&2
command -v systemctl >/dev/null 2>&1 || exit 0
# By its ExecStart=: the package's own drop-in (delegate.conf) is there
# before any unit is, and systemctl may show that alone.
if systemctl cat "$UNIT" 2>/dev/null | grep -q '^ExecStart='; then
  if ! systemctl cat "$UNIT" | grep -q 'hive-updater'; then
    data=$(systemctl show -p Environment --value "$UNIT" | tr ' ' '\n' | sed -n 's/^CAMHIVE_DATA_DIR=//p')
    systemctl stop "$UNIT" >/dev/null 2>&1 || true
    "$HIVE" uninstall >/dev/null 2>&1 || true
    if [ -n "$data" ]; then
      CAMHIVE_DATA_DIR="$data" "$HIVE" install
    else
      "$HIVE" install
    fi
  fi
else
  "$HIVE" install >/dev/null 2>&1 || true
fi
systemctl daemon-reload
systemctl enable "$UNIT" >/dev/null 2>&1 || true
systemctl restart "$UNIT" >/dev/null 2>&1 || "$HIVE" start || true
