# Installing a hive

*[Deutsch](de/install-hive.md)*

A hive is one binary, `hive`, plus the video engine MediaMTX next to it. It
runs as a system service, keeps its data in one directory and talks to the
cloud only after you claim it.

## Requirements

- Linux (x86-64 or ARM64, systemd) or Windows 10/11 (x86-64). Windows on
  ARM is not supported: the video engine has no build for it.
  A Raspberry Pi 4 or 5 with 64-bit Debian works well for a home.
- [Person detection](person-detection.md) needs Linux and hive v0.1.13 or newer;
  a hive on Windows does not have it yet. Which Linux versions it needs is
  [on its page](person-detection.md#which-linux).
- A disk for recordings. Budget roughly 1 GB per camera per hour at 1080p
  H.264; a 1 TB disk holds about a month of one camera, or a week of four.
- Outbound internet to `gw.camhive.app:8443` and `relay.camhive.app:8444`.
  No port forwarding is needed.
- The computer's clock must be right. Keep NTP on; a clock that is behind
  makes the hive reject access tokens.

## Linux with deb or rpm

```bash
sudo dpkg -i camhive-hive_*_linux_amd64.deb     # or: sudo rpm -i camhive-hive_*_linux_amd64.rpm
```

The package installs the hive and its video engine in `/usr/lib/camhive`
(`hive`, `mediamtx`), links `/usr/bin/hive` there, registers the
`camhive-hive` service and starts it. Data lives in `/var/lib/camhive`, the
configuration in `/etc/camhive/hive.yaml`. Licences are in
`/usr/share/doc/camhive-hive`. The package also makes a system user
`camhive-detect`, which nobody can log in as.
[Person detection](person-detection.md) runs as this user, so that it cannot
read your recordings or settings.

Then claim:

```bash
sudo hive claim --api https://api.camhive.app
```

## Linux from the archive (any distribution, Raspberry Pi)

Download `hive_<version>_linux_<arch>.tar.gz` and unpack all of it into a
directory of its own; delete an older archive in your download folder first.
The files belong together: the hive looks for the others beside itself, and
`bundle.json` lists what belongs to this version. Copying single files out of
the archive gives a hive without some of its features.

```bash
sudo mkdir -p /usr/local/lib/camhive
```

```bash
sudo tar -xzf hive_*_linux_*.tar.gz -C /usr/local/lib/camhive --no-same-owner
```

```bash
sudo ln -sf /usr/local/lib/camhive/hive /usr/local/bin/hive
```

If recordings should go to another disk (typical on a Raspberry Pi with a USB
drive), set the data directory **when installing**: it is written into the
service definition.

```bash
sudo CAMHIVE_DATA_DIR=/media/usb/camhive hive install
```

```bash
sudo CAMHIVE_DATA_DIR=/media/usb/camhive hive claim --api https://api.camhive.app
```

```bash
sudo hive start
```

#### An external disk: mount it from fstab, by UUID

Mount the disk from `/etc/fstab` **before** `hive install`, by its UUID and
with `nofail`, never through the desktop's automount (the folders under
`/media/<user>/` that appear when you plug a disk in): the automount comes
only after someone logs in, and a USB disk that drops out and comes back
gets another device name and a fresh mount the hive does not know. Prefer
ext4; NTFS works but marks the whole disk dirty after one lost write and
then refuses to mount it for writing until it is repaired on Windows.

```bash
sudo blkid /dev/sda1
```

Note the `UUID="…"`, create the mount point and add one line to `/etc/fstab`
(here for ext4 at `/mnt/cameras`):

```bash
sudo mkdir -p /mnt/cameras
```

```
UUID=0a1b2c3d-…  /mnt/cameras  ext4  defaults,nofail,x-systemd.device-timeout=30s  0  2
```

```bash
sudo mount -a
```

