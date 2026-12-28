# Cameras

*[Deutsch](de/cameras.md)*

Open a hive: its page shows all cameras. Only the owner can add, edit, switch
off or remove cameras; members see the cameras they were granted. *Add camera*
is the last tile (or the last line of the list). Edit, switch off and remove
are on the opened camera and in the list.

## Adding a camera over ONVIF (recommended)

1. *Add camera* → *Find on the network (ONVIF)*. The hive scans your
   network for a few seconds and lists the devices that answered.
2. Pick a device, or type its service address by hand
   (`http://192.168.1.50/onvif/device_service` is the usual form). Enter the
   camera's user and password and press *Read profiles*.
3. The hive reads manufacturer, model and firmware, and lists the camera's
   profiles. The largest profile is preselected as **main**, the smallest as
   **sub**. Give the camera a name and, optionally, a group, and save.

Cameras whose login is wrong answer "The camera refused the login". Cameras
on another VLAN or behind a Wi-Fi isolation are not found by discovery; use the
manual address or the RTSP form.

The hive sends the camera's login only to the address you chose, also when the
device names another one for itself or for its video:

- "The camera refers the hive to another address" means that it answered with a
  redirect. Often it wants to switch to HTTPS: turn that redirect off in the
  camera's own settings. Otherwise check the address. A camera that does so
  only for its video is added and stays offline
  [with the same sentence](#why-a-camera-is-offline).
- A box that only passes on the video of a camera elsewhere shows its profiles,
  but the camera stays offline. Add that camera
  [by its RTSP address](#adding-a-camera-by-rtsp-address) instead.

## Adding a camera by RTSP address

Use this for cameras without ONVIF, or when discovery cannot see them.

| Field | Meaning |
|---|---|
| Name | Required, up to 100 characters |
| Group | Optional label used to sort the list |
| RTSP URL | The **main** stream, `rtsp://host:554/path`. Do not put the login into the URL |
| Sub stream URL | Optional: the camera's second, smaller stream (`rtsp://` or `rtsps://`, no login in the URL); the same login is used |
| Camera user, Camera password | The camera's login; the hive stores the password encrypted |

The camera's manual or vendor support page lists the path. Common ones:

| Camera | Main | Sub |
|---|---|---|
| Sonoff CAM-S2 | `rtsp://IP:554/av_stream/ch0` | `rtsp://IP:554/av_stream/ch1` |
| Reolink | `rtsp://IP:554/h264Preview_01_main` | `…_sub` |
| Hikvision / HiLook | `rtsp://IP:554/Streaming/Channels/101` | `…/102` |
| Dahua / Amcrest | `rtsp://IP:554/cam/realmonitor?channel=1&subtype=0` | `subtype=1` |
| TP-Link Tapo | `rtsp://IP:554/stream1` | `stream2` |

A quick check from any computer with ffmpeg installed:

```bash
ffprobe -rtsp_transport tcp "rtsp://user:pass@192.168.1.50:554/av_stream/ch0"
```

Fill in the sub stream when the camera has one (the Sub column of the table
above): grids and remote viewing then use it instead of the full stream. You
can add, change or remove it later in **Edit**; an empty field removes it.
Hives older than v0.1.8 take the sub stream only when the camera is added;
editing it needs v0.1.8.

## Main and sub streams

Every camera has a **main** stream (full quality) and may have a **sub** stream
(reduced). Both are recorded. The app uses sub for medium and small tiles; it
falls back to the other stream when a camera has only one.

While you are in the camera's own settings, set the **sub stream's I-frame
interval** (also *keyframe interval* or *GOP*) to 2 seconds or less, that is
twice the frame rate where it is counted in frames, and switch off *smart
codecs* such as H.264+ or H.265+. Person detection
[needs it](#person-detection-and-the-cameras-video).

Give the **main stream** an I-frame interval too: 2 to 4 seconds is good, 10
is fine. To show a moment of a recording the app needs every picture since the
last I-frame before it. With long intervals each jump on the timeline takes
longer, and when those pictures are more than about 150 MB (at 8 Mbit/s two and
a half minutes of them, at 50 Mbit/s 24 seconds) Chrome refuses them and the app
says that the keyframes are too far apart. Nothing is lost: an
[export](live-and-archive.md#export) of that moment works.

## Enable, edit, remove

- **Enabled** (*Turn off* / *Turn on* on the opened camera) means the hive
  pulls the camera and records it. Switch it off to stop recording while
  keeping the camera and its history. Switched-off cameras stay visible to the
  owner so they can be switched back on.
- **Edit** changes name, group, login, address and, for RTSP cameras, the sub
  stream URL. Leave the password empty
  to keep the current one. A new address (IP or host name) keeps the camera,
  its recordings and its shares; ports and paths stay. If another device
  answers there, the hive says so and moves the camera only when you confirm
  it is a new camera (then it learns the new device).
- **Remove** deletes the camera from the hive. Its recordings stay on disk
  until retention removes them, by the hive-wide retention: a camera's own
  retention goes with the camera.

## When a camera gets a new address

Home routers hand out addresses that can change, for example after a power
cut. The hive remembers what each camera is: its network card (MAC), and for
ONVIF cameras its device id and serial number. When a camera on the hive's
own network has been offline for two minutes, the hive looks for it: it asks
ONVIF cameras to announce themselves and quietly touches every address of its
network (at most 254) to see which device has which MAC. Then it searches
again after 2, 5 and 15 minutes and hourly while the camera stays missing.

It moves the camera only when the device it found matches everything it
knows and accepts the camera's login. The login is sent only to a device
whose MAC or device id already matches, and only in digest form, never as
plain text. The camera keeps its id, recordings and shares; the timeline
shows a *camera.address_changed* event.

The camera's edit form shows what the hive knows of it and whether it can be
found this way:

- *If the router gives this camera a new address, the hive finds it again* —
  it is on the hive's network.
- *This camera is in another network than the hive* — behind a router or on
  another VLAN. The hive cannot search there; reserve the camera's address
  in your router and change it by hand if it moves.

Reserving camera addresses in the router (DHCP reservation, "always assign
this IP") is the most reliable setup either way. Cameras added before this
version learn their identity on their next connection; until then a move
cannot be healed automatically. Two identical RTSP cameras behind a Wi-Fi
repeater that rewrites MAC addresses cannot be told apart; change their
address by hand.

## Status

Tiles and list show each camera's online state, refreshed every 10 seconds. A
camera is online when its main stream delivers data; two consecutive failed
checks (about 10 seconds) mark it offline. Changes are recorded as events,
visible as marks on the archive timeline and in *Activity*.

### Why a camera is offline

The hive tries an offline camera again and again: after a failed attempt it
waits half a minute at most. The opened camera and the list say why the last
attempt failed, when it was, and what to do; a tile says the reason only.
People the camera is shared with are asked to turn to the owner instead.

| The app says | What the hive saw | What to do |
|---|---|---|
| The camera does not answer at its address | No connection: no answer in time, refused, or no way there | Check the camera's power and network, and its address. For a camera in another network, a router or firewall between the networks must let the hive reach it: your laptop reaching it does not mean that the hive can |
| The camera refuses the login | The camera answered that the login is wrong, missing or may not see the stream | Enter the login again in *Edit camera*. Some cameras lock a login for a while after many wrong attempts |
| The camera now asks for its password unencrypted, which it did not do before | The camera took the login encrypted (Digest) before and now wants it only as readable text (Basic). The hive does not send it | Check that the device at this address is still your camera. If it is, [set it back to Digest](#a-camera-that-takes-its-login-only-unencrypted) in its settings |
| The camera does not have this stream | The camera answered that nothing is at the stream's path | Check the stream URL in the camera's settings; if it has changed, add the camera again with the new one |
| The camera refers the hive to another address | The camera answered that its video is at another address. The hive does not go there, so that the camera's login goes nowhere else; another port or path of the camera itself is fine | If the video comes from another device, such as a recorder, add the camera with that device's address. Otherwise check the stream in the camera's settings |
| The hive reaches the camera but gets no video | The camera took the connection and then gave no answer, or no picture within 20 seconds | Restart the camera, and check in its settings that the stream is switched on |
| The hive cannot take the camera's video at the moment | The hive's own video engine is not running or does not take the stream | This is not the camera. If it stays, see [Recording stopped](troubleshooting.md#recording-stopped) and restart the hive |
| The hive could not tell why | Anything else; the hive does not guess | The hive's log has what the camera answered |

A camera in another network than the hive is not searched for when its
address changes (see above); the app reminds the owner of it while the camera
does not answer or the reason is not known.

A camera that refers the hive to another device for its video recorded with
hives before v0.1.13. With v0.1.13 it stops recording, and the app shows the
sentence above. To record it again, add it
[by its RTSP address](#adding-a-camera-by-rtsp-address) with the address of the
device that has the video, and that device's login. The recordings you have stay
with the old entry.

A camera that was just lost can show "could not tell why" for a few seconds, until the
next attempt. The sentences are about the main stream. They need hive v0.1.13;
with an older hive the app says *Camera offline* only.

### A camera that takes its login only unencrypted

Cameras take their login in one of two ways: **Digest**, where the password
itself never goes over the network, or **Basic**, where every device that can
read the traffic can read it. The hive uses Digest whenever the camera offers a
form of it that the hive knows; with any other, only Basic is left.

- **The app says that the camera takes its login only unencrypted.** The camera
  offers Basic, and no Digest that the hive knows. It is recorded as usual; only the owner sees the note.
  Look in the camera's own settings for *RTSP authentication* and choose
  *Digest*. If there is no such setting, give the camera a password that you
  use nowhere else.
- **The app says that the camera now asks for its password unencrypted.** The
  camera took Digest before, and the hive remembers that, also after a restart.
  Somebody may have changed the setting, or the camera was reset, or another
  device answers at its address and is after the password. So the hive sends
  nothing and does not record. Check the device first; then switch it to
  Digest, and the hive connects by itself.

If your camera cannot do Digest, or can no longer, the way out is to enter its
login again in *Edit camera*. The hive then forgets that the camera ever took
Digest, and sends the password unencrypted. It does the same after you enter a new address. So do that only
when you are sure that the device is your camera.

Both need hive v0.1.13. The hive learns how a camera takes its login the first
time it connects after that update.

## Camera health

The hive also watches how each camera is doing, so you hear about a failing
cable or illuminator before footage goes missing. When a reason holds, the
camera page shows a health line with what the hive measured and what to do,
and the camera gets a small badge in the list and on its tile. Everyone who
may view the camera sees them, sharing recipients included. The owner gets
one notification when a camera starts to need attention (setting *Offline*
under *Notifications*, at most one a day per camera) and none when it is
over: the badge goes away. For an offline camera the line says since when
it is offline, counted from the hive's last start at the earliest.

| Reason | When the hive says it | What to do |
|---|---|---|
| Bitrate drop | A stream sent less than 60 % of what it usually sends at this hour for the last hour. "Usually" is the same clock hour (and the hours beside it) on the last 7 days, so a scene that is quiet every evening is normal; the hive needs 3 days of history first. | A quieter scene also lowers the bitrate; if the picture looks wrong, check the cable or the PoE budget |
| Footage missing | More than 30 seconds of footage missing in the last hour, or no new segment for three checks in a row (about 15 minutes) while the camera is online | Check the cable, then update the camera's firmware |
| Reconnects | The stream dropped and came back 4 times or more in the last hour | Check the cable or the PoE budget |
| Clock drift | An ONVIF camera's clock was more than 30 seconds off the hive's at the last reading (every 6 hours) | Set the camera's NTP server |
| Offline pattern | Offline for 5 minutes or more in the same hour on 3 of the last 7 days | Check what switches the camera's power or network off at that hour |
| Night picture | At night (22:00–06:00) the bitrate fell below 60 % of the camera's own earlier nights and below 25 % of its day: the picture went dark | The IR illuminator may have failed |
| Stream changed | Codec or resolution changed in the last 24 hours without anyone changing the camera in Camhive | Check the camera's video settings, and update its firmware if it reset them |

What does not count: time the camera was offline (it has its own
notification), time the hive or its video engine was not running (a restart,
a reboot, an update), and a source restarting right after you changed the
camera. Late segments are not reported while the hive's storage is low,
which has its own notice. A night picture clears by day; the other reasons
clear only well past their threshold (bitrate above 80 %, at most 5 seconds
missing, at most one reconnect in the hour), so they do not come and go.
Reconnects are counted since the hive last started.

## Person detection and the camera's video

What person detection does, needs and misses is on
[its own page](person-detection.md); this is about the camera.

A hive that detects persons looks at the complete pictures in a camera's
video, the *I-frames* or *keyframes*, of the sub stream when there is one. It
needs one every 4 seconds or more often. Many cameras send them every 1 to 4
seconds, and there is nothing to do. With a *smart codec* or a long interval
they come too seldom, and some cameras send none.

For such a camera the hive uses the camera's **snapshots** instead: single
pictures it asks the camera for, one every few seconds and only while
something moves. The picture stays on the hive, like the video. That works
when

- the camera was added [over ONVIF](#adding-a-camera-over-onvif-recommended);
  one added by its RTSP address has no snapshots for the hive;
- the camera offers snapshots, at its own address and on its usual web port;
- its login on the hive may see them;
- the snapshot is a JPEG of at most 3840×2160 and 4 MB, and arrives within 5
  seconds.

The camera's page says when snapshots are used. When neither the video nor
the snapshots serve, it says that person detection is off for this camera,
why, and what to set. Recording and motion events are not affected.

**What helps in every case** is the video itself: in the camera's own settings
set the sub stream's I-frame interval to 2 seconds or less and switch smart
codecs off. Complete pictures in the video are also better than snapshots:
the hive still has one from the moment the motion began, so it sees somebody
who only walks by. After the change it takes the hive about a minute to see
it.

When the camera refuses the hive's login for snapshots, or has none, the hive
asks again after an hour, so that the camera does not lock the account. After
you changed the camera's login in *Edit camera* it asks at once.

A camera that takes its login encrypted for the video but only
[unencrypted](#a-camera-that-takes-its-login-only-unencrypted) for snapshots
gets no login for them. Set HTTP or web authentication to *Digest* in its
settings.

## PTZ

Pan-tilt-zoom works for ONVIF cameras that expose a PTZ service. Owners and
operators see a control pad on the opened camera: hold a direction to move, tap a
preset to go there. RTSP-only cameras cannot be moved.

## Motion sensitivity

Each camera has a **Motion sensitivity**: open the camera → *Edit camera*
(owner only). It sets how readily the hive reacts to motion on that camera:

| Sensitivity | Reacts to | Use it for |
|---|---|---|
| Low | larger movement that lasts at least about 4 seconds | a tree, a street, changing light |
| Normal (default) | movement of about 2 seconds | most cameras |
| High | small movement of a second | a quiet room, a far-away gate |

With the camera's own motion detection (ONVIF), *Low* also wants the camera
to report motion for 3 seconds before it counts; *Normal* and *High* take
the camera's report as it comes, so set the camera's own sensitivity in its
web page.

**Calming down.** When a camera has more than 20 motion episodes in an
hour, the hive makes it one step less sensitive by itself and the form says
*Calmed since 14:10*. After an hour without motion it goes back to its
sensitivity. Both are in the hive's activity. Calming raises the threshold,
so fewer episodes begin; the ones that do are on the timeline as always. A
restart of the hive starts every camera uncalmed. With the camera's own
detector, a calmed camera wants its report to last longer: 1 second at
*High*, 3 at *Normal*, 6 at *Low*.

The field shows on hives that announce it (from v0.1.10). Through the hive's
API: `PATCH /v0/cameras/{id}` with `sensitivity` `low`, `normal` or `high`.
How motion becomes a notification is in
[Notifications](account-and-plans.md#why-motion-stays-calm).

## Recording settings

Recording is configured in `hive.yaml` on the hive: segment length (10
minutes), retention in days (30) and the free-space floor (10 GB) below which
the oldest footage is removed first. See the
[configuration reference](../operations/config-reference.md#hive-hiveyaml).
A camera's own retention is set in the app (below).

### Keeping one camera's footage longer or shorter

A camera can keep its footage for its own number of days instead of the
hive-wide value: a driveway camera for 90 days, an indoor camera for 3.

**In the app** (owner only): open the camera → *Edit camera* → **Keep
recordings**:

- *Hive default*: the camera follows the hive-wide value (new cameras start
  here);
- *Number of days*, then **Days**: whole days from 0 to 3650 keep that
  camera's footage that many days; 0 keeps it until the disk needs the space.

Choosing *Hive default* again puts the camera back on the hive-wide value.
The field shows on hives that announce it (from v0.1.9); on older hives the
form has no such field.

**Through the hive's API**: `PATCH /v0/cameras/{id}` with `retention_days`
(owner only), a number from 0 to 3650, or `null` for the hive-wide value.

The change applies at the next retention sweep, within five minutes, without
a restart, and the action log records it. Your plan's longest retention caps
a camera's days as it caps the hive-wide value. The free-space floor still
applies to every camera: when the disk runs low, the oldest footage goes
first, whatever its camera keeps.

A camera's own retention needs a hive newer than 0.1.7. After going back to an older version the hive keeps the setting in
its database but ignores it: every camera follows the hive-wide value, so a
90-day camera under a 30-day hive loses days 30–90 at the next sweep.
The engine ports in `hive.yaml` are ignored the same way.
