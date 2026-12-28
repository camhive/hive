# Troubleshooting

*[Deutsch](de/troubleshooting.md)*

## Messages in the app and what they mean

Cloud (account, hives, sharing):

| Message | Cause | What to do |
|---|---|---|
| Wrong e-mail or password / Too many attempts | Ten failed sign-ins | Wait 15 minutes or reset the password |
| Confirm your e-mail first | Code not entered yet | Enter the code from the e-mail on the *Confirm e-mail* page. No e-mail, or the code expired: look in the spam folder, then choose *Send the code again* on that page; the old code stops working. Page closed: *Create account* with the same e-mail address opens it again and sends a new code |
| Unknown or expired code | Hive claim code older than 10 minutes, e-mail confirmation code older than 15 minutes, or mistyped | Run `hive claim` again / for the e-mail, choose *Send the code again* on the *Confirm e-mail* page |
| This hive is already claimed | The hive belongs to an account | Remove it there, delete `cloud.json`, claim again |
| This is over a limit of the plan | A limit of our cloud (hives, people you share with, push devices) | The box shows the number; free a slot, or see *Plan* |
| Slow down a little, on a hive's page | The hive was opened very often within minutes: many reloads, many tabs | Leave the page open: it tries again by itself after a minute. Close tabs you do not need |
| The hive did not answer | Hive offline or unreachable | See "Hive offline" below |
| The hive is already removed | Acting on a revoked hive | Claim it again |

Hive (recordings, cameras, live):