Then install with `CAMHIVE_DATA_DIR=/mnt/cameras/camhive`. When the data
directory, or `archive_dir` in `hive.yaml`, is on another disk than the
system, the service gets `RequiresMountsFor=` for it, and once the hive has
its identity there also `ConditionPathExists=…/hive.key`. The hive keeps
these lines in `/etc/systemd/system/camhive-hive.service.d/mounts.conf`:
`hive install` writes it, `hive move-data` rewrites it for the new disk,
and every start of the service brings it up to date, effective from the
start after. So a hive installed before version 0.1.11 is covered after
its second start on 0.1.11; to cover it at once, run `hive install` again
with the same `CAMHIVE_DATA_DIR` after updating.
systemd then never starts the hive while the disk is missing. A hive that
finds its data directory empty on the system disk while the service expects
a disk there does not become a new, unclaimed hive: it waits, `hive status`
says `NOT RECORDING … disk_not_mounted`, and it starts by itself within 30
seconds once the disk is mounted. (The cloud cannot hear from it meanwhile
and reports it offline; and since `hive.yaml` is on that disk, it answers
`hive status` on the default address 127.0.0.1:16016 until then.) After a boot without the disk, mount it and run
`sudo hive start`.

If the disk goes away while the hive runs, the hive notices within a
minute, says **Recording stopped** (a notification at once, a red banner in
the app, `hive status`) and keeps running. When the disk is back, restart
the hive (`sudo hive restart`): it still holds the files of the old mount.

Everything the hive owns is under the data directory: `hive.yaml`
(configuration), `hive.key` (its identity, never share it), `hive.db`,
`archive/`, `exports/`, `logs/hive.log`, `engine/` (MediaMTX config and log).

