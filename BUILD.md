# Check that a release was built from this source

Starting with the first release after v0.1.13 a release of the hive can be
built again, on your computer, from the source in this repository. If the
result has the same checksums as the release, the files we publish are exactly
what the source at this tag gives.
[What that proves, and what not](#what-a-match-proves-and-what-not) is below.

We publish such a release only when we have built it twice with the same
result. Older ones cannot be rebuilt byte for byte: their archives and packages
contain the time of the build and the name of the computer.

## Before you run it

The check runs other people's programs with your rights, before anything is
compared: the tag's scripts (`tools/detect-release.sh` and what it starts, down
to `detect/build.sh` in a container), its `tools/bundlemanifest`, and
GoReleaser, which is compiled here from about 200 Go modules. If the tag
is not what we made, neither are they. And a user who may use Docker can become
root.

So run it in a virtual machine that has nothing else in it. A user account of
its own is the second best: it keeps the build from your files, but not from
Docker.

## Run the check

You need Linux on x86-64 (a Raspberry Pi cannot do it, though the check covers
the files for it) with:

- Go 1.21 or newer; it fetches the exact version that the release is built with
- Docker, which your user may use, with 6 GB of memory for the build
- `git`, `curl`, `gpg` and `unzip`
- 8 GB of disk, most of it Go's caches and the image that the detector is
  built in
- time: 13 minutes on our laptop with eight threads and that image at hand;
  the first run on a computer also downloads about 1 GB

```bash
git clone https://github.com/camhive/hive && cd hive
```

```bash
tools/verify-release.sh v0.1.14
```

It clones the tag, builds it as we do, and compares every artefact with the
release's `checksums.txt`:

```text
camhive-hive_0.1.14_linux_amd64.deb          match      <SHA-256>
hive_0.1.14_linux_amd64.tar.gz               match      <SHA-256>
...
verify: 12 of 12 artefacts of v0.1.14 match the source of commit <commit>
```

The script you run is the one of your checkout. It hashes the built files
itself and does not believe the list that the tag's build writes. Exit code:

| | |
|---|---|
| 0 | all match |
| 1 | something differs or is missing on one side |
| 2 | nothing was compared, for example because a download failed |
| 3 | all match, but the tag's commit is not in `main`, or that cannot be told; a warning before and after the build says which |

We tag only commits of `main`. The check means `main` as it is now, in the
repository that you build from: it does not know what `main` was when the tag
was set. A clone without `main`, or a shallow one, cannot tell. A 3 is not a 0, because a commit beside it is
one that nobody comes across who reads this repository. It is not a 1, because
the files are what that commit gives.

## Compare the file you have

The check above is about the list of checksums. That your own download is on
that list:

```bash
sha256sum --ignore-missing -c checksums.txt
```

with `checksums.txt` from [the release](https://github.com/camhive/hive/releases)
beside the file.

`hive version` prints the commit that an installed hive was built from. A hive
that updates itself installs only a file whose SHA-256 is in update metadata
signed by us; it is the same `hive_<version>_<system>` archive as on the
release page.

## What a match proves, and what not

It proves that the published files are exactly what the public source at this
tag gives, with the inputs that it pins. Nothing is in them that is not in that
source.

It does not prove

- **who wrote and tagged that source.** Whoever can write to this repository,
  with a stolen token of ours or on the computer that exports the source, can
  push a commit, tag it and publish a release that matches it. Commits and tags
  are not signed. What stands against it is that such a change is in public:
  read what is new in a tag, `git diff v0.1.14 v0.1.15`.
- **that the source is harmless.** For that somebody has to read it.
- **that MediaMTX was built from its source.** The video engine `mediamtx`
  is the binary that its authors publish, pinned by SHA-256
  (`tools/fetch-mediamtx.sh`).
- **that the tools are honest.** The Go toolchain, GoReleaser, Debian's
  compilers and the model converter `pnnx` are pinned, not examined.
- **which files a hive runs.** Who can change files on your computer as root
  can change the hive.

`checksums.txt` has no signature. Whoever could replace the files of a release
could replace the list too. Your rebuild differs then, unless they changed the
source and the tag with it.

## What is pinned

| Input | Where | How |
|---|---|---|
| Go toolchain | `.goreleaser.yaml` (`GOTOOLCHAIN`), `tools/release-go.sh` | go.dev's build of one exact version, by checksum; an installed Go only fetches it |
| GoReleaser | `tools/goreleaser.sh` | one exact version by checksum, compiled here; its modules by Go's checksum database |
| Go modules | `go.sum` | SHA-256 |
| MediaMTX | `tools/fetch-mediamtx.sh` | SHA-256 |
| FFmpeg, ncnn, libjpeg-turbo, the model, `pnnx` | `detect/pins.txt`, `detect/model.sha256` | SHA-256 |
| Compilers of the detector | `detect/Dockerfile`, `detect/builder-packages.txt` | image by digest, packages by version from one day of Debian's archive |

The reasons for the settings are comments in `.goreleaser.yaml`. Go does not
check again what lies in your module cache already; with `GOMODCACHE` set to an
empty directory everything is fetched and checked.

Not pinned: Docker, the kernel, your processor, and the programs in the list
at the top. They should not change a byte, but we have compared builds on one
computer only so far (as another user, with another host name, home directory,
time zone and `umask`). If yours differs, we want to know.

A rebuild years later needs all of these to be downloadable still: the
modules from the Go module proxy, MediaMTX and the sources from where the pins
say, the image from Docker Hub and the packages from `snapshot.debian.org`.
When one is gone the build stops; it does not take something else.

## When something differs

Everything stays in `build/verify/<tag>`: your files are in `source/dist`, the
published list in `published`. [diffoscope](https://diffoscope.org) shows what
differs between your file and the published one. Please
[open an issue](https://github.com/camhive/hive/issues) with the output of the
script; a difference is either a bug in our build or something worse, and we
want to know both.
