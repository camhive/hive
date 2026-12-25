# Account and plans

*[Deutsch](de/account-and-plans.md)*

## Account

*Account* holds everything about you rather than your hives.

- **Password.** At least 10 characters. Changing it signs out every other
  device.
- **Two-factor authentication.** *Enable two-factor* shows a QR code and the
  secret as text; confirm with a code from your authenticator app. You then get
  eight recovery codes, shown once, with a download button. Each recovery code
  signs you in once if you lose the app. Disabling needs your password and a
  current code.
- **Sessions.** Every signed-in device with its browser and last activity;
  revoke any you do not recognise.
- **Forgot password** on the sign-in page mails a link valid for one hour.

Sign-in is throttled per address and locks for 15 minutes after ten failed
attempts.

## Plans

Camhive is free, and Free is the whole product: as many cameras as you like,
recording, live view and archive in full quality at home and away, local
export, motion, [person detection](person-detection.md) on a hive on Linux,
notifications. Cameras are never counted, and traffic is never
billed or capped.

Limits exist only where our cloud does the work:

| | Free | Supporter |
|---|---|---|
| Hives | 3 | 10 |
| People you share cameras with | 5 | 15 |
| Remote sessions at once, per hive | 4 | 10 |
| Longest remote export | 60 minutes | unlimited |
| Devices with push notifications | 5 | 20 |

A remote session is one device, or one browser, using a hive through Camhive.
However many tabs it has open, it uses one, and 15 minutes after its last use
of the hive none. One device more ends the session that has gone longest
without being renewed. That device says so, and gets a session again when one
is free or when you reload the page. A device of the hive's owner that is at
home goes on without one, if need be with the
[local sign-in](connection.md) you set up.

Each session ended early, by one device more or by hand, counts: after about
ten on one hive within an hour, your own ones included, a device without a
session waits up to an hour for a new one. An owner's viewing at home goes on
meanwhile.

**Supporter** is a voluntary contribution to the cost of our cloud. It raises
these limits and changes nothing else; nothing is held back from Free.
Supporters get a code from us: enter it under *Plan* → *Redeem*. Each code
works once per account. The website's pricing page says whether and how you can
become a supporter.

*Plan* shows the limits that apply to your account now, as served by the
cloud, so the numbers there are authoritative if this page lags behind.

**When a supporter's term ends** you are back on the limits of Free and
nothing is deleted. The hives you have stay connected and the people you share
with keep their access; you only cannot add another until you are below the
limit. Of your devices with push, the five newest go on receiving, and an
export from away from home is at most 60 minutes long again.

Webhooks are planned for everyone; they are not built yet.

## Notifications

Camhive tells the owner of a hive when something needs attention. Open
*Account* → *Notifications* to choose, for each kind, whether it comes by
e-mail, by push or both, and for outages whether it reminds you. The list
also has *Recording stopped*, *Disk failing* and *Camera needs attention*
(see [Troubleshooting](troubleshooting.md)).

| Event | When it is sent | By default |
|---|---|---|
| A camera is offline | when it has sent no video for 3 minutes; a camera back within that time sends nothing | e-mail and push |
| A hive cannot be reached | when it has been disconnected from Camhive for 5 minutes (power cut, internet down) | e-mail and push |
| Back online | after an offline notification, when the camera or hive is back, on the same channels | as the offline one |
| Storage low | when the archive disk can no longer keep the free space you set; and *storage is fine again* when there is room, on the same channels | e-mail and push |
| Motion | when motion starts on a camera that had none for its cooldown (10 minutes unless you change it); after a push the camera stays silent until it has been quiet that long | push (e-mail is off) |
| Person detected | when a hive that detects persons finds one in motion: instead of that motion's notification, never beside it (see [Every motion or persons only](#every-motion-or-persons-only)) | as motion |

Push needs a device first (below); until then you get e-mail only.

The page shows what the last week brought, for example *This week: 5,600
motion episodes, 312 push notifications.*, so you see the effect of each
setting.