`archive/` holds a folder per camera and stream, and in each a folder per
day (`2026-12-21`, the hive's local date) with that day's recordings, plain
MP4 files any player opens (`.mp4.age` with archive encryption on). The
recording being made lies beside the day folders until it is finished; an
updated hive moves the recordings of older versions into day folders 15
minutes after it starts. To keep a day's footage, copy its folder.

### Replace the disk

When the disk is failing (the app shows a banner, see
[Troubleshooting](troubleshooting.md#the-disk-is-failing)), or simply full,
move the hive to a new one. First copy these files from the data directory to
another place by hand, in this order; they are small, and without them the
hive cannot be restored:

1. `hive.key`: the hive's identity
2. `cloud.json`: its claim (with `hive.crt` and `cloud-ca.crt` beside it)
3. `hive.yaml`: its settings (`/etc/camhive/hive.yaml` when the hive was
   installed without `CAMHIVE_DATA_DIR`)
4. `archive-key/`: the keyring; without it an encrypted archive is lost
5. `hive.db`: cameras, the index, sharing and the activity log

Then connect and mount the new disk (in `/etc/fstab` by UUID with `nofail`,
as in [An external disk](#an-external-disk-mount-it-from-fstab-by-uuid), not
through the desktop's automount; ext4 or another Linux file system, not FAT,
exFAT or NTFS) and run, with a plain
directory name (letters, digits, `/ . - _`; no spaces, no shell characters
such as `; & | $ * ?`):

```bash
sudo hive move-data /mnt/newdisk/camhive
```

The command refuses a directory on the disk being replaced. It restarts the
hive so that it answers but does not record, copies and verifies (size and
SHA-256, read back from the disk) the files above, `exports/` and then the
footage, newest first, until the new disk would be 80 % full or reach the
hive's free-space floor (`min_free_gb`); older footage stays on the old
disk. A segment the old disk cannot read is left there and counted; the
move goes on. While it copies, the app shows the hive and its recordings,
and you can sign in and unlock the archive, but changes (cameras,
settings, the local login, new exports) are refused with "The hive is
moving to a new disk" until the move ends; `hive.db` is copied again at the
end with the events and sign-ins of that time. Then it points the service at the new directory (a
drop-in, `/etc/systemd/system/camhive-hive.service.d/data-dir.conf`, with
`RequiresMountsFor=` and `ConditionPathExists=` for the new disk),
starts the hive there and waits until it answers; if it does not start,
the old definition comes back and the hive runs from the old disk again.
It prints what did not fit or could not be read and never deletes or
changes anything on the old disk. `archive/` or `archive-key/` may be links
to another disk: their targets are copied. The app's **Settings →
Recordings and disk → Move to a new disk** shows the same steps and the progress.

If the command is cut off (power, a full disk), run it again with the same
directory: it goes on where it stopped and does not copy again what is
already verified. Until it finishes the hive does not record; `hive status`
says so. To give the move up and record from the old disk again (this
works also when the service already points at the new directory; the
service definition is put back as it was before the move):

```bash
sudo hive move-data --cancel
```

The guided move needs Linux with systemd (deb, rpm or `hive install`).
Elsewhere, stop the service, copy the data directory by hand and install
the service again with `CAMHIVE_DATA_DIR` set to the new place.

## Windows

Unpack `hive_<version>_windows_amd64.zip` into `C:\Program Files\Camhive`
(it contains `hive.exe` and the video engine `mediamtx.exe`; keep them
together), then from an **administrator** PowerShell:

```powershell
cd 'C:\Program Files\Camhive'; .\hive.exe install; .\hive.exe claim --api https://api.camhive.app; .\hive.exe start
```

A hive on Windows records, plays and notifies of motion like any other, but has
no [person detection](person-detection.md) yet.

Data lives in `C:\ProgramData\Camhive`. The service is called `camhive-hive`
and shows as "Camhive Hive" in Services.

## Claiming

`hive claim` prints:

```
Claim code: 7K3M-Q2XD
Enter it in the Camhive app (Add hive) within 10 minutes. Waiting...
```

In the app choose *Add hive*, type the code (case does not matter, the dash is
optional), give the hive a name and confirm. The command then prints
`Claimed. Hive id hv_…` and asks you to restart the service:

```bash
sudo hive restart
```

A hive can be claimed once. To move it to another account, remove it in the
app (Hive → *Settings* → *Remove this hive* → **Remove hive**), delete
`cloud.json` from the data directory and claim again. Recordings stay on
disk.

## Service commands

| Command | Effect |
|---|---|
| `hive status` | `running`, `stopped` or `unknown`, then what the running hive reports: its version, the last update or rollback, the version on offer, whether this command is older than the hive, whether its [video engine was restarted](troubleshooting.md#the-video-engine-was-restarted-by-itself), and one `lan: https://<address>:<port>` line per local address (for opening the hive [without internet](connection.md#without-internet-opening-the-hive-by-its-address)). Exits 0 whether or not a hive answers, 1 only when the service state cannot be read; scripts read the first line |
| `hive start` / `stop` / `restart` | Control the service |
| `hive install` / `uninstall` | Register or remove the service; footage is kept, and on Linux the system user `camhive-detect` that `install` makes. The service runs `hive-updater`, which runs the hive (see Upgrading) |
| `hive run` | Run in the foreground (for trying things out) |
| `hive diag` | Write a diagnostic bundle, see [Troubleshooting](troubleshooting.md) |
| `hive version` | Version, commit and build date of this command, marked `(this binary)`, then the running hive's version; `hive --version` prints only the first line |
| `hive update` | Ask `hive-updater` to install an available update now (needs root / Administrator); the same as Update now in the app |
| `hive move-data <new-dir>` | Move the hive to a new disk (root; see [Replace the disk](#replace-the-disk)); `--cancel` gives an unfinished move up |

With a custom data directory, a command run without `CAMHIVE_DATA_DIR` uses
the one in the installed service definition (Linux); otherwise prefix it with
`CAMHIVE_DATA_DIR=…`, or the command looks in the default location.

## Ports the hive uses

| Port | Where | Purpose |
|---|---|---|
| 16016/tcp | localhost only | Plain local API |
| 16443/tcp | all interfaces | TLS local API for the web app on your network and for the relay |
| 8890/udp | all interfaces | WebRTC live video (`engine_webrtc_udp_port`) |
| 8889, 9997/tcp | localhost only | MediaMTX internals (`engine_webrtc_port`, `engine_api_port`) |
| one free port/tcp, chosen at start | localhost only | Camera streams handed from the hive to MediaMTX |

Open 16443/tcp and 8890/udp on the computer's own firewall if it has one. Nothing
needs to be opened on your router. If another program already uses one of the
MediaMTX ports, move it in `hive.yaml`
([configuration reference](../operations/config-reference.md#hive-hiveyaml)).

## Upgrading

The service runs `hive-updater`, a small process that starts the hive,
restarts it if it stops or [hangs](troubleshooting.md#the-hive-was-restarted-by-itself), and installs signed updates. A new version runs
beside the old one; if it is not healthy within five minutes (the hive
answers and every camera that recorded before records again), the
updater goes back to the old version on its own and never tries that one
again. How it is secured: [Hive updates](../security/updates.md) in the
developer documentation.

**In the app:** Hive → *Settings* → *Updates* (owner only) shows the running
version, an update that is waiting, and the last update or rollback. There
you choose automatic or manual updates, the update window and the
channel, and **Update now** installs a waiting update at once, whatever
the mode or window. With automatic updates a waiting version shows when it
will install (in the window); a version that needs a newer `hive-updater`
says to install the current package instead, since Update now cannot
install it. The result (updated, or rolled back) appears in the hive's
activity log. Update settings need a sign-in through Camhive; the local
emergency sign-in cannot change them. The app writes your choices into `hive.yaml`; the
hive picks them up at its next update check, within a minute of saving,
without a restart. A hive whose updater is older than v0.1.7 reads `hive.yaml`
only when its service starts: the app says so, and `sudo hive restart`
(or installing the current package) applies the change. A feature that
needs a newer hive shows which version brings it; the owner gets
**Update now** there too.

Settings in `hive.yaml` (the first three are also in the app):

| Setting | Default | Meaning |
|---|---|---|
| `updates` | `automatic` | `manual`: the hive only tells you an update is available; Update now in the app or `hive update` installs it. Security fixes wait too |
| `update_window` | `02:00-05:00` | When automatic updates may install, the hive's local time, `HH:MM-HH:MM` with two different times; may cross midnight. Security fixes do not wait |
| `update_channel` | `stable` | `beta` for earlier releases |
| `update_url` | `https://updates.dev.camhive.app` | Where signed update information comes from; it is checked against keys built into the hive, so the server itself is not trusted. Not changeable from the app |

Edits to these settings in `hive.yaml` by hand apply the same way: at the
next check, without a restart (from v0.1.7 on).

The updater keeps its versions in `/var/lib/camhive-updater` (Windows:
`C:\Program Files\Camhive\updater`), readable only by root /
Administrators, never in the data directory. Installed updates and
rollbacks appear in the activity log.

**How you notice an update:** the hive checks the channel once an hour and
installs within the window. The activity log of the hive shows
`update.available` when a new version is found, `update.applied` when it
runs, and `update.rolled_back` if the new version was not healthy
(`update.not_rolled_back` if the hive could not go back; *Updates* says why); the
service log prints `hive started ... version=` with the running version.
The `hive` command you type is the binary the package installed; the
updater runs its own copy of the newer version, so the two can differ.
Both commands ask the running hive over its local API (`listen_addr`):

```
$ hive status
running
hive: 0.1.6 (a73f337ca539, 2026-11-15)
last update: 0.1.5 -> 0.1.6, applied 2026-11-16 03:12 +01:00
update on offer: 0.1.7
this command: 0.1.5 (0af03ceebac1), older than the running hive; hive-updater runs its own copy
lan: https://192.168.1.23:16443

$ hive version
camhive-hive 0.1.5 (0af03ceebac1) (this binary)
built from: https://github.com/camhive/hive/commit/0af03ceebac1
how to check a release: https://github.com/camhive/hive/blob/main/BUILD.md
running hive: 0.1.6 (a73f337ca539, 2026-11-15)
this command: 0.1.5 (0af03ceebac1), older than the running hive; hive-updater runs its own copy
```

`last update` says `rolled_back` when the new version was not healthy, with
a line for each [camera that was the reason](#when-the-hive-goes-back-to-the-old-version);
`needs a package install` names a version the updater cannot install by
itself. An older command is harmless: install the new package when it
comes out, or ignore it. `built from` is the public source of this binary; the
page below it says how to build a release again and compare it with ours. `hive: not answering on 127.0.0.1:16016` means no
hive runs there (stopped or still starting). Without the right to read
`hive.yaml` the commands say `hive.yaml not readable, tried the default
127.0.0.1:16016` and ask there; if `listen_addr` was moved, run them with
`sudo`. Hives on
v0.1.4 or older have no updater yet and need one manual install of the new
package or archive. So does a hive that you installed as v0.1.12 or older, once,
to get [person detection](person-detection.md): its updater installs the new
version without the detector.

- **deb or rpm:** install the new package. The service, its data directory
  (`CAMHIVE_DATA_DIR`), identity, configuration and recordings are kept;
  a service that ran the hive directly is moved to the updater.
- **Archive:** unpack the new archive as in
  [Linux from the archive](#linux-from-the-archive-any-distribution-raspberry-pi),
  then set the service up again, once, so that it runs the new files and
  gets what newer versions need (`hive-updater`, the system user
  `camhive-detect`, its own control group). Recordings, settings and the claim
  stay.

  If you installed with `CAMHIVE_DATA_DIR`, repeat it with the same
  directory, or the hive starts on an empty one:

  ```bash
  sudo hive stop && sudo hive uninstall && sudo CAMHIVE_DATA_DIR=/media/usb/camhive hive install && sudo hive start
  ```

  Only if you installed without it:

  ```bash
  sudo hive stop && sudo hive uninstall && sudo hive install && sudo hive start
  ```

  If your hive was in `/usr/local/bin` before, delete the old `mediamtx` and
  `hive-updater` there. For later versions unpack the archive into the same
  directory and run `sudo hive restart`. Always unpack the whole archive: a
  mix of two versions is not taken over, and the hive goes on with the
  version it ran before (its activity shows "Update refused").

### When an update waits

After a start the hive runs for 5 minutes before an update is installed, also one
that you asked for. Only then is it known which cameras record, and a new version
that breaks one can be noticed. You need not ask again; *Updates* in the app and
`hive status` say when it goes on.

An update also waits while the disk with the hive's data is missing. `hive status`
says so; the app cannot reach the hive then. The update is tried again when the
disk is back.

A hive that does not work gets the update anyway: it may be the one that repairs
it. That is a hive that keeps stopping, does not answer its updater for two to
three hours, or waits for its data disk for a day. Outside manual mode it comes in
the next update window at the latest. The cameras are not compared then, and
*Updates* and `hive status` say so. Check that your cameras record.

### When the hive goes back to the old version

The hive keeps a new version when every camera that recorded before the update
records again within 5 minutes. Otherwise it goes back to the old version and
does not try the new one again; the next release it tries as usual. *Updates* in
the app and `hive status` name the cameras that were missing and what the new
version saw, for example "The hive reaches the camera but gets no video". When
they name no camera, the new version did not start or did not answer, or the
hive could only compare how many cameras recorded before and after.

A camera that happened to be unplugged or switched off in those minutes counts
too. If that was all, wait for the next release, or install the package of this
one.

Some cameras a hive refuses on purpose, to protect the camera's login: one that
refers the hive to another address, or one that wants its password unencrypted
although it did not before. When a new version brings a new rule of this kind,
the camera it refuses does not hold the update back. The camera is offline after
the update, and its page says [why and what to
do](cameras.md#why-a-camera-is-offline). If the old version has the same rule, the
hive goes back, and *Updates* says so next to the camera: either the new version
applies the rule wrongly, or the camera changed during the update. Then look at
the camera first; if it records, wait for the next release.

This needs a hive installed from a package or archive newer than v0.1.13; updates
alone do not bring it. An older installation goes back for every camera that the
new version refuses, and names none: install the current package once.