| Message | Cause | What to do |
|---|---|---|
| The hive's clock is behind | Computer time behind the cloud by more than a minute | Enable NTP: `sudo timedatectl set-ntp true` (Raspberry Pi has no clock battery) |
| The hive rejected the access token | The hive has not received the cloud's signing keys, or they changed | Restart the hive; check the log for `keys.set` |
| The access token expired | Page open for a long time | Reload |
| The hive has no valid licence yet | Never connected to the cloud since claim | Check it is online on the home page |
| The hive is still starting up | Engine or storage not ready | Wait ten seconds; if it stays, check MediaMTX is installed |
| The hive's video engine reported an error | MediaMTX rejected a camera or path | `engine/mediamtx.log` in the data directory |
| The camera did not answer / refused the login | Network or credentials | `ffprobe` the RTSP URL from another computer |
| The camera refers the hive to another address | The camera answered with a redirect, often to HTTPS; the hive does not follow, so that the login goes nowhere else | Turn the redirect off in the camera's settings; check the address |
| The camera now asks for its password unencrypted | It took the login with Digest before and now offers Basic only; the hive sends nothing | Check that the device at the address is still your camera, then [set it back to Digest](cameras.md#a-camera-that-takes-its-login-only-unencrypted). Entering the login again sends the password unencrypted |
| Another device answers at that address | Changing a camera's address to one where a different camera or device answers | Check the IP; if you replaced the camera, confirm *It is a new camera* |
| The recording is damaged at this point | A failing disk, a power cut, or a file changed on the disk: the hive cannot read this recording from here on | Pick a later moment, the other recordings are not affected. The hive's log names the file. If it happens again, check the disk ([The disk is failing](#the-disk-is-failing)) |
| The browser cannot hold all the pictures it needs | The camera sends I-frames (keyframes) too rarely for its bit rate | Set a [shorter I-frame interval](cameras.md#main-and-sub-streams) in the camera; export the moment to see it |
| Unexpected error (code) | Something we did not translate | Send the code with your report |

## Hive offline

On the home page the hive shows a grey dot.

1. `hive status` on the hive. If stopped: `sudo hive start`.
2. `journalctl -u camhive-hive -n 50` (Linux) or `logs\hive.log` in the data
   directory (Windows). Look for `connected` or the reason it is not.
3. A hive restarted with a different data directory starts with a **new
   identity** and is not your claimed hive. Make sure the service was installed
   with the same `CAMHIVE_DATA_DIR` you claimed with.
4. Check the clock (`timedatectl`). mTLS fails with a wrong date.
5. Firewall: outbound 8443 and 8444 to `*.camhive.app`.

## Nothing plays, Live works but Archive does not

Live and Archive take different roads (see [Connection](connection.md)). If
Live works and Archive says the hive did not answer:

- Hive → *Settings* → *Connection* → *Details*: is the certificate still *self-signed*? Browsers refuse it
  on the relay road. Wait for the Let's Encrypt one; it is requested on every
  reconnect and every ten minutes.
- Path "Unreachable" with local addresses listed: your router blocks the local
  name. Allow `h.camhive.app` in its DNS rebind settings.

## Cameras not found

- A camera that worked and went offline after a router restart probably got a
  new address. On the hive's own network the hive finds it again within
  minutes (see [When a camera gets a new address](cameras.md#when-a-camera-gets-a-new-address));
  otherwise enter its new address in *Edit* and reserve it in the router.

- Discovery uses multicast on your LAN; cameras on another subnet or on guest
  Wi-Fi are invisible to it. Use the manual address.
- Many cameras need ONVIF switched on in their own settings, sometimes with a
  separate ONVIF user.
- RTSP paths differ per vendor; see the table in [Cameras](cameras.md).

## A camera is offline

Open the camera, or look at the list: the app says why the hive's last attempt
to connect failed and what to do. All reasons are in
[Why a camera is offline](cameras.md#why-a-camera-is-offline). If all of them went
offline at the same moment, look at the hive first: `hive status` on its computer
says whether its video engine hangs
([more](#the-video-engine-was-restarted-by-itself)).

## Person detection is paused, or shows nothing

The reasons of a pause and what to do about each are in
[When detection is paused](person-detection.md#when-detection-is-paused). When
the app shows nothing about persons at all, see
[The app shows nothing about persons](person-detection.md#the-app-shows-nothing-about-persons).

## Port already in use when starting

`listen tcp 127.0.0.1:16016: bind: address already in use` means another hive
process is running, typically a foreground `hive run` next to the service.
Stop one of them.

`port 9997/tcp is not free` (or 8889/tcp, 8890/udp) in the hive's log and in
`hive status` is about its video engine: see
[Recording stopped](#recording-stopped).

## Recording stopped

The hive checks once a minute that it records: that the folder it records
into is there, on the same disk as when it started, and takes a small
write; that its database answers without disk errors; that its video engine
runs; and, while a camera is online, that a new recording started within `recording_stall_minutes`
(default 10) plus one segment's length. A missing, moved or unmounted disk
counts at once; a failed write, database errors, a missing video engine and a stall only when the
next check finds them too. When one of these fails, the owner
gets a notification at once ("storage" group, never in a summary; a
further stop within 15 minutes of the last one is told when they are
over, unless the hive records again by then), the app
shows a red banner **Recording stopped at <time>: <reason>** on the hive page
and above a camera's recordings, and `hive status` prints
`NOT RECORDING since …`. The hive tells the cloud directly, without its
disk, and keeps telling it until the cloud confirms; when the app cannot
reach the hive it shows what the hive last told the cloud. When recording
works again, the owner gets "records again" on the same channels.

| Reason | What happened | What to do |
|---|---|---|
| the disk is not mounted | the disk's mount point (from `/etc/fstab`) is an empty folder on the system disk: the disk was absent at boot | connect the disk, `sudo mount -a`, restart the hive |
| the folder is gone | the disk was unplugged, or its mount was lost (a USB disk that dropped out) | connect the disk, mount it (`sudo mount -a` with the fstab line from [An external disk](install-hive.md#an-external-disk-mount-it-from-fstab-by-uuid)), restart the hive |
| on another disk | the disk was mounted again as a new device, or the folder now is on the system disk | restart the hive (`sudo hive restart`) |
| cannot write | the disk is full, read-only after errors, or the folder's permissions changed | see [The disk is failing](#the-disk-is-failing) and `hive status` |
| database errors | `hive.db` answers with I/O or corruption errors | restart the hive; if it stays, the disk is failing |
| its video engine does not run, does not answer or takes no camera, and `hive status` says **does not answer** or **takes no camera** | the video engine hangs, and three restarts within an hour did not help. All cameras are offline then; they are not the cause | restart the hive's computer; if it comes back, see [The disk is failing](#the-disk-is-failing). See [The video engine was restarted by itself](#the-video-engine-was-restarted-by-itself) |
| its video engine does not run, does not answer or takes no camera, and `hive status` says something else | another program holds one of the engine's ports, a second hive runs on the same data, or the engine ends or hangs as it starts; `hive status` says which | end that program or that second hive: the hive keeps trying, two seconds after each failed start. Or give the engine other ports in `hive.yaml` (`engine_api_port`, `engine_webrtc_port`, `engine_webrtc_udp_port`) and restart the hive. If the holder is a `mediamtx` that an earlier run of the hive left behind, a hive on Linux ends it by itself and writes so into the activity log; on Windows end it in the Task Manager |
| no new recording | cameras are online but the video engine writes nothing | `hive diag`, then restart the hive |

The recordings made before the stop stay on the disk; the hive never
forgets them because the disk was away for a while. The other side of
that: if you empty the archive folder by hand, or format the disk and
mount it again without `hive move-data`, the app keeps listing the old
recordings (they no longer play) until a camera writes the first new
one; the hive's log says `archive reconcile … holds no segment` every
minute until then.

## The hive was restarted by itself

A hive can hang: its process is there, but it no longer answers or a part of it
stands still. `hive-updater`, which starts the hive, asks it every half minute
and restarts it when it has stood still for a while: after about two minutes
without an answer, after about seven when only a part of it stands still. You do
not have to do anything, and it may record nothing in between. While the hive moves its
data to another disk, exports or encrypts recordings, it gets more time.

You see it as **The hive stood still and was restarted** in the hive's activity,
and in `hive status`:

```
restarted by hive-updater 2026-12-27 03:12 +01:00: the hive had not answered for 2m10s
```

After three such restarts in an hour the updater leaves the hive alone for the
rest of that hour (**The hive keeps standing still; not restarted again for now**).
Then restart it yourself (`sudo hive restart`), look at the disk
([The disk is failing](#the-disk-is-failing)), and report the problem. On Linux
the file `goroutines.last.txt` in the hive's log directory says what the hive was
doing: names of functions and numbers. The hive writes the same file when it
crashes, and then it begins with the error, which can quote what the hive was
working on; look at the first lines before you send it. It is not in the
diagnostic bundle, so attach it yourself.

This needs the package of a version after v0.1.13 installed once; automatic
updates alone do not bring it ([Upgrading](install-hive.md#upgrading)).

## The video engine was restarted by itself

The hive records through a second program, its video engine. It asks the engine every
10 seconds whether it still works, and restarts it when it has not answered for about a
minute. The cameras show as offline together for up to a minute, and about a minute and
a half of their recordings is missing. You do not have to do anything, and there is no
need to look at the router or the cameras.

It also restarts an engine that answers but for five minutes takes the video of no camera,
although the cameras send it. Cameras that are switched off, cannot be reached or refuse
their password are never a reason for it.

You see it as **The video engine did not answer and was started again** or **The video
engine took no camera and was started again** in the hive's activity, and in `hive status`:

```
video engine restarted by the hive 2026-12-27 10:12 +01:00: it had not answered for 1m0s
```

If the engine does not take one camera while it records others, it is not restarted,
because that would interrupt them all. That camera is offline with the reason *The hive
cannot take the camera's video at the moment*, and the hive tries again by itself. If it
stays, look at the disk.

Once is no reason to worry. After three such restarts in an hour the hive leaves the
engine alone for the rest of that hour and tells you that
[recording has stopped](#recording-stopped). Then restart the hive's computer, look
at the disk ([The disk is failing](#the-disk-is-failing)), and report the problem
with `hive diag`.

## The disk is failing

The hive checks the disk it records to when it starts and every 30 minutes.
It reads SMART through `smartctl` (install `smartmontools`; a USB enclosure is
asked again as SAT), the kernel's I/O errors on that disk
(`journalctl -k`, else `dmesg`), its own and the video engine's failed writes
and a small test write. Pending or uncorrectable sectors, 50 or more
reallocated sectors, a failed SMART check, an NVMe drive past its rated
endurance, kernel I/O errors or failed writes mean **failing**: the hive still
records, the owner gets one notification ("storage" group) and a banner on the
hive page with what it saw. When the test write fails because the disk
cannot be written (an I/O error, or the file system remounted read-only),
the state is **failed**: recording has stopped. A full disk is not a failing
one; that is *storage low*.

What to do: save `hive.key`, `cloud.json`, `hive.yaml`, `archive-key/` and
`hive.db` from the data directory (the banner lists them with their full
paths), then replace the disk with `sudo hive move-data <new-dir>` as in
[Replace the disk](install-hive.md#replace-the-disk). The notification ends
after the disk has looked healthy for a day, or at the first check with a
healthy SMART report and a working test write when only kernel errors
raised it and no new ones came (a disk mounted again after it dropped out).
A failed disk also stops recording: see [Recording stopped](#recording-stopped).

Without `smartctl` and without access to the kernel log the state is
*unknown*, and so it is on file systems whose disk the hive cannot trace
(btrfs subvolumes, ZFS, mergerfs, network shares); on Windows and macOS it
is unknown unless the hive's own writes fail. A disk asleep at a check is
not woken; it is asked again at the next one.

## Logs

| What | Where |
|---|---|
| Hive | `<data>/logs/hive.log` (JSON lines, 20 MB × 5) and the service journal |
| Video engine | `<data>/engine/mediamtx.log` (new at every engine start; the one before is `mediamtx.log.1`) |
| Service journal (Linux) | `journalctl -u camhive-hive -f` |

Passwords in camera URLs are redacted in logs.

## The diagnostic bundle

```bash
sudo hive diag
```

writes `camhive-diag-<timestamp>.zip` into the data directory and lists its
contents: versions, the configuration with secrets masked, cameras without
passwords, disk usage, recent actions and deletions, and the logs. It contains
no video, no keys and no passwords. Read it, then attach it to your report.
Support can also ask the hive for a bundle through the cloud; it lands in the
same place and is noted in *Activity*.