### When notifications come

Motion has a **When**:

- *Each time* (the default): as in the table above.
- *Hourly summary*: one notification at the end of each hour that had
  motion, for example *14 motion episodes on 3 cameras, first 08:12, last
  17:40*. Tapping it opens the hive's recordings of that day.
- *Daily summary*: one notification at midnight for the day.
- *Never*: no motion notifications; the episodes stay on the hive's
  timeline and in the counts.

Summaries are counted per hive and in your time zone. Offline and storage
notifications always come as they happen, because they need you to act.

### Every motion or persons only

On a hive that detects persons, each camera has the choice **Notify about**:
open the camera on its hive page and choose *Notifications*.

- *Every motion* (the default): motion notifies as in the table above. If the
  hive then finds a person, usually within seconds, the notification on your
  phone changes to *Person detected on Front door*, without a second sound.
  An e-mail already sent is not followed by a second one. While motion is
  held back by the cooldown, a person in it is too.
- *Persons only*: motion alone does not notify; a person does. The cooldown
  then waits only for a spell without persons, so a tree in the wind does not
  hide the visitor behind it.

Whatever you choose, one motion gives at most one notification, and quiet
hours, *At home*, summaries, the daily limit and mutes hold persons like any
motion. A summary counts them apart: *14 motion episodes on 3 cameras, first
08:12, last 17:40, a person detected in 2*.

