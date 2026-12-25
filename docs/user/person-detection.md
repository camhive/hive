# Person detection

*[Deutsch](de/person-detection.md)*

Cameras report a lot of motion that nobody needs to see: wind, rain,
headlights, a cat. While something moves, the hive therefore also looks for
persons in the picture and marks the motion in which it finds one.

It is a help, not a guarantee. The app says **Person detected** or **No person
detected**, and means just that:

- *No person detected* does not mean that nobody was there. The hive misses
  persons, small and distant ones most of all.
- *Person detected* can be wrong. Something else can look like a person to it.

So do not rely on it as your only alarm, and look at the recording when it
matters: the hive records all the time, with a person or without.

It finds persons only. It does not tell who somebody is, and it does not
recognise vehicles or animals.

## Your pictures stay at home

The hive's own computer does the looking, in a small program beside the hive,
the *detector*. No picture is sent anywhere for it, and the detector has no
access to the network. The pictures it looks at are dropped at once; only a
small cut-out of a person it found is kept, on the hive's disk.

- The cut-out lies beside the recording of that moment and is deleted together
  with it. With [encrypted recordings](live-and-archive.md#encrypted-recordings)
  it is encrypted too.
- You see it as you see a recording: at home straight from the hive, away from
  home encrypted through our relay, which cannot read it.
- Each time the hive detects a person in a motion, it tells our cloud the camera
  and the time, so that the cloud can
  [notify you](account-and-plans.md#every-motion-or-persons-only). It does so
  whatever you have set for notifications. The cloud never gets the picture,
  nor where in the picture the person is or how sure the hive was.

## What you need

- **A hive on Linux** ([which](#which-linux)), on a PC or a Raspberry Pi 4 or
  newer. **On Windows there is no person detection yet**; everything else works
  there.
- **Hive v0.1.13 or newer.** Older versions detect no persons.
- **Once, the package itself.** A hive that you installed as v0.1.12 or older and
  that has updated itself since runs the new version but does not have the
  detector: the updater of those versions leaves it out. Install the current
  package or archive over it once, as described under
  [Upgrading](install-hive.md#upgrading). Recordings, settings and the claim
  stay, and later updates bring the detector along.
- **A camera whose video serves.** With many cameras there is nothing to do;
  [Person detection and the camera's
  video](cameras.md#person-detection-and-the-cameras-video) says what to set in
  the others.

It is part of Free, like everything the hive computes on your own computer.
There is nothing to switch on, and there is no switch to turn it off either,
neither for a hive nor for a single camera.

As long as a hive cannot detect persons, the app shows nothing about them
there: no badge, no filter and no choice for notifications.

## What the app shows

Open a camera and, under the timeline, **Events**:

- **The badge.** Motion in which the hive detected a person says *Person
  detected*, with the time the person was first seen and, below, the motion it
  belongs to. Click it to play the recording from that moment. The timeline
  shows a small sign of a person at the same place.
- **The picture.** Beside it is the cut-out with the person, the one of that
  motion the hive was surest of. While the recordings are locked, the pictures
  stay hidden; that a person was detected remains visible.
- **The filter.** *Persons (n)* lists only the motion with a person, *All*
  everything again. When there is none that day, it says *No person detected*,
  which means no more than [above](#person-detection).

People you share a camera with see the same for that camera.

**Notifications** can be for persons only, camera by camera: see
[Every motion or persons only](account-and-plans.md#every-motion-or-persons-only).

## When it looks

The detector works only while the hive notices motion on a camera. It begins
with up to three pictures the hive has kept from the start of the motion,
usually one from just before it among them. After that it looks at one picture
every 2.5 seconds at most, and less often when the camera sends
[complete pictures](cameras.md#person-detection-and-the-cameras-video) further
apart or the detector has used up its [share of the
processor](#what-it-costs-your-computer). Between two pictures it sees nothing,
so a very short visit can be missed. Where the hive notices no motion, it does
not look: somebody who sits still, or whose movement is too small for the
camera's [motion sensitivity](cameras.md#motion-sensitivity), is not detected.

The pictures come from the camera's video, from its smaller sub stream when it
has one. Where that does not serve, the hive asks the camera for
[snapshots](cameras.md#person-detection-and-the-cameras-video) instead, which
begin only once the motion is noticed. Where neither serves, detection is off
for that camera, and its page says why and what to set.

## How well it finds people

What we have measured so far is a small test, not a promise. The test pictures
are photographs and stills from surveillance and trail cameras, all from
Wikimedia Commons and none from a camera on a hive: streets and squares by day,
night scenes, storms, empty driveways, animals.

| Test pictures | A person detected in |
|---|---|
| 22 with persons, by day and at night, many of them small or far away | 13 |
| 39 without a person: 20 empty scenes, 19 with animals | 0 |

What this does and does not tell you:

- **Missed persons are normal.** Most of the pictures it missed show small,
  distant figures, or people seen from high above. The other three were taken
  through night-vision devices, and in one of them the person is close: being
  near the camera is no guarantee. Somebody who stays in view is looked at
  several times, but a figure that is too small in one picture is too small in
  the next.
- **How often it takes something else for a person on real cameras is not
  measured yet.** The second line of the table says little about it: the
  pictures are few, and we chose the detector's threshold with these same
  pictures. Expect false alarms.
- **Night under a camera's own infrared light** is not in the test for persons.

We will measure on the footage of real cameras. The numbers here can change
then, and so can the threshold.

## What it costs your computer

While nothing moves, only the memory. During motion:

| | Raspberry Pi 400 | Laptop (AMD Ryzen 7 3700U) |
|---|---|---|
| Processor time per picture | 0.24 to 0.31 s | 0.04 s |
| Share of one core while one camera sees motion | 10 to 12 % | 1.5 % |
| Memory of the detector | 26 MiB | 34 MiB |

This is for pictures of 640×360, a usual size of the sub stream. Large
snapshots cost more: a 4K one takes the laptop two to three times as long, and the
memory of the detector can rise to about 105 MiB for a moment. The Raspberry Pi
may have been recording during the test, so its processor times may be a little
high. The Pi 400 has the processor of the Pi 4, clocked a little higher than
early Pi 4 boards; other models are not measured.

The detector gives way to recording: it runs at low priority and takes at most
30 % of one core over any minute, all cameras together. On the Raspberry Pi
that is enough for two to three cameras with motion at the same moment. When
there are more, each is looked at less often, and somebody who only passes by
is missed more easily.

## When detection is paused

When the detector fails three times within ten minutes, the hive pauses it for
an hour and then tries again. Recording and motion go on. The owner reads on
the hive's page and on each camera's since when it is paused, why, and what to
do; people the camera is shared with read only that it is paused. A camera set
to *Persons only* notifies of motion meanwhile and says that it was not checked
for persons.

| The app says | What to do |
|---|---|
| The hive and its detector are of different versions | Install the hive's current version again |
| The hive could not seal the detector off from the rest of the computer | Update the hive and the computer's operating system. The hive does not run the detector without this protection |
| The detector did not start | Restart the hive; if that does not help, install its current version again. On an old Linux see [below](#which-linux) |
| The detector crashed several times | Nothing at first. If it keeps happening, update the hive |
| The detector took too long | The computer is probably busy. If it keeps happening, close other programs on it |
| The detector needed more memory than it may use | Nothing at first. If it keeps happening, update the hive |
| The detector gave answers the hive could not read | Nothing at first. If it keeps happening, update the hive |
| The account `camhive-detect` may do more than it should | The detector runs as this account, which must be for it alone: no login, no password, no other group. The [hive's log](troubleshooting.md#logs) says what is wrong; put it right and restart the hive: before that it does not try again |
| The detector's files are not the ones this version of the hive came with | Install the hive's current version again |
| The folder `/var/lib/camhive-detect`, or one above it, is not a plain folder or can be changed by somebody other than the administrator | The [hive's log](troubleshooting.md#logs) says which. Often `/var` or `/var/lib` is a link to another disk: use a bind mount in its place. The hive tries again within an hour |
| The detector failed several times in a row | The app does not know the reason, perhaps because it is older than the hive: reload it. The hive tries again within an hour |

That detection is off for **one camera** has other reasons, which that camera's
page names: see [Person detection and the camera's
video](cameras.md#person-detection-and-the-cameras-video).

## The app shows nothing about persons

- Is it a hive on Windows? There is no detection there yet.
- Does Hive → *Settings* show v0.1.13 or newer? If so, install the current
  package or archive once, as under [What you need](#what-you-need).
- Has the hive just started? Give it a minute.
- Otherwise look into the [hive's log](troubleshooting.md#logs) for
  `object detect`: those lines say whether the detector runs, and if not, why.

## Which Linux

The detector needs a 64-bit Linux with glibc 2.31 or newer: Debian 11,
Raspberry Pi OS Bullseye, Ubuntu 20.04 or anything later.

It reads pictures from cameras, and a camera is not to be trusted. So the hive
locks it up: on every supported Linux it runs as an account of its own, without
network, and may neither open files nor start programs. Two more layers depend
on your system. Without them detection works just the same; the protection is
weaker:

| Extra protection | Full with | Weaker on |
|---|---|---|
| A second lock on all files (*Landlock*) | Linux 5.13 or newer, when the kernel is built with it | Debian 11 and Ubuntu 20.04 with the kernel they came with (5.10 and 5.4). Raspberry Pi OS: its kernel is built without it, and no boot option turns it on |
| A hard limit of 300 MiB of memory | Linux 5.7 or newer and systemd with cgroups v2 and their memory controller | Ubuntu 20.04 with the kernel it came with (5.4). Raspberry Pi OS, as far as we know, starts without the memory controller; `cgroup_enable=memory` on the kernel's command line switches it on |

Without the hard limit the hive checks the memory every second and ends a
detector that takes too much. The hard limit also needs a setting of the hive's
service that one set up from an archive of v0.1.12 or older does not have: set
the service up again once, as under [Upgrading](install-hive.md#upgrading).

**Which of the two you have** is in the [hive's log](troubleshooting.md#logs),
in the line `object detector is ready`:

- `landlock` is 0 without the second lock, and a higher number with it.
- `memory` says `capped in …` with the hard limit and `bound, no cap` without
  it. In that case an earlier line says why.

`uname -r` shows the version of your kernel.
