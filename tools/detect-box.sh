#!/bin/sh
# Show the box the object detector runs in on this machine (ADR-0025,
# decision 7): its user, its control group with memory.max, its files. For an
# installed Linux hive, also on a Raspberry Pi; it changes nothing.
#
#   sudo sh detect-box.sh
#
# Exits 0 when a detector runs as the dedicated user with a cap on its memory,
# 1 when something of that is missing (it says what), 2 when none runs: it
# starts with the hive, when the licence has person detection.
UNIT=camhive-hive
NAME=camhive-detect
DIR=/var/lib/camhive-detect
CG=/sys/fs/cgroup

missing=0
miss() { echo "MISSING: $*"; missing=1; }
of() { sed -n "s/^$1:[[:space:]]*//p" "/proc/$pid/status" | tr '\t' ' '; }

[ "$(id -u)" = 0 ] || { echo "run it as root: sudo sh $0" >&2; exit 2; }

echo "== system"
echo "kernel:        $(uname -r) $(uname -m)"
if [ -f "$CG/cgroup.controllers" ]; then echo "cgroup v2:     yes, controllers: $(cat "$CG/cgroup.controllers")"; else miss "cgroup v2"; fi
case " $(cat "$CG/cgroup.controllers" 2>/dev/null) " in
  *" memory "*) ;;
  *) miss "the memory controller (a Raspberry Pi: cgroup_enable=memory in /boot/firmware/cmdline.txt)" ;;
esac
systemctl show "$UNIT" -p Delegate -p OOMPolicy -p MainPID -p ControlGroup

echo "== user"
grep "^$NAME:" /etc/passwd || miss "the user $NAME in /etc/passwd"
id "$NAME" 2>/dev/null

echo "== files"
ls -ldn "$DIR" "$DIR"/* "$DIR"/*/* 2>/dev/null || miss "$DIR"

group="$CG$(systemctl show "$UNIT" -p ControlGroup --value)"
echo "== control group $group"
for f in cgroup.subtree_control main/cgroup.procs detect/cgroup.procs detect/memory.max detect/memory.swap.max detect/memory.current detect/memory.peak detect/memory.events; do
  [ -f "$group/$f" ] && echo "$f: $(tr '\n' ' ' < "$group/$f")"
done

echo "== detector"
pid=
for p in $(find "$group" -name cgroup.procs -exec cat {} + 2>/dev/null); do
  # 15 characters are all the kernel keeps of a name
  [ "$(cat "/proc/$p/comm" 2>/dev/null)" = "$(printf %.15s "$NAME")" ] && pid=$p
done
if [ -z "$pid" ]; then
  echo "none runs. What the hive says:"
  journalctl -u "$UNIT" -b --no-pager 2>/dev/null | grep -i 'object detect\|detector' | tail -5
  exit 2
fi
echo "process:       $pid $(tr '\0' ' ' < "/proc/$pid/cmdline")"
echo "uid:           $(of Uid)"
echo "gid:           $(of Gid)"
echo "groups:        $(of Groups)"
echo "capabilities:  $(of CapEff)"
echo "no_new_privs:  $(of NoNewPrivs)"
echo "seccomp:       $(of Seccomp)"
echo "resident:      $(of VmRSS), peak $(of VmHWM)"
echo "virtual:       $(of VmSize), peak $(of VmPeak)"
echo "address space: $(sed -n 's/^Max address space *//p' "/proc/$pid/limits")"
cgroup=$(sed -n 's/^0:://p' "/proc/$pid/cgroup")
echo "cgroup:        $cgroup"
echo "memory.max:    $(cat "$CG$cgroup/memory.max" 2>/dev/null)"

uid=$(id -u "$NAME" 2>/dev/null)
[ "$(of Uid)" = "$uid $uid $uid $uid" ] || miss "the detector's own user"
[ -z "$(of Groups | tr -d ' ')" ] || miss "a detector without groups"
if [ "$(cat "$CG$cgroup/memory.max" 2>/dev/null)" != 314572800 ] || [ "$(basename "$cgroup")" != detect ]; then
  miss "the cap of 300 MiB; the fallback is an address space of 201326592 bytes"
fi
[ "$missing" = 0 ] && echo "OK: its own user, its own control group, 300 MiB"
exit "$missing"