*Persons only* is never silent because nobody looked. When the hive could not
check a motion for persons, for example while detection is paused because the
computer is busy, you are notified of the motion with the sentence *Person
detection did not check this motion.* The same holds for a hive that cannot
detect persons (any more), and for a camera whose picture the hive cannot use
for it: the camera's page then says why and
[what to set](cameras.md#person-detection-and-the-cameras-video).
A motion without a person in its notification does not mean that nobody was
there: detection can miss somebody. How well it does and when it pauses is on
[its own page](person-detection.md).

### Outages remind you until you know

A hive that cannot be reached, a camera that is offline, a hive that
stopped recording and a hive low on storage are *outages*: Camhive learns
when they end. Each of them has a **Repeat**:

- *After 30 min, 1 h, then every 6 h* (the default, except for storage
  low): a reminder 30 minutes after the first notice, one an hour after it,
  then one every 6 hours while the outage lasts.
- *Once a day* (the default for storage low: recording goes on, and a disk
  that fills up stops recording, which reminds on its own), *Every 30
  minutes*, *Every hour* or *Every 6 hours*.
- *Never, tell me once*: only the first notice and the one when it is back.
  Accounts created before reminders existed keep this until they change it.

A reminder says what is still wrong and since when, for example *Still,
since 14:02 (2 h 5 min)*. Reminders stop when the outage ends, and you get
the usual *back online*. To stop them before that, press **I know** on the
push notification, the *I know* link in the e-mail, or *I know* on the hive
page, which lists the hive's open outages. That stops the reminders of this
one outage: the next outage reminds again, and you still hear when this
one is over.

- While a hive cannot be reached, its cameras and its recording do not
  remind on their own; the hive's reminder covers them.
- Reminders wait for the end of quiet hours. A reminder not delivered
  within an hour is dropped, not sent late; the next one follows.
- If the first notice could not be delivered (your mail server refused
  it, say), the reminders still come on the cadence.
- A camera you remove or switch off while it is offline does not remind
  any more; its outage ends without a *back online*. With a hive up to
  version 0.1.11 it keeps reminding until you press *I know*: such a hive
  does not tell Camhive, and Camhive never asks the hive for its cameras
  (their addresses stay at home). If the hive comes back but its *back
  online* got lost, Camhive notices the connection within minutes, ends
  the outage and tells you. A camera you switch on again, or add, while it
  is down is reported offline like any other.
- *Storage is fine again* comes once there has been room for half an hour,
  so a disk that hovers at its limit does not send a message every few
  minutes. If you set the free space to keep to 0 (off), the outage ends
  without a message. While the archive disk is missing, Camhive says
  nothing about storage; you hear that the hive stopped recording instead.
- *Disk failing* and *Camera needs attention* are warnings: they come once
  and do not remind. *Storage low* reminds only for hives from version
  0.1.12 on: older hives do not tell when there is room again, so their
  warning comes once.

### Mute for a while

Under *Mute*, choose how long (1 hour, 8 hours, until tomorrow 08:00 or
until a time, at most 14 days), what (everything or one kind) and where
(all hives or one), then press *Mute*. On a camera's *Notifications* panel,
*Mute this camera for 8 hours* mutes everything about that camera. A banner
at the top of the app shows each mute and its end; *Unmute now* ends it
early.

Nothing muted is delivered, not even later. When the mute ends you get one
summary per hive of the outages you have not heard of yet and of those
that ended while it lasted, for example *While muted: Garage* with
*Garage: offline 14:02 to 15:10*; an outage still going on then reminds
again on its cadence. Mutes are kept on your account, so they hold on
every device.

Camhive remembers for each outage when it last told you. If a notice
could not be delivered on any channel, Camhive tries again on the
escalating steps until one gets through, even for *Never, tell me once*.
However you mute,
unmute and mute again, an outage you have not heard of yet, or one that
reminds, is told at the latest 14 days after it began or after you last
heard of it: then one summary of the hive comes even under a mute. A mute
never makes Camhive tell you something you would not have heard without
it: an outage set to *Never, tell me once* that you were told of, or one
you pressed *I know* on, stays quiet. Muted motion does not count towards
the daily limit.

### Why motion stays calm

A camera that sees motion all day (a street, a tree in the wind) would
otherwise notify you all day. Camhive keeps it down in four ways:

- **Cooldown that waits for calm.** After a push the camera stays silent
  until it has been quiet for its cooldown. A busy street camera pushes
  once when the traffic starts and then goes quiet; a camera that was calm
  for ten minutes notifies again at once. The episodes are all on the
  timeline.
- **At home.** While the owner has the hive open in the Camhive app at home
  (on the hive's network, hives from v0.1.10), the hive marks its motion as
  *quiet*: it is counted and on the timeline, but not pushed. Only the
  owner's app reports, and only while it shows the hive; an app in the
  background or closed stops reporting within a minute, and five minutes
  later motion is pushed again. Members do not count yet.
  The hive never tells the cloud who is at home. It does tell it, with each
  episode, whether that episode is quiet: the cloud's event stream holds
  that for up to 24 hours, and the notifier decides on it within minutes
  and does not keep it (a quiet episode waiting for a summary is only a
  number per hive).
- **Quiet hours** (below) hold motion back until they end.
- **Daily limit.** After 50 motion notifications in a day on your account
  (all hives together), motion comes as one summary an hour per hive until
  midnight. You get one notification saying so.

On the hive itself, each camera has a **motion sensitivity** and calms
itself on a windy day; see [Cameras](cameras.md#motion-sensitivity).

- **Channels.** Every plan includes e-mail and push. Webhooks are planned
  (#111).
- **Push devices.** Under *Push on your devices*, choose *Get push
  notifications on this device* in each browser or phone that should get
  them, and allow notifications when the browser asks. Free includes five
  devices, Supporter twenty. The list shows your devices; remove
  one you no longer use. When a supporter's term ends, the devices above
  the limit are kept but get nothing (marked *over your plan's limit*) until
  you remove another. *Send a test notification* (once a minute) checks that
  push reaches your devices. Tapping a notification opens the camera (for
  motion, on that day's recordings) or the hive.
- **Signing out** removes this browser from your devices: on a shared
  computer the next person does not get your notifications. Sign in and
  enable push again to get them back.
- **iPhone and iPad** deliver push only to the installed app: in Safari tap
  *Share* → *Add to Home Screen*, open Camhive from the home screen, then
  enable push there (iOS 16.4 or newer).
- **Blocked notifications.** If you once refused, the browser does not ask
  again: allow notifications for the Camhive site in the browser's site
  settings, then enable push again.
- **Quiet hours** hold motion notifications in a daily window, for example
  at night: motion in the window is not pushed, and one summary comes when
  the window ends (*while you slept: 14 motion episodes …*). A summary that
  would fall into the window waits for its end too, and so do reminders of
  outages. The first notice of an outage and storage notifications still
  come at once, because they need you to act.
- **Per camera.** Open the camera on its hive page and choose
  *Notifications* to switch motion notifications off for that camera or to
  change its cooldown, how long it must be quiet before it may notify you
  again (1 to 60 minutes), and, where the hive detects persons, to choose
  [every motion or persons only](#every-motion-or-persons-only).
- **Motion that happens while the hive is offline** is not notified later;
  it is on the hive's timeline. A notification about motion arrives within
  seconds or not at all.
- **What the cloud keeps.** For each notification: which hive and camera,
  the camera's name, what kind of event, when, how much space was free
  (storage low only), how motion was seen (camera or picture), and whether
  it was delivered; for each motion episode it heard of: which hive and
  camera, when, whether the hive looked for persons and detected one, and the
  summary it waits for, so it can count them and keep the cooldown; for quiet episodes waiting for a summary only their number
  per hive; for each outage: which hive and camera, what kind, when it
  began and ended, how many reminders went out, when you were last told of
  it and when you pressed *I know*; for each mute: what it covers and until when.
  Never a picture or video, never where in the picture a person is or how
  sure the hive was, never who is at home. These records are deleted after 30 days (an
  outage 30 days after it ended, a mute 30 days after its end).
- **Times** in notifications are in your time zone. The app saves your
  browser's zone each time you change these settings; until you do, German
  accounts get German time and all others UTC.
- Only the owner of a hive gets its notifications; members with shared
  cameras do not yet.

## Activity

*Activity* lists what happened on your account and on each of your hives:
sign-ins, claims, grants, exports, plan changes, with who did it and when.
*Download my data (JSON)* downloads all data we hold about you as JSON.

### A hive's own activity

The hive keeps its own log, on its disk, of what happened to it: cameras
added, changed, moved or removed, exports, deleted recordings, updates
(available, installed, rolled back), archive encryption (switched on,
unlocked, locked, passphrase changed, wrong passphrases), the key file
download, the local emergency sign-in, live views and what the cloud sent
it (licence, certificate, sharing). Open the hive → *Activity* to read it, newest
first, with who did it (you, the Camhive cloud, the updater or the hive
itself; other people's accounts show as their account id), when, and on which camera. *Load more* reaches further back, up to
the last 1000 entries. Only the hive's owner sees this tab; it needs the
hive to be reachable, at home or through the relay.

Above the list, a filter narrows what is shown: the buttons *Cameras*,
*Recordings and exports*, *Updates*, *Sign-ins and access* and *Encryption*
show only those kinds (pick several to combine them, none to see all), and
*Search activity* matches the text of the kind, the camera and who did it.
*Sign-ins and access* also holds the cloud ending a session and diagnostics
sent from the hive. Live views and what the cloud sends the hive (licence,
certificate, relay settings, sharing, remote connections) are written all day
long, so they are hidden until you tick *Show cloud sessions*; the number in
brackets says how many of the loaded entries that also match the search text
are hidden. The filter works on the entries already
loaded: *Load more* keeps it and searches further back. It is part of the
page's address, so a reload or a shared link opens with the same filter.

## Removing a hive

Hive → *Settings* → *Danger zone* → *Remove this hive* → **Remove hive**. The hive is revoked in the cloud, stops
being reachable remotely and frees its slot in your plan. Recordings stay on
the device. To use the computer again, delete `cloud.json` from its data
directory and run `hive claim`.
